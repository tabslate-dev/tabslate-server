package app

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tabslate-dev/tabslate-server/billing/local"
	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/infra"
)

func TestServer_InvalidateBillingCache(t *testing.T) {
	p, cleanup, err := infra.New("")
	if err != nil {
		t.Fatalf("infra.New: %v", err)
	}
	defer cleanup()

	s := &Server{infra: p}
	userID := "cache-user-1"
	key := "tabslate:billing:limits:" + userID
	if err := s.infra.Cache.Set(t.Context(), key, []byte(`{"max_bookmarks":50}`), time.Minute); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	if err := s.InvalidateBillingCache(t.Context(), userID); err != nil {
		t.Fatalf("InvalidateBillingCache: %v", err)
	}
	if _, found, _ := s.infra.Cache.Get(t.Context(), key); found {
		t.Fatalf("expected cache key %q to be deleted", key)
	}
}

func TestServer_BillingRoutesAndSyncSubscription(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	testDB, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer testDB.Close()
	if err := db.Migrate(testDB); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	if _, err := testDB.Exec(t.Context(), `TRUNCATE TABLE bookmarks, collections, group_tabs, groups, tags, workspaces, refresh_tokens, subscriptions, user_sync_seq, users RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := &Config{
		DatabaseURL:             dsn,
		JWTSecret:               "test-secret-key-at-least-32-bytes-long",
		Port:                    "0",
		GinMode:                 gin.TestMode,
		AllowRegistration:       true,
		RateLimitAuth:           10,
		RateLimitAuthWindow:     time.Minute,
		RateLimitSyncPush:       60,
		RateLimitSyncPushWindow: time.Minute,
		RateLimitSyncPull:       120,
		RateLimitSyncPullWindow: time.Minute,
		RateLimitSearch:         60,
		RateLimitSearchWindow:   time.Minute,
		TrashGraceDays:          7,
	}

	srv := New(cfg, testDB, local.New(testDB), ctx)
	defer srv.infraCleanup()

	routes := make(map[string]bool)
	for _, r := range srv.router.Routes() {
		routes[r.Method+" "+r.Path] = true
	}

	wantRoutes := []string{
		http.MethodGet + " /api/plan",
		http.MethodGet + " /api/subscription",
		http.MethodGet + " /api/limits",
		http.MethodGet + " /api/invoices",
		http.MethodGet + " /api/billing/catalog",
		http.MethodPost + " /api/billing/checkout",
		http.MethodPost + " /api/billing/change/preview",
		http.MethodPost + " /api/billing/change",
		http.MethodDelete + " /api/billing/change",
		http.MethodPost + " /api/billing/cancel",
		http.MethodPost + " /api/billing/resume",
		http.MethodPost + " /api/billing/payment-method",
		http.MethodPost + " /api/billing/sync",
	}
	for _, wr := range wantRoutes {
		if !routes[wr] {
			t.Errorf("missing expected route %q", wr)
		}
	}

	removedRoutes := []string{
		http.MethodPost + " /api/checkout",
		http.MethodDelete + " /api/subscription",
	}
	for _, rr := range removedRoutes {
		if routes[rr] {
			t.Errorf("legacy route %q should have been removed", rr)
		}
	}

	userID := "sync-sub-user-1"
	now := time.Now().Unix()
	if _, err := testDB.Exec(ctx, `
		INSERT INTO users (id, name, email, password_hash, is_verified, created_at, updated_at)
		VALUES ($1, 'Sync User', 'sync-user@example.com', 'hash', TRUE, $2, $2)`, userID, now); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := testDB.Exec(ctx, `
		INSERT INTO subscriptions (id, user_id, plan, status, created_at, updated_at)
		VALUES ('sub-1', $1, 'free', 'active', $2, $2)`, userID, now); err != nil {
		t.Fatalf("insert subscription: %v", err)
	}

	cacheKey := "tabslate:billing:limits:" + userID
	if err := srv.infra.Cache.Set(ctx, cacheKey, []byte(`{"max_bookmarks":100}`), time.Minute); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	if err := srv.SyncSubscription(ctx, userID, "pro", "active"); err != nil {
		t.Fatalf("SyncSubscription: %v", err)
	}
	if _, found, _ := srv.infra.Cache.Get(ctx, cacheKey); found {
		t.Fatalf("SyncSubscription did not invalidate %q", cacheKey)
	}
	var gotPlan string
	if err := testDB.QueryRow(ctx, `SELECT plan FROM subscriptions WHERE user_id = $1`, userID).Scan(&gotPlan); err != nil {
		t.Fatalf("query subscription: %v", err)
	}
	if gotPlan != "pro" {
		t.Fatalf("plan = %q, want %q", gotPlan, "pro")
	}
}
