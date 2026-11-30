package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tabslate-dev/tabslate-server/billing"
	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/middleware"
	"github.com/tabslate-dev/tabslate-server/internal/model"
	"github.com/tabslate-dev/tabslate-server/internal/pubsub"
	"github.com/gin-gonic/gin"
)

func hierarchyRequest(t *testing.T, d *db.DB, userID, method, id, body string, limits billing.Limits) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(r)
	c.Request = httptest.NewRequest(method, "/tags/"+id, bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(middleware.UserIDKey, userID)
	c.Params = gin.Params{{Key: "id", Value: id}}
	h := NewTagHandler(d, pubsub.NewInMemoryHub(), fixedLimitsProvider{limits: limits})
	switch method {
	case http.MethodGet:
		h.List(c)
	case http.MethodPost:
		h.Create(c)
	case http.MethodPut:
		h.Update(c)
	case http.MethodDelete:
		h.Delete(c)
	}
	c.Writer.WriteHeaderNow()
	return r
}

func hierarchyPush(t *testing.T, d *db.DB, userID, tags string, limits billing.Limits) *httptest.ResponseRecorder {
	t.Helper()
	var request model.SyncPushRequest
	if err := json.Unmarshal([]byte(`{"entities":{"tags":`+tags+`}}`), &request); err != nil {
		t.Fatal(err)
	}
	return pushSyncRequest(t, d, userID, limits, request)
}

func hierarchyUser(t *testing.T, d *db.DB) string {
	t.Helper()
	return insertAuthTestUser(t, d, authTestUserSeed{email: "hierarchy@example.com", password: "password123"})
}

func TestTagHierarchyRootIsExplicit(t *testing.T) {
	d := openSyncTestDB(t)
	user := hierarchyUser(t, d)
	r := hierarchyRequest(t, d, user, http.MethodPost, "", `{"name":"Root"}`, syncTestLimits())
	if r.Code != 201 {
		t.Fatalf("create status=%d body=%s", r.Code, r.Body.String())
	}
	var created map[string]json.RawMessage
	if err := json.Unmarshal(r.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if string(created["parent_id"]) != `""` {
		t.Fatalf("create root parent must be explicit: %s", r.Body.String())
	}
	response := pullSync(t, d, user, 0)
	if len(response.Entities.Tags) != 1 {
		t.Fatal("expected one tag")
	}
	encoded, err := json.Marshal(response.Entities.Tags[0])
	if err != nil {
		t.Fatal(err)
	}
	var pulled map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &pulled); err != nil {
		t.Fatal(err)
	}
	if string(pulled["parent_id"]) != `""` {
		t.Fatalf("pull root parent must be explicit: %s", encoded)
	}
	r = hierarchyRequest(t, d, user, http.MethodGet, "", "", syncTestLimits())
	var listed []map[string]json.RawMessage
	if err := json.Unmarshal(r.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || string(listed[0]["parent_id"]) != `""` {
		t.Fatalf("list root must be explicit: %s", r.Body.String())
	}
	var id string
	if err := json.Unmarshal(created["id"], &id); err != nil {
		t.Fatal(err)
	}
	r = hierarchyRequest(t, d, user, http.MethodPut, id, `{"name":"Root","color":"red"}`, syncTestLimits())
	if r.Code != 200 {
		t.Fatalf("update=%d %s", r.Code, r.Body.String())
	}
	if err := json.Unmarshal(r.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if string(created["parent_id"]) != `""` {
		t.Fatalf("update root must be explicit: %s", r.Body.String())
	}
}

func TestSyncTagHierarchyRejectsInvalidGraphs(t *testing.T) {
	cases := []struct {
		name, tags string
		rejected   []string
	}{
		{"self", `[{"id":"a","name":"A","parent_id":"a"}]`, []string{"a"}},
		{"cycle", `[{"id":"a","name":"A","parent_id":"b"},{"id":"b","name":"B","parent_id":"a"}]`, []string{"a", "b"}},
		{"missing parent", `[{"id":"a","name":"A","parent_id":"missing"}]`, []string{"a"}},
		{"rejected parent", `[{"id":"a","name":"bad/name"},{"id":"b","name":"B","parent_id":"a"}]`, []string{"a", "b"}},
		{"siblings", `[{"id":"a","name":" Go "},{"id":"b","name":"go"}]`, []string{"a", "b"}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			d := openSyncTestDB(t)
			user := hierarchyUser(t, d)
			r := hierarchyPush(t, d, user, tt.tags, syncTestLimits())
			assertSyncStatusOK(t, r)
			response := decodeSyncPushResponse(t, r)
			for _, id := range tt.rejected {
				found := false
				for _, rejection := range response.Rejected {
					if rejection.ID == id && rejection.Reason == "invalid_field" {
						found = true
					}
				}
				if !found {
					t.Errorf("missing invalid_field for %s: %s", id, r.Body.String())
				}
			}
		})
	}
}

func seedHierarchyTags(t *testing.T, d *db.DB, user string, tags []model.Tag) {
	t.Helper()
	for _, tag := range tags {
		if _, err := d.Exec(t.Context(), `INSERT INTO tags(id,user_id,name,color,parent_id,seq,updated_at,deleted_at) VALUES($1,$2,$3,$4,NULLIF($5,''),1,1,$6)`, tag.ID, user, tag.Name, tag.Color, tag.ParentID, tag.DeletedAt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(t.Context(), `INSERT INTO user_sync_seq(user_id,seq) VALUES($1,1) ON CONFLICT DO NOTHING`, user); err != nil {
		t.Fatal(err)
	}
}

func TestSyncTagHierarchyChildBeforeParentAndCompatibility(t *testing.T) {
	d := openSyncTestDB(t)
	user := hierarchyUser(t, d)
	r := hierarchyPush(t, d, user, `[{"id":"child","name":"Child","parent_id":"parent"},{"id":"parent","name":"Parent"}]`, syncTestLimits())
	assertSyncStatusOK(t, r)
	if rejected := decodeSyncPushResponse(t, r).Rejected; len(rejected) != 0 {
		t.Fatal(rejected)
	}
	r = hierarchyPush(t, d, user, `[{"id":"child","name":"Child","color":"red"}]`, syncTestLimits())
	assertSyncStatusOK(t, r)
	if rejected := decodeSyncPushResponse(t, r).Rejected; len(rejected) != 0 {
		t.Fatal(rejected)
	}
	var parent string
	if err := d.QueryRow(t.Context(), `SELECT parent_id FROM tags WHERE id='child'`).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if parent != "parent" {
		t.Fatalf("old sync lost parent=%q", parent)
	}
	r = hierarchyRequest(t, d, user, http.MethodPut, "child", `{"name":"Child","color":"blue"}`, syncTestLimits())
	if r.Code != 200 {
		t.Fatalf("old REST=%d %s", r.Code, r.Body.String())
	}
	var tag model.Tag
	if err := json.Unmarshal(r.Body.Bytes(), &tag); err != nil {
		t.Fatal(err)
	}
	if tag.ParentID == nil || *tag.ParentID != "parent" {
		t.Fatalf("old REST lost parent: %s", r.Body.String())
	}
	r = hierarchyRequest(t, d, user, http.MethodPut, "child", `{"name":"Child","parent_id":""}`, syncTestLimits())
	if r.Code != 200 {
		t.Fatalf("root move=%d %s", r.Code, r.Body.String())
	}
	if err := d.QueryRow(t.Context(), `SELECT COALESCE(parent_id,'') FROM tags WHERE id='child'`).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if parent != "" {
		t.Fatalf("explicit root did not clear parent=%q", parent)
	}
}

func TestSyncTagHierarchyUnavailableParentsAndQuota(t *testing.T) {
	t.Run("foreign parent", func(t *testing.T) {
		d := openSyncTestDB(t)
		user := hierarchyUser(t, d)
		other := insertAuthTestUser(t, d, authTestUserSeed{email: "other@example.com", password: "password123"})
		seedHierarchyTags(t, d, other, []model.Tag{hierarchyTag("foreign", "Foreign", "")})
		r := hierarchyPush(t, d, user, `[{"id":"foreign","name":"Hijack"},{"id":"child","name":"Child","parent_id":"foreign"}]`, syncTestLimits())
		assertSyncStatusOK(t, r)
		response := decodeSyncPushResponse(t, r)
		assertRejected(t, response, model.Rejected{ID: "foreign", Type: "tag", Reason: "stale"})
		assertRejected(t, response, model.Rejected{ID: "child", Type: "tag", Reason: "invalid_field", Field: "parent_id"})
	})
	t.Run("quota parent", func(t *testing.T) {
		d := openSyncTestDB(t)
		user := hierarchyUser(t, d)
		limits := syncTestLimits()
		limits.MaxTags = 1
		r := hierarchyPush(t, d, user, `[{"id":"first","name":"First"},{"id":"parent","name":"Parent"},{"id":"child","name":"Child","parent_id":"parent"}]`, limits)
		assertSyncStatusOK(t, r)
		response := decodeSyncPushResponse(t, r)
		assertRejected(t, response, model.Rejected{ID: "parent", Type: "tag", Reason: "quota_exceeded"})
		assertRejected(t, response, model.Rejected{ID: "child", Type: "tag", Reason: "invalid_field", Field: "parent_id"})
	})
	t.Run("invalid tags reserve no quota", func(t *testing.T) {
		d := openSyncTestDB(t)
		user := hierarchyUser(t, d)
		limits := syncTestLimits()
		limits.MaxTags = 1
		r := hierarchyPush(t, d, user, `[{"id":"invalid","name":"/"},{"id":"valid","name":"Valid"}]`, limits)
		assertSyncStatusOK(t, r)
		response := decodeSyncPushResponse(t, r)
		assertRejected(t, response, model.Rejected{ID: "invalid", Type: "tag", Reason: "invalid_field", Field: "name"})
		assertEntityCount(t, d, `SELECT COUNT(*) FROM tags WHERE id='valid'`, 1)
	})
	t.Run("stale resurrection", func(t *testing.T) {
		d := openSyncTestDB(t)
		user := hierarchyUser(t, d)
		deleted := int64(1)
		seedHierarchyTags(t, d, user, []model.Tag{{ID: "parent", Name: "Parent", DeletedAt: &deleted}})
		if _, err := d.Exec(t.Context(), `UPDATE tags SET updated_at=9223372036854775807 WHERE id='parent'`); err != nil {
			t.Fatal(err)
		}
		r := hierarchyPush(t, d, user, `[{"id":"parent","name":"Parent"},{"id":"child","name":"Child","parent_id":"parent"}]`, syncTestLimits())
		assertSyncStatusOK(t, r)
		response := decodeSyncPushResponse(t, r)
		assertRejected(t, response, model.Rejected{ID: "parent", Type: "tag", Reason: "stale"})
		assertRejected(t, response, model.Rejected{ID: "child", Type: "tag", Reason: "invalid_field", Field: "parent_id"})
	})
}

func TestTagHierarchyRESTDeletionPromotesWithOneSequence(t *testing.T) {
	d := openSyncTestDB(t)
	user := hierarchyUser(t, d)
	seedHierarchyTags(t, d, user, []model.Tag{hierarchyTag("p", "Parent", ""), hierarchyTag("child", "Go", "p"), hierarchyTag("deep", "Deep", "child"), hierarchyTag("go", "Go", ""), hierarchyTag("go2", "Go (2)", "")})
	r := hierarchyRequest(t, d, user, http.MethodDelete, "p", "", syncTestLimits())
	if r.Code != 204 {
		t.Fatalf("delete=%d %s", r.Code, r.Body.String())
	}
	response := pullSync(t, d, user, 1)
	if len(response.Entities.Tags) != 2 {
		t.Fatalf("changes=%#v", response.Entities.Tags)
	}
	for _, tag := range response.Entities.Tags {
		if tag.Seq != 2 {
			t.Fatalf("seq=%d", tag.Seq)
		}
		if tag.ID == "child" && (tag.Name != "Go (3)" || tag.ParentID == nil || *tag.ParentID != "") {
			t.Fatalf("child=%#v", tag)
		}
	}
	var parent string
	if err := d.QueryRow(t.Context(), `SELECT parent_id FROM tags WHERE id='deep'`).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if parent != "child" {
		t.Fatalf("descendant lost parent=%q", parent)
	}
}

func TestSyncTagHierarchyTombstoneDoesNotPromote(t *testing.T) {
	d := openSyncTestDB(t)
	user := hierarchyUser(t, d)
	seedHierarchyTags(t, d, user, []model.Tag{hierarchyTag("p", "Parent", ""), hierarchyTag("c", "Child", "p")})
	r := hierarchyPush(t, d, user, `[{"id":"p","name":"Parent","parent_id":"missing","deleted_at":1}]`, syncTestLimits())
	assertSyncStatusOK(t, r)
	if rejected := decodeSyncPushResponse(t, r).Rejected; len(rejected) != 0 {
		t.Fatal(rejected)
	}
	var parent string
	var seq int64
	if err := d.QueryRow(t.Context(), `SELECT parent_id,seq FROM tags WHERE id='c'`).Scan(&parent, &seq); err != nil {
		t.Fatal(err)
	}
	if parent != "p" || seq != 1 {
		t.Fatalf("push independently promoted child parent=%q seq=%d", parent, seq)
	}
}

func TestTagHierarchyMigrationPreservesOldRecords(t *testing.T) {
	d := openSyncTestDB(t)
	user := hierarchyUser(t, d)
	// Recreate the pre-parent schema on this dedicated, disposable test database.
	if _, err := d.Exec(t.Context(), `ALTER TABLE tags DROP COLUMN IF EXISTS parent_id`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(t.Context(), `INSERT INTO tags(id,user_id,name,color,seq,updated_at) VALUES('old',$1,'old/name','blue',1,1)`, user); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.Migrate(d); err != nil {
			t.Fatal(err)
		}
	}
	var name string
	var parent *string
	if err := d.QueryRow(t.Context(), `SELECT name,parent_id FROM tags WHERE id='old'`).Scan(&name, &parent); err != nil {
		t.Fatal(err)
	}
	if name != "old/name" || parent != nil {
		t.Fatalf("legacy migration name=%q parent=%v", name, parent)
	}
}

func TestTagHierarchyRESTSharesValidation(t *testing.T) {
	d := openSyncTestDB(t)
	user := hierarchyUser(t, d)
	seedHierarchyTags(t, d, user, []model.Tag{hierarchyTag("p", "P", ""), hierarchyTag("a", "Go", "p"), hierarchyTag("b", "go", ""), hierarchyTag("legacy", "old/name", "")})
	for _, tt := range []struct{ method, id, body, field string }{
		{http.MethodPost, "", `{"name":"bad/name"}`, "name"},
		{http.MethodPost, "", `{"name":"GO"}`, "name"},
		{http.MethodPost, "", `{"name":"New","parent_id":"missing"}`, "parent_id"},
		{http.MethodPut, "p", `{"name":"P","parent_id":"a"}`, "parent_id"},
		{http.MethodPut, "a", `{"name":"Go","parent_id":""}`, "parent_id"},
	} {
		r := hierarchyRequest(t, d, user, tt.method, tt.id, tt.body, syncTestLimits())
		var result struct {
			Field string `json:"field"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if r.Code != 400 || result.Field != tt.field {
			t.Fatalf("%s %s: status=%d body=%s", tt.method, tt.id, r.Code, r.Body.String())
		}
	}
	r := hierarchyRequest(t, d, user, http.MethodPut, "legacy", `{"name":"old/name","color":"red"}`, syncTestLimits())
	if r.Code != 200 {
		t.Fatalf("legacy color edit=%d %s", r.Code, r.Body.String())
	}
}

func TestTagHierarchyConcurrentOpposingMoves(t *testing.T) {
	d := openSyncTestDB(t)
	user := hierarchyUser(t, d)
	seedHierarchyTags(t, d, user, []model.Tag{hierarchyTag("a", "A", ""), hierarchyTag("b", "B", "")})
	blocker, err := d.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(t.Context())
	if _, err := blocker.Exec(t.Context(), `SELECT seq FROM user_sync_seq WHERE user_id=$1 FOR UPDATE`, user); err != nil {
		t.Fatal(err)
	}
	type moveResult struct {
		id, body string
		response *httptest.ResponseRecorder
	}
	results := make(chan moveResult, 2)
	for _, move := range []struct{ id, body string }{{"a", `{"name":"A","parent_id":"b"}`}, {"b", `{"name":"B","parent_id":"a"}`}} {
		go func(id, body string) {
			results <- moveResult{id, body, hierarchyRequest(t, d, user, http.MethodPut, id, body, syncTestLimits())}
		}(move.id, move.body)
	}
	// Both requests must have taken their snapshots and reached the shared
	// user-sequence lock before either can observe the other's completed edit.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := d.QueryRow(t.Context(), `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%INSERT INTO user_sync_seq%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("concurrent writers did not reach sequence lock: %d", waiting)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := blocker.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	committed := 0
	for range 2 {
		result := <-results
		if result.response.Code == 200 {
			committed++
			continue
		}
		if result.response.Code != 503 && result.response.Code != 400 {
			t.Fatalf("move status=%d body=%s", result.response.Code, result.response.Body.String())
		}
		retry := hierarchyRequest(t, d, user, http.MethodPut, result.id, result.body, syncTestLimits())
		var rejection struct {
			Field  string `json:"field"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(retry.Body.Bytes(), &rejection); err != nil {
			t.Fatal(err)
		}
		if retry.Code != 400 || rejection.Field != "parent_id" || rejection.Reason != "invalid_field" {
			t.Fatalf("retry=%d %s", retry.Code, retry.Body.String())
		}
	}
	if committed != 1 {
		t.Fatalf("committed opposing moves=%d", committed)
	}
	var edges int
	if err := d.QueryRow(t.Context(), `SELECT COUNT(*) FROM tags WHERE user_id=$1 AND parent_id IS NOT NULL`, user).Scan(&edges); err != nil {
		t.Fatal(err)
	}
	if edges != 1 {
		t.Fatalf("committed edges=%d", edges)
	}
}
