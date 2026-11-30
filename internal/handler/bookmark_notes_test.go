package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/model"
	"github.com/tabslate-dev/tabslate-server/internal/pubsub"
	"github.com/tabslate-dev/tabslate-server/internal/search"
)

type storedBookmarkNotes struct {
	notes    string
	editedAt *int64
}

func readStoredBookmarkNotes(t *testing.T, testDB *db.DB, bookmarkID string) storedBookmarkNotes {
	t.Helper()
	var stored storedBookmarkNotes
	if err := testDB.QueryRow(t.Context(),
		`SELECT notes, edited_at FROM bookmarks WHERE id = $1`, bookmarkID,
	).Scan(&stored.notes, &stored.editedAt); err != nil {
		t.Fatalf("read bookmark %s notes: %v", bookmarkID, err)
	}
	return stored
}

// allowNextBookmarkPush moves the stored server time back, so a second push
// in the same millisecond is not rejected as stale.
func allowNextBookmarkPush(t *testing.T, testDB *db.DB, bookmarkID string) {
	t.Helper()
	if _, err := testDB.Exec(t.Context(), `UPDATE bookmarks SET updated_at = 1 WHERE id = $1`, bookmarkID); err != nil {
		t.Fatalf("rewind bookmark %s: %v", bookmarkID, err)
	}
}

func pushNotesBookmarks(t *testing.T, testDB *db.DB, userID string, bookmarks ...model.Bookmark) model.SyncPushResponse {
	t.Helper()
	recorder := pushSync(t, testDB, userID, syncTestLimits(), model.SyncPushEntities{Bookmarks: bookmarks})
	assertSyncStatusOK(t, recorder)
	return decodeSyncPushResponse(t, recorder)
}

// fakeSearchIndex stands in for MeiliSearch and records the documents the
// handlers add, so tests can check what reaches the index.
type fakeSearchIndex struct {
	added chan []search.BookmarkDoc
}

func newFakeSearchIndex(t *testing.T) (*search.Client, *fakeSearchIndex) {
	t.Helper()
	index := &fakeSearchIndex{added: make(chan []search.BookmarkDoc, 16)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/tasks/") {
			_, _ = io.WriteString(w, `{"uid":1,"indexUid":"bookmarks","status":"succeeded","type":"indexCreation","enqueuedAt":"2026-01-01T00:00:00Z"}`)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/indexes/bookmarks/documents" {
			var docs []search.BookmarkDoc
			_ = json.NewDecoder(r.Body).Decode(&docs)
			index.added <- docs
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"taskUid":1,"indexUid":"bookmarks","status":"enqueued","type":"documentAdditionOrUpdate","enqueuedAt":"2026-01-01T00:00:00Z"}`)
	}))
	t.Cleanup(server.Close)
	return search.New(server.URL, ""), index
}

// next waits for the handler's asynchronous upsert.
func (index *fakeSearchIndex) next(t *testing.T) []search.BookmarkDoc {
	t.Helper()
	select {
	case docs := <-index.added:
		return docs
	case <-time.After(5 * time.Second):
		t.Fatal("no documents reached the search index")
		return nil
	}
}

func (index *fakeSearchIndex) expectNone(t *testing.T) {
	t.Helper()
	select {
	case docs := <-index.added:
		t.Fatalf("indexed %#v, want nothing", docs)
	case <-time.After(300 * time.Millisecond):
	}
}

func pushIndexedBookmarks(t *testing.T, testDB *db.DB, userID string, searchClient *search.Client, bookmarks ...model.Bookmark) model.SyncPushResponse {
	t.Helper()
	recorder := pushSyncRequestWithSearch(t, testDB, userID, syncTestLimits(),
		model.SyncPushRequest{Entities: model.SyncPushEntities{Bookmarks: bookmarks}}, searchClient)
	assertSyncStatusOK(t, recorder)
	return decodeSyncPushResponse(t, recorder)
}

// An older extension pushes no notes; the index must keep the stored ones.
func TestSyncPushIndexesStoredNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-notes-index@example.com", password: "password123"})
	searchClient, index := newFakeSearchIndex(t)
	bookmark := model.Bookmark{ID: "indexed-notes", Title: "Indexed", URL: "https://indexed.example.com"}

	withNotes := bookmark
	withNotes.Notes = stringPtr("Stored note")
	pushIndexedBookmarks(t, testDB, userID, searchClient, withNotes)
	if docs := index.next(t); len(docs) != 1 || docs[0].Notes != "Stored note" {
		t.Fatalf("indexed = %#v, want the pushed notes", docs)
	}

	allowNextBookmarkPush(t, testDB, bookmark.ID)
	pushIndexedBookmarks(t, testDB, userID, searchClient, bookmark)
	if docs := index.next(t); len(docs) != 1 || docs[0].Notes != "Stored note" {
		t.Fatalf("indexed = %#v, want the stored notes for a push without notes", docs)
	}
}

// A REST update without notes keeps them, in the index as in the table.
func TestBookmarkRESTUpdateIndexesStoredNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "bookmark-rest-index@example.com", password: "password123"})
	collectionID := "rest-index-collection"
	insertNotesCollection(t, testDB, userID, "rest-index-workspace", collectionID)
	searchClient, index := newFakeSearchIndex(t)
	handler := NewBookmarkHandler(testDB, searchClient, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: syncTestLimits()})

	var created model.Bookmark
	decodeHandlerResponse(t, performHandlerRequest(t, userID, http.MethodPost, "/bookmarks", marshalBookmarkRequest(t, model.BookmarkRequest{
		CollectionID: &collectionID, Title: "Doc", URL: "https://doc.example.com", Notes: stringPtr("First note"),
	}), handler.Create), http.StatusCreated, &created)
	if docs := index.next(t); len(docs) != 1 || docs[0].Notes != "First note" {
		t.Fatalf("indexed = %#v, want the created notes", docs)
	}

	recorder := performHandlerRequestWithParam(t, userID, http.MethodPut, "/bookmarks/"+created.ID,
		marshalBookmarkRequest(t, model.BookmarkRequest{CollectionID: &collectionID, Title: "Doc renamed", URL: "https://doc.example.com"}),
		"id", created.ID, handler.Update)
	if recorder.Code != http.StatusOK {
		t.Fatalf("update status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if docs := index.next(t); len(docs) != 1 || docs[0].Title != "Doc renamed" || docs[0].Notes != "First note" {
		t.Fatalf("indexed = %#v, want the new title with the stored notes", docs)
	}
}

// RETURNING notes must not let a push reach a row another user owns.
func TestSyncPushOfAnotherUsersBookmarkIDChangesNothing(t *testing.T) {
	testDB := openSyncTestDB(t)
	owner := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-notes-owner@example.com", password: "password123"})
	other := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-notes-other@example.com", password: "password123"})
	pushNotesBookmarks(t, testDB, owner, model.Bookmark{
		ID: "shared-id", Title: "Owner", URL: "https://owner.example.com", Notes: stringPtr("Owner note"),
	})
	// Only the owner check may stop the next push, not the stale-time check.
	allowNextBookmarkPush(t, testDB, "shared-id")
	searchClient, index := newFakeSearchIndex(t)

	response := pushIndexedBookmarks(t, testDB, other, searchClient, model.Bookmark{
		ID: "shared-id", Title: "Other", URL: "https://other.example.com", Notes: stringPtr("Other note"),
	})

	assertRejected(t, response, staleRejection("shared-id", "bookmark"))
	var storedUserID, storedTitle, storedNotes string
	if err := testDB.QueryRow(t.Context(), `SELECT user_id, title, notes FROM bookmarks WHERE id = 'shared-id'`).
		Scan(&storedUserID, &storedTitle, &storedNotes); err != nil {
		t.Fatalf("read shared bookmark: %v", err)
	}
	if storedUserID != owner || storedTitle != "Owner" || storedNotes != "Owner note" {
		t.Fatalf("stored = %s/%q/%q, want the owner's bookmark untouched", storedUserID, storedTitle, storedNotes)
	}
	index.expectNone(t)
}

func TestSyncPushStoresBookmarkNotesAndEditTime(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-notes-store@example.com", password: "password123"})
	bookmark := model.Bookmark{ID: "notes-bookmark", Title: "Notes", URL: "https://notes.example.com"}

	withNotes := bookmark
	withNotes.Notes = stringPtr("Why I saved it")
	withNotes.EditedAt = int64Ptr(1234)
	if rejected := pushNotesBookmarks(t, testDB, userID, withNotes).Rejected; len(rejected) != 0 {
		t.Fatalf("rejected = %#v, want none", rejected)
	}
	stored := readStoredBookmarkNotes(t, testDB, bookmark.ID)
	if stored.notes != "Why I saved it" || stored.editedAt == nil || *stored.editedAt != 1234 {
		t.Fatalf("stored = %q/%v, want the pushed notes and edited_at 1234", stored.notes, stored.editedAt)
	}

	allowNextBookmarkPush(t, testDB, bookmark.ID)
	before := time.Now().UnixMilli()
	if rejected := pushNotesBookmarks(t, testDB, userID, bookmark).Rejected; len(rejected) != 0 {
		t.Fatalf("rejected = %#v, want none", rejected)
	}
	stored = readStoredBookmarkNotes(t, testDB, bookmark.ID)
	if stored.notes != "Why I saved it" {
		t.Fatalf("notes = %q, want a push without notes to keep them", stored.notes)
	}
	if stored.editedAt == nil || *stored.editedAt < before {
		t.Fatalf("edited_at = %v, want the server time of a push without edited_at", stored.editedAt)
	}

	allowNextBookmarkPush(t, testDB, bookmark.ID)
	cleared := bookmark
	cleared.Notes = stringPtr("")
	cleared.EditedAt = int64Ptr(5678)
	if rejected := pushNotesBookmarks(t, testDB, userID, cleared).Rejected; len(rejected) != 0 {
		t.Fatalf("rejected = %#v, want none", rejected)
	}
	stored = readStoredBookmarkNotes(t, testDB, bookmark.ID)
	if stored.notes != "" || stored.editedAt == nil || *stored.editedAt != 5678 {
		t.Fatalf("stored = %q/%v, want cleared notes and edited_at 5678", stored.notes, stored.editedAt)
	}
}

func TestSyncPushNewBookmarkWithoutNotesGetsDefaults(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-notes-defaults@example.com", password: "password123"})

	before := time.Now().UnixMilli()
	pushNotesBookmarks(t, testDB, userID, model.Bookmark{ID: "legacy-push", Title: "Legacy", URL: "https://legacy.example.com"})

	stored := readStoredBookmarkNotes(t, testDB, "legacy-push")
	if stored.notes != "" || stored.editedAt == nil || *stored.editedAt < before {
		t.Fatalf("stored = %q/%v, want empty notes and the server time", stored.notes, stored.editedAt)
	}
}

func TestSyncPushRejectsOverlongBookmarkNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-notes-limit@example.com", password: "password123"})
	longest := strings.Repeat("笔", model.MaxBookmarkNotesLength)
	tooLong := longest + "!"

	response := pushNotesBookmarks(t, testDB, userID,
		model.Bookmark{ID: "longest-notes", Title: "Longest", URL: "https://longest.example.com", Notes: &longest},
		model.Bookmark{ID: "too-long-notes", Title: "Too long", URL: "https://too-long.example.com", Notes: &tooLong},
	)

	assertRejected(t, response, model.Rejected{ID: "too-long-notes", Reason: model.RejectionReasonInvalidField, Type: "bookmark"})
	if len(response.Rejected) != 1 {
		t.Fatalf("rejected = %#v, want only the over-long bookmark", response.Rejected)
	}
	assertEntityCount(t, testDB, `SELECT COUNT(*) FROM bookmarks WHERE id = 'too-long-notes'`, 0)
	if stored := readStoredBookmarkNotes(t, testDB, "longest-notes"); stored.notes != longest {
		t.Fatalf("notes length = %d runes, want %d", len([]rune(stored.notes)), model.MaxBookmarkNotesLength)
	}
}

func TestSyncPushStaleBookmarkKeepsStoredNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-notes-stale@example.com", password: "password123"})
	future := time.Now().Add(time.Hour).UnixMilli()
	if _, err := testDB.Exec(t.Context(), `
		INSERT INTO bookmarks (id, user_id, collection_id, title, url, favicon_url, description,
		                       position, seq, is_trashed, created_at, updated_at, notes, edited_at)
		VALUES ('stale-notes', $1, NULL, 'Newer', 'https://stale.example.com', '', '', 0, 1, 0, 1, $2, 'Server notes', 99)`,
		userID, future); err != nil {
		t.Fatalf("insert newer bookmark: %v", err)
	}

	response := pushNotesBookmarks(t, testDB, userID, model.Bookmark{
		ID: "stale-notes", Title: "Older", URL: "https://stale.example.com", Notes: stringPtr("Older notes"),
	})

	assertRejected(t, response, staleRejection("stale-notes", "bookmark"))
	stored := readStoredBookmarkNotes(t, testDB, "stale-notes")
	if stored.notes != "Server notes" || stored.editedAt == nil || *stored.editedAt != 99 {
		t.Fatalf("stored = %q/%v, want the newer row untouched", stored.notes, stored.editedAt)
	}
}

func TestSyncPullReturnsBookmarkNotesAndEditTime(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "sync-notes-pull@example.com", password: "password123"})
	if _, err := testDB.Exec(t.Context(), `INSERT INTO user_sync_seq (user_id, seq) VALUES ($1, 2)`, userID); err != nil {
		t.Fatalf("insert user sync sequence: %v", err)
	}
	if _, err := testDB.Exec(t.Context(), `
		INSERT INTO bookmarks (id, user_id, collection_id, title, url, favicon_url, description,
		                       position, seq, is_trashed, created_at, updated_at, notes, edited_at)
		VALUES ('pull-notes', $1, NULL, 'With notes', 'https://notes.example.com', '', '', 0, 1, 0, 1, 1, 'Pulled notes', 4321),
		       ('pull-legacy', $1, NULL, 'Legacy', 'https://legacy.example.com', '', '', 0, 2, 0, 1, 1, DEFAULT, NULL)`,
		userID); err != nil {
		t.Fatalf("insert pull bookmarks: %v", err)
	}

	response := pullSync(t, testDB, userID, 0)

	byID := map[string]model.Bookmark{}
	for _, bookmark := range response.Entities.Bookmarks {
		byID[bookmark.ID] = bookmark
	}
	withNotes := byID["pull-notes"]
	if withNotes.Notes == nil || *withNotes.Notes != "Pulled notes" || withNotes.EditedAt == nil || *withNotes.EditedAt != 4321 {
		t.Fatalf("pull-notes = %v/%v, want notes and edited_at 4321", withNotes.Notes, withNotes.EditedAt)
	}
	legacy := byID["pull-legacy"]
	if legacy.Notes == nil || *legacy.Notes != "" {
		t.Fatalf("pull-legacy notes = %v, want an empty string so clients can clear notes", legacy.Notes)
	}
	if legacy.EditedAt != nil {
		t.Fatalf("pull-legacy edited_at = %d, want it absent", *legacy.EditedAt)
	}
}

func TestSyncBookmarkSearchDocUsesStoredNotes(t *testing.T) {
	collectionID := "collection"
	doc := syncBookmarkSearchDoc("user", model.Bookmark{
		ID: "bookmark", Title: "Title", URL: "https://doc.example.com", Description: "Description",
		CollectionID: &collectionID, IsArchived: true,
	}, "Stored notes")

	want := search.BookmarkDoc{
		ID: "bookmark", UserID: "user", Title: "Title", URL: "https://doc.example.com", Description: "Description",
		Notes: "Stored notes", CollectionID: "collection", IsArchived: true,
	}
	if doc != want {
		t.Fatalf("doc = %#v, want %#v", doc, want)
	}
}

func TestBookmarkNotesMigrationRunsTwice(t *testing.T) {
	testDB := openSyncTestDB(t)
	if err := db.Migrate(testDB); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var notesDefault, notesNullable, editedNullable string
	if err := testDB.QueryRow(t.Context(), `
		SELECT notes.column_default, notes.is_nullable, edited.is_nullable
		FROM information_schema.columns notes
		JOIN information_schema.columns edited
		  ON edited.table_schema = notes.table_schema AND edited.table_name = notes.table_name AND edited.column_name = 'edited_at'
		WHERE notes.table_schema = current_schema() AND notes.table_name = 'bookmarks' AND notes.column_name = 'notes'`,
	).Scan(&notesDefault, &notesNullable, &editedNullable); err != nil {
		t.Fatalf("read bookmark columns: %v", err)
	}
	if notesNullable != "NO" || !strings.HasPrefix(notesDefault, "''") || editedNullable != "YES" {
		t.Fatalf("notes default/nullable = %q/%q, edited_at nullable = %q", notesDefault, notesNullable, editedNullable)
	}
}

func insertNotesCollection(t *testing.T, testDB *db.DB, userID, workspaceID, collectionID string) {
	t.Helper()
	insertWorkspaceLifecycleRoot(t, testDB, userID, workspaceID, 0)
	if _, err := testDB.Exec(t.Context(), `
		INSERT INTO collections (id, user_id, workspace_id, name, icon, position, seq, is_deleted, created_at, updated_at)
		VALUES ($1, $2, $3, 'Reading', '', 0, 1, 0, 1, 1)`, collectionID, userID, workspaceID); err != nil {
		t.Fatalf("insert collection %s: %v", collectionID, err)
	}
}

func marshalBookmarkRequest(t *testing.T, request model.BookmarkRequest) []byte {
	t.Helper()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal bookmark request: %v", err)
	}
	return body
}

func TestBookmarkRESTCarriesNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "bookmark-rest-notes@example.com", password: "password123"})
	collectionID := "rest-notes-collection"
	insertNotesCollection(t, testDB, userID, "rest-notes-workspace", collectionID)
	handler := NewBookmarkHandler(testDB, nil, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: syncTestLimits()})

	var created model.Bookmark
	decodeHandlerResponse(t, performHandlerRequest(t, userID, http.MethodPost, "/bookmarks", marshalBookmarkRequest(t, model.BookmarkRequest{
		CollectionID: &collectionID, Title: "Doc", URL: "https://doc.example.com", Notes: stringPtr("First note"),
	}), handler.Create), http.StatusCreated, &created)
	if created.Notes == nil || *created.Notes != "First note" || created.EditedAt == nil {
		t.Fatalf("created notes/edited_at = %v/%v, want both", created.Notes, created.EditedAt)
	}

	var withoutNotes model.Bookmark
	decodeHandlerResponse(t, performHandlerRequest(t, userID, http.MethodPost, "/bookmarks", marshalBookmarkRequest(t, model.BookmarkRequest{
		CollectionID: &collectionID, Title: "Plain", URL: "https://plain.example.com",
	}), handler.Create), http.StatusCreated, &withoutNotes)
	if stored := readStoredBookmarkNotes(t, testDB, withoutNotes.ID); stored.notes != "" {
		t.Fatalf("notes = %q, want empty for a create without notes", stored.notes)
	}

	var listed []model.Bookmark
	decodeHandlerResponse(t, performHandlerRequest(t, userID, http.MethodGet, "/bookmarks", nil, handler.List), http.StatusOK, &listed)
	notesByID := map[string]string{}
	for _, bookmark := range listed {
		if bookmark.Notes == nil || bookmark.EditedAt == nil {
			t.Fatalf("listed %s notes/edited_at = %v/%v, want both", bookmark.ID, bookmark.Notes, bookmark.EditedAt)
		}
		notesByID[bookmark.ID] = *bookmark.Notes
	}
	if notesByID[created.ID] != "First note" {
		t.Fatalf("listed notes = %#v, want First note for %s", notesByID, created.ID)
	}

	update := func(request model.BookmarkRequest) int {
		recorder := performHandlerRequestWithParam(t, userID, http.MethodPut, "/bookmarks/"+created.ID,
			marshalBookmarkRequest(t, request), "id", created.ID, handler.Update)
		return recorder.Code
	}
	before := time.Now().UnixMilli()
	if code := update(model.BookmarkRequest{CollectionID: &collectionID, Title: "Doc renamed", URL: "https://doc.example.com"}); code != http.StatusOK {
		t.Fatalf("update without notes status = %d", code)
	}
	stored := readStoredBookmarkNotes(t, testDB, created.ID)
	if stored.notes != "First note" || stored.editedAt == nil || *stored.editedAt < before {
		t.Fatalf("stored = %q/%v, want kept notes and the server time", stored.notes, stored.editedAt)
	}

	if code := update(model.BookmarkRequest{CollectionID: &collectionID, Title: "Doc renamed", URL: "https://doc.example.com", Notes: stringPtr("Second note")}); code != http.StatusOK {
		t.Fatalf("update with notes status = %d", code)
	}
	if stored := readStoredBookmarkNotes(t, testDB, created.ID); stored.notes != "Second note" {
		t.Fatalf("notes = %q, want Second note", stored.notes)
	}

	tooLong := strings.Repeat("a", model.MaxBookmarkNotesLength+1)
	if code := update(model.BookmarkRequest{CollectionID: &collectionID, Title: "Doc renamed", URL: "https://doc.example.com", Notes: &tooLong}); code != http.StatusBadRequest {
		t.Fatalf("over-long notes status = %d, want 400", code)
	}
	if stored := readStoredBookmarkNotes(t, testDB, created.ID); stored.notes != "Second note" {
		t.Fatalf("notes = %q, want a rejected update to change nothing", stored.notes)
	}
}

func TestBookmarkRESTUpdateOfMissingBookmarkIsNotFound(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "bookmark-rest-missing@example.com", password: "password123"})
	collectionID := "rest-missing-collection"
	insertNotesCollection(t, testDB, userID, "rest-missing-workspace", collectionID)
	handler := NewBookmarkHandler(testDB, nil, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: syncTestLimits()})

	recorder := performHandlerRequestWithParam(t, userID, http.MethodPut, "/bookmarks/missing",
		marshalBookmarkRequest(t, model.BookmarkRequest{CollectionID: &collectionID, Title: "Missing", URL: "https://missing.example.com"}),
		"id", "missing", handler.Update)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s, want 404", recorder.Code, recorder.Body.String())
	}
}

func TestWorkspaceSearchDocumentsIncludeNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "workspace-search-notes@example.com", password: "password123"})
	insertNotesCollection(t, testDB, userID, "search-notes-workspace", "search-notes-collection")
	if _, err := testDB.Exec(t.Context(), `
		INSERT INTO bookmarks (id, user_id, collection_id, title, url, favicon_url, description,
		                       position, seq, is_trashed, created_at, updated_at, notes)
		VALUES ('search-notes-bookmark', $1, 'search-notes-collection', 'Indexed', 'https://indexed.example.com', '', '', 0, 1, 0, 1, 1, 'Indexed notes')`,
		userID); err != nil {
		t.Fatalf("insert bookmark: %v", err)
	}
	tx, err := testDB.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(t.Context())

	documents, err := workspaceSearchDocuments(t.Context(), tx, "search-notes-workspace")
	if err != nil {
		t.Fatalf("workspace search documents: %v", err)
	}
	if len(documents) != 1 || documents[0].Notes != "Indexed notes" {
		t.Fatalf("documents = %#v, want the bookmark with its notes", documents)
	}
}

func TestBookmarkRESTCreatesUncategorizedNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "rest-uncategorized-notes@example.com", password: "password123"})
	handler := NewBookmarkHandler(testDB, nil, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: syncTestLimits()})
	for _, collectionID := range []*string{nil, stringPtr("")} {
		var created model.Bookmark
		decodeHandlerResponse(t, performHandlerRequest(t, userID, http.MethodPost, "/bookmarks", marshalBookmarkRequest(t, model.BookmarkRequest{
			CollectionID: collectionID, Title: "Uncategorized", URL: "https://example.com", Notes: stringPtr("Saved without a collection"),
		}), handler.Create), http.StatusCreated, &created)
		stored := readStoredBookmarkNotes(t, testDB, created.ID)
		if stored.notes != "Saved without a collection" || stored.editedAt == nil {
			t.Fatalf("stored = %q/%v, want notes and edit time", stored.notes, stored.editedAt)
		}
	}
}

func TestBookmarkRESTClearsNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "rest-clear-notes@example.com", password: "password123"})
	collectionID := "rest-clear-collection"
	insertNotesCollection(t, testDB, userID, "rest-clear-workspace", collectionID)
	if _, err := testDB.Exec(t.Context(), `INSERT INTO bookmarks (id, user_id, collection_id, title, url, notes)
		VALUES ('rest-clear-bookmark', $1, $2, 'Clear', 'https://example.com', 'Previous notes')`, userID, collectionID); err != nil {
		t.Fatalf("insert bookmark: %v", err)
	}
	handler := NewBookmarkHandler(testDB, nil, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: syncTestLimits()})
	recorder := performHandlerRequestWithParam(t, userID, http.MethodPut, "/bookmarks/rest-clear-bookmark", marshalBookmarkRequest(t, model.BookmarkRequest{
		CollectionID: &collectionID, Title: "Clear", URL: "https://example.com", Notes: stringPtr(""),
	}), "id", "rest-clear-bookmark", handler.Update)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s, want 200", recorder.Code, recorder.Body.String())
	}
	if stored := readStoredBookmarkNotes(t, testDB, "rest-clear-bookmark"); stored.notes != "" {
		t.Fatalf("notes = %q, want explicitly cleared", stored.notes)
	}
}

func TestBookmarkRESTCreateNotesLimitCountsRunes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "rest-limit-notes@example.com", password: "password123"})
	handler := NewBookmarkHandler(testDB, nil, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: syncTestLimits()})
	longest := strings.Repeat("笔", model.MaxBookmarkNotesLength)
	var created model.Bookmark
	decodeHandlerResponse(t, performHandlerRequest(t, userID, http.MethodPost, "/bookmarks", marshalBookmarkRequest(t, model.BookmarkRequest{
		Title: "Longest", URL: "https://example.com", Notes: &longest,
	}), handler.Create), http.StatusCreated, &created)
	if stored := readStoredBookmarkNotes(t, testDB, created.ID); stored.notes != longest {
		t.Fatalf("stored note length = %d runes, want %d", len([]rune(stored.notes)), model.MaxBookmarkNotesLength)
	}
	tooLong := longest + "!"
	recorder := performHandlerRequest(t, userID, http.MethodPost, "/bookmarks", marshalBookmarkRequest(t, model.BookmarkRequest{
		Title: "Rejected", URL: "https://example.com", Notes: &tooLong,
	}), handler.Create)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400", recorder.Code, recorder.Body.String())
	}
	assertEntityCount(t, testDB, `SELECT COUNT(*) FROM bookmarks`, 1)
}

func TestBookmarkRESTListRejectsScanFailure(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "rest-list-scan@example.com", password: "password123"})
	insertNotesCollection(t, testDB, userID, "rest-scan-workspace", "rest-scan-collection")
	// A nullable legacy favicon cannot be scanned into the response's string.
	if _, err := testDB.Exec(t.Context(), `INSERT INTO bookmarks (id, user_id, collection_id, title, url, favicon_url, description)
		VALUES ('rest-scan-bookmark', $1, 'rest-scan-collection', 'Scan failure', 'https://example.com', NULL, '')`, userID); err != nil {
		t.Fatalf("insert bookmark: %v", err)
	}
	handler := NewBookmarkHandler(testDB, nil, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: syncTestLimits()})
	recorder := performHandlerRequest(t, userID, http.MethodGet, "/bookmarks", nil, handler.List)
	if recorder.Code != http.StatusInternalServerError || recorder.Body.String() != `{"error":"failed to list bookmarks"}` {
		t.Fatalf("status = %d body=%s, want generic 500", recorder.Code, recorder.Body.String())
	}
}

func TestWorkspaceLegacyRestoreSearchDocumentsIncludeNotes(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{email: "legacy-restore-notes@example.com", password: "password123"})
	insertNotesCollection(t, testDB, userID, "legacy-notes-workspace", "legacy-notes-collection")
	if _, err := testDB.Exec(t.Context(), `INSERT INTO bookmarks (id, user_id, collection_id, title, url, description, seq, is_trashed, notes)
		VALUES ('legacy-notes-bookmark', $1, 'legacy-notes-collection', 'Legacy notes', 'https://example.com', '', 1, 1, 'Restored legacy notes')`, userID); err != nil {
		t.Fatalf("insert bookmark: %v", err)
	}
	tx, err := testDB.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(t.Context())
	documents, err := restoreLegacyWorkspaceBookmarks(t.Context(), tx, userID, []string{"legacy-notes-collection"}, 1, 2, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("restore legacy search documents: %v", err)
	}
	if len(documents) != 1 || documents[0].Notes != "Restored legacy notes" {
		t.Fatalf("documents = %#v, want restored notes", documents)
	}
}
