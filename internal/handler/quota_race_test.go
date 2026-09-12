package handler

import (
	"net/http"
	"sync"
	"testing"
)

// TestWorkspaceCreateQuotaRaceAdmitsOnlyOneAtLimit covers a race where every
// REST create handler read the quota count before opening its own write
// transaction: at READ COMMITTED, concurrent requests could all observe the
// same below-limit count and each independently commit, exceeding the plan
// cap. The fix moves the count inside a Serializable transaction alongside
// the insert, so Postgres aborts every conflicting transaction but one.
func TestWorkspaceCreateQuotaRaceAdmitsOnlyOneAtLimit(t *testing.T) {
	testDB, userID, wsHandler := newWorkspaceRouteTest(t, "workspace-quota-race@example.com")

	limits := syncTestLimits()
	limits.MaxWorkspaces = 1
	wsHandler.billing = fixedLimitsProvider{limits: limits}

	const attempts = 8
	var wg sync.WaitGroup
	statuses := make([]int, attempts)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := []byte(`{"name":"Race"}`)
			recorder := performHandlerRequest(t, userID, http.MethodPost, "/workspaces", body, wsHandler.Create)
			statuses[i] = recorder.Code
		}(i)
	}
	wg.Wait()

	created := 0
	for _, status := range statuses {
		if status == http.StatusCreated {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("created = %d successful requests, want exactly 1 (statuses=%v)", created, statuses)
	}

	assertEntityCount(t, testDB, `SELECT COUNT(*) FROM workspaces WHERE user_id = '`+userID+`' AND is_deleted < 2`, 1)
}
