package handler

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/model"
	"github.com/tabslate-dev/tabslate-server/internal/pubsub"
)

func readStoredBookmarkImageURL(t *testing.T, testDB *db.DB, bookmarkID string) string {
	t.Helper()
	var imageURL string
	if err := testDB.QueryRow(t.Context(),
		`SELECT image_url FROM bookmarks WHERE id = $1`, bookmarkID,
	).Scan(&imageURL); err != nil {
		t.Fatalf("read bookmark %s image_url: %v", bookmarkID, err)
	}
	return imageURL
}

func TestSyncPushStoresBookmarkImageURL(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-cover-store@example.com", password: "password123"})
	bookmark := model.Bookmark{ID: "cover-bookmark", Title: "Cover", URL: "https://cover.example.com"}

	withCover := bookmark
	withCover.ImageURL = stringPtr("https://cdn.example.com/cover.png")
	if rejected := pushNotesBookmarks(t, testDB, userID, withCover).Rejected; len(rejected) != 0 {
		t.Fatalf("rejected = %#v, want none", rejected)
	}
	if got := readStoredBookmarkImageURL(t, testDB, bookmark.ID); got != "https://cdn.example.com/cover.png" {
		t.Fatalf("image_url = %q, want the pushed cover", got)
	}

	allowNextBookmarkPush(t, testDB, bookmark.ID)
	if rejected := pushNotesBookmarks(t, testDB, userID, bookmark).Rejected; len(rejected) != 0 {
		t.Fatalf("rejected = %#v, want none", rejected)
	}
	if got := readStoredBookmarkImageURL(t, testDB, bookmark.ID); got != "https://cdn.example.com/cover.png" {
		t.Fatalf("image_url = %q, want a push without image_url to keep it", got)
	}

	allowNextBookmarkPush(t, testDB, bookmark.ID)
	cleared := bookmark
	cleared.ImageURL = stringPtr("")
	if rejected := pushNotesBookmarks(t, testDB, userID, cleared).Rejected; len(rejected) != 0 {
		t.Fatalf("rejected = %#v, want none", rejected)
	}
	if got := readStoredBookmarkImageURL(t, testDB, bookmark.ID); got != "" {
		t.Fatalf("image_url = %q, want an empty string to clear it", got)
	}
}

func TestSyncPushRejectsInvalidBookmarkImageURL(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-cover-invalid@example.com", password: "password123"})
	invalid := []string{
		"/relative.png",
		"javascript:alert(1)",
		"ftp://example.com/a.png",
		"https://example.com/" + strings.Repeat("a", model.MaxBookmarkImageURLLength),
	}
	var bookmarks []model.Bookmark
	for index, raw := range invalid {
		value := raw
		bookmarks = append(bookmarks, model.Bookmark{
			ID: fmt.Sprintf("cover-invalid-%d", index), Title: "Bad", URL: "https://bad.example.com", ImageURL: &value,
		})
	}
	bookmarks = append(bookmarks, model.Bookmark{
		ID: "cover-valid", Title: "Good", URL: "https://good.example.com", ImageURL: stringPtr("https://cdn.example.com/good.png"),
	})

	response := pushNotesBookmarks(t, testDB, userID, bookmarks...)

	if len(response.Rejected) != len(invalid) {
		t.Fatalf("rejected = %#v, want the %d invalid covers", response.Rejected, len(invalid))
	}
	for _, rejection := range response.Rejected {
		if rejection.Reason != model.RejectionReasonInvalidField || rejection.Type != "bookmark" {
			t.Fatalf("rejection = %#v, want invalid_field for a bookmark", rejection)
		}
	}
	if got := readStoredBookmarkImageURL(t, testDB, "cover-valid"); got != "https://cdn.example.com/good.png" {
		t.Fatalf("image_url = %q, want the valid cover stored", got)
	}
}

func TestSyncPullReturnsBookmarkImageURL(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-cover-pull@example.com", password: "password123"})
	if _, err := testDB.Exec(t.Context(), `INSERT INTO user_sync_seq (user_id, seq) VALUES ($1, 2)`, userID); err != nil {
		t.Fatalf("insert user sync sequence: %v", err)
	}
	if _, err := testDB.Exec(t.Context(), `
		INSERT INTO bookmarks (id, user_id, collection_id, title, url, favicon_url, description,
		                       position, seq, is_trashed, created_at, updated_at, image_url)
		VALUES ('pull-cover', $1, NULL, 'Cover', 'https://cover.example.com', '', '', 0, 1, 0, 1, 1, 'https://cdn.example.com/c.png'),
		       ('pull-plain', $1, NULL, 'Plain', 'https://plain.example.com', '', '', 0, 2, 0, 1, 1, DEFAULT)`,
		userID); err != nil {
		t.Fatalf("insert pull bookmarks: %v", err)
	}

	response := pullSync(t, testDB, userID, 0)

	byID := map[string]model.Bookmark{}
	for _, bookmark := range response.Entities.Bookmarks {
		byID[bookmark.ID] = bookmark
	}
	if cover := byID["pull-cover"].ImageURL; cover == nil || *cover != "https://cdn.example.com/c.png" {
		t.Fatalf("pull-cover image_url = %v, want the stored cover", cover)
	}
	if plain := byID["pull-plain"].ImageURL; plain == nil || *plain != "" {
		t.Fatalf("pull-plain image_url = %v, want an empty string so clients can clear covers", plain)
	}
}

func TestBookmarkRESTCarriesImageURL(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "bookmark-rest-cover@example.com", password: "password123"})
	collectionID := "rest-cover-collection"
	insertNotesCollection(t, testDB, userID, "rest-cover-workspace", collectionID)
	handler := NewBookmarkHandler(testDB, nil, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: syncTestLimits()})

	var created model.Bookmark
	decodeHandlerResponse(t, performHandlerRequest(t, userID, http.MethodPost, "/bookmarks", marshalBookmarkRequest(t, model.BookmarkRequest{
		CollectionID: &collectionID, Title: "Doc", URL: "https://doc.example.com", ImageURL: stringPtr("https://cdn.example.com/doc.png"),
	}), handler.Create), http.StatusCreated, &created)
	if created.ImageURL == nil || *created.ImageURL != "https://cdn.example.com/doc.png" {
		t.Fatalf("created image_url = %v, want the cover", created.ImageURL)
	}

	invalidCreate := performHandlerRequest(t, userID, http.MethodPost, "/bookmarks", marshalBookmarkRequest(t, model.BookmarkRequest{
		CollectionID: &collectionID, Title: "Bad", URL: "https://bad.example.com", ImageURL: stringPtr("javascript:alert(1)"),
	}), handler.Create)
	if invalidCreate.Code != http.StatusBadRequest {
		t.Fatalf("invalid create status = %d, want 400", invalidCreate.Code)
	}

	var listed []model.Bookmark
	decodeHandlerResponse(t, performHandlerRequest(t, userID, http.MethodGet, "/bookmarks", nil, handler.List), http.StatusOK, &listed)
	if len(listed) != 1 || listed[0].ImageURL == nil || *listed[0].ImageURL != "https://cdn.example.com/doc.png" {
		t.Fatalf("listed = %#v, want the created bookmark with its cover", listed)
	}

	update := func(request model.BookmarkRequest) int {
		recorder := performHandlerRequestWithParam(t, userID, http.MethodPut, "/bookmarks/"+created.ID,
			marshalBookmarkRequest(t, request), "id", created.ID, handler.Update)
		return recorder.Code
	}
	if code := update(model.BookmarkRequest{CollectionID: &collectionID, Title: "Doc renamed", URL: "https://doc.example.com"}); code != http.StatusOK {
		t.Fatalf("update without image_url status = %d", code)
	}
	if got := readStoredBookmarkImageURL(t, testDB, created.ID); got != "https://cdn.example.com/doc.png" {
		t.Fatalf("image_url = %q, want an update without image_url to keep it", got)
	}
	if code := update(model.BookmarkRequest{CollectionID: &collectionID, Title: "Doc renamed", URL: "https://doc.example.com", ImageURL: stringPtr("ftp://example.com/a.png")}); code != http.StatusBadRequest {
		t.Fatalf("invalid update status = %d, want 400", code)
	}
	if got := readStoredBookmarkImageURL(t, testDB, created.ID); got != "https://cdn.example.com/doc.png" {
		t.Fatalf("image_url = %q, want a rejected update to change nothing", got)
	}
	if code := update(model.BookmarkRequest{CollectionID: &collectionID, Title: "Doc renamed", URL: "https://doc.example.com", ImageURL: stringPtr("")}); code != http.StatusOK {
		t.Fatalf("clearing update status = %d", code)
	}
	if got := readStoredBookmarkImageURL(t, testDB, created.ID); got != "" {
		t.Fatalf("image_url = %q, want an empty string to clear it", got)
	}
}

func TestBookmarkImageURLMigrationRunsTwice(t *testing.T) {
	testDB := openSyncTestDB(t)
	if err := db.Migrate(testDB); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var columnDefault, nullable string
	if err := testDB.QueryRow(t.Context(), `
		SELECT column_default, is_nullable FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'bookmarks' AND column_name = 'image_url'`,
	).Scan(&columnDefault, &nullable); err != nil {
		t.Fatalf("read image_url column: %v", err)
	}
	if nullable != "NO" || !strings.HasPrefix(columnDefault, "''") {
		t.Fatalf("image_url default/nullable = %q/%q, want '' and NOT NULL", columnDefault, nullable)
	}
}
