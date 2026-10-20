package handler

import (
	"strings"
	"testing"
	"time"

	"github.com/TabSlate-dev/TabSlate-server/db"
	"github.com/TabSlate-dev/TabSlate-server/internal/model"
	"github.com/TabSlate-dev/TabSlate-server/internal/search"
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
