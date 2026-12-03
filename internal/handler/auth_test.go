package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tabslate-dev/tabslate-server/billing"
	"github.com/tabslate-dev/tabslate-server/billing/local"
	"github.com/tabslate-dev/tabslate-server/db"
	iauth "github.com/tabslate-dev/tabslate-server/internal/auth"
	"github.com/tabslate-dev/tabslate-server/internal/captcha"
	"github.com/tabslate-dev/tabslate-server/internal/mailer"
	"github.com/tabslate-dev/tabslate-server/internal/middleware"
	"github.com/tabslate-dev/tabslate-server/internal/model"
	"github.com/tabslate-dev/tabslate-server/internal/ratelimit"
	"github.com/tabslate-dev/tabslate-server/internal/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestParseLang(t *testing.T) {
	tests := []struct {
		name       string
		acceptLang string
		want       string
	}{
		{name: "zh-CN", acceptLang: "zh-CN,zh;q=0.9,en;q=0.8", want: "zh"},
		{name: "zh", acceptLang: "zh", want: "zh"},
		{name: "zh-TW", acceptLang: "zh-TW,zh;q=0.9", want: "zh"},
		{name: "en-US", acceptLang: "en-US,en;q=0.9", want: "en"},
		{name: "en", acceptLang: "en", want: "en"},
		{name: "fr-FR", acceptLang: "fr-FR,fr;q=0.9", want: "en"},
		{name: "empty", acceptLang: "", want: "en"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseLang(tc.acceptLang); got != tc.want {
				t.Fatalf("parseLang(%q) = %q, want %q", tc.acceptLang, got, tc.want)
			}
		})
	}
}

func TestRegister_registrationClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	body := `{"email":"test@example.com","password":"test123456","name":"Test"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	h := &AuthHandler{registrationOpen: false}
	h.Register(c)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
	var resp map[string]string
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["error"] != "registration is disabled on this instance" {
		t.Errorf("unexpected error: %q", resp["error"])
	}
}

func TestDeleteAccount_MissingPassword(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/delete-account", strings.NewReader(`{}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h := &AuthHandler{}
	h.DeleteAccount(c)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", w.Code)
	}
}

func TestLogin_ReturnsErrorWhenLastLoginUpdateFails(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "update-fails@example.com",
		password: "Password123",
	})

	if _, err := testDB.Exec(t.Context(), `ALTER TABLE users DROP COLUMN last_login_at`); err != nil {
		t.Fatalf("drop last_login_at: %v", err)
	}

	h := newAuthTestHandler(testDB)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"update-fails@example.com","password":"Password123"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.Login(c)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d body=%s", w.Code, w.Body.String())
	}

	var refreshTokenCount int
	if err := testDB.QueryRow(t.Context(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, userID).Scan(&refreshTokenCount); err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	if refreshTokenCount != 0 {
		t.Fatalf("expected no refresh tokens, got %d", refreshTokenCount)
	}
}

func TestLogin_DoesNotUpdateLastLoginAtWhenTokenIssuanceFails(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:               "token-fails@example.com",
		password:            "Password123",
		deletionRequestedAt: int64Ptr(1_700_000_000),
	})

	if _, err := testDB.Exec(t.Context(), `DROP TABLE refresh_tokens`); err != nil {
		t.Fatalf("drop refresh_tokens: %v", err)
	}

	h := newAuthTestHandler(testDB)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"token-fails@example.com","password":"Password123"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.Login(c)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d body=%s", w.Code, w.Body.String())
	}

	var lastLoginAt *int64
	if err := testDB.QueryRow(t.Context(), `SELECT last_login_at FROM users WHERE id = $1`, userID).Scan(&lastLoginAt); err != nil {
		t.Fatalf("read last_login_at: %v", err)
	}
	if lastLoginAt != nil {
		t.Fatalf("expected last_login_at to remain NULL, got %d", *lastLoginAt)
	}
}

func TestRefresh_ConsumesConcurrentRequestsOnlyOnce(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "concurrent-refresh@example.com",
		password: "Password123",
	})
	h := newAuthTestHandler(testDB)
	issued, err := h.issueTokens(&model.User{ID: userID})
	if err != nil {
		t.Fatalf("issue refresh token: %v", err)
	}

	if _, err := testDB.Exec(t.Context(), `
		CREATE OR REPLACE FUNCTION test_delay_refresh_token_delete() RETURNS trigger AS $$
		BEGIN
			PERFORM pg_sleep(0.2);
			RETURN OLD;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER test_delay_refresh_token_delete
		BEFORE DELETE ON refresh_tokens
		FOR EACH ROW EXECUTE FUNCTION test_delay_refresh_token_delete();
	`); err != nil {
		t.Fatalf("create refresh delete trigger: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testDB.Exec(context.Background(), `DROP TRIGGER IF EXISTS test_delay_refresh_token_delete ON refresh_tokens`)
		_, _ = testDB.Exec(context.Background(), `DROP FUNCTION IF EXISTS test_delay_refresh_token_delete()`)
	})

	start := make(chan struct{})
	ready := make(chan struct{}, 2)
	statuses := make(chan int, 2)
	var requests sync.WaitGroup
	requests.Add(2)
	for range 2 {
		go func() {
			defer requests.Done()
			ready <- struct{}{}
			<-start

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(
				http.MethodPost,
				"/auth/refresh",
				strings.NewReader(`{"refresh_token":"`+issued.RefreshToken+`"}`),
			)
			c.Request.Header.Set("Content-Type", "application/json")
			h.Refresh(c)
			statuses <- w.Code
		}()
	}

	<-ready
	<-ready
	close(start)
	requests.Wait()
	close(statuses)

	statusCount := map[int]int{}
	for status := range statuses {
		statusCount[status]++
	}
	if statusCount[http.StatusOK] != 1 || statusCount[http.StatusUnauthorized] != 1 {
		t.Fatalf("refresh statuses = %#v, want one 200 and one 401", statusCount)
	}

	var refreshTokenCount int
	if err := testDB.QueryRow(t.Context(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, userID).Scan(&refreshTokenCount); err != nil {
		t.Fatalf("count replacement refresh tokens: %v", err)
	}
	if refreshTokenCount != 1 {
		t.Fatalf("refresh token count = %d, want 1", refreshTokenCount)
	}
}

func TestRefresh_RotatingOneDeviceDoesNotRevokeAnotherDevice(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "multi-device-refresh@example.com",
		password: "Password123",
	})
	h := newAuthTestHandler(testDB)
	user := &model.User{ID: userID}
	deviceA, err := h.issueTokens(user)
	if err != nil {
		t.Fatalf("issue device A token: %v", err)
	}
	deviceB, err := h.issueTokens(user)
	if err != nil {
		t.Fatalf("issue device B token: %v", err)
	}

	refresh := func(refreshToken string) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(
			http.MethodPost,
			"/auth/refresh",
			strings.NewReader(`{"refresh_token":"`+refreshToken+`"}`),
		)
		c.Request.Header.Set("Content-Type", "application/json")
		h.Refresh(c)
		return w.Code
	}

	if status := refresh(deviceA.RefreshToken); status != http.StatusOK {
		t.Fatalf("device A refresh status = %d, want %d", status, http.StatusOK)
	}
	if status := refresh(deviceB.RefreshToken); status != http.StatusOK {
		t.Fatalf("device B refresh status = %d, want %d", status, http.StatusOK)
	}

	var refreshTokenCount int
	if err := testDB.QueryRow(t.Context(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, userID).Scan(&refreshTokenCount); err != nil {
		t.Fatalf("count device refresh tokens: %v", err)
	}
	if refreshTokenCount != 2 {
		t.Fatalf("refresh token count = %d, want 2", refreshTokenCount)
	}
}

func TestDeleteAccount_SchedulesDeletionForValidPassword(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "delete-me@example.com",
		password: "Password123",
		name:     "Delete Me",
	})

	h := newAuthTestHandler(testDB)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(middleware.UserIDKey, userID)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/delete-account", strings.NewReader(`{"password":"Password123"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.DeleteAccount(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		ScheduledAt int64 `json:"scheduled_at"`
		ExecutesAt  int64 `json:"executes_at"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got, want := resp.ExecutesAt-resp.ScheduledAt, int64((30 * 24 * time.Hour).Seconds()); got != want {
		t.Fatalf("expected 30 day delay, got %d seconds", got)
	}

	var scheduledAt *int64
	var reminderSentAt *int64
	if err := testDB.QueryRow(t.Context(), `SELECT deletion_requested_at, deletion_reminder_sent_at FROM users WHERE id = $1`, userID).Scan(&scheduledAt, &reminderSentAt); err != nil {
		t.Fatalf("read deletion state: %v", err)
	}
	if scheduledAt == nil {
		t.Fatal("expected deletion_requested_at to be set")
	}
	if *scheduledAt != resp.ScheduledAt {
		t.Fatalf("expected deletion_requested_at %d, got %d", resp.ScheduledAt, *scheduledAt)
	}
	if reminderSentAt != nil {
		t.Fatalf("expected deletion_reminder_sent_at to be NULL, got %d", *reminderSentAt)
	}
}

func TestDeleteAccount_CancelsActiveSubscriptionAtPeriodEnd(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "paid-delete@example.com",
		password: "Password123",
		name:     "Paid User",
	})

	var cancelSawTokenCount int
	var cancelSawValidAfter int64
	var cancelSawDeletionAt *int64
	mgr := &spyCancelBillingManager{
		mockBillingManager: &mockBillingManager{},
		onCancel: func(ctx context.Context, uid string) error {
			if err := testDB.QueryRow(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, uid).Scan(&cancelSawTokenCount); err != nil {
				return err
			}
			if err := testDB.QueryRow(ctx, `SELECT token_valid_after, deletion_requested_at FROM users WHERE id = $1`, uid).Scan(&cancelSawValidAfter, &cancelSawDeletionAt); err != nil {
				return err
			}
			return nil
		},
	}
	h := newAuthTestHandlerWithBilling(testDB, mgr)
	if _, err := h.issueTokens(&model.User{ID: userID}); err != nil {
		t.Fatalf("issue tokens: %v", err)
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(middleware.UserIDKey, userID)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/delete-account", strings.NewReader(`{"password":"Password123"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.DeleteAccount(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	if mgr.cancelCalls != 1 {
		t.Fatalf("Cancel call count = %d, want 1", mgr.cancelCalls)
	}
	if mgr.lastCancelUserID != userID {
		t.Fatalf("Cancel userID = %q, want %q", mgr.lastCancelUserID, userID)
	}
	if cancelSawTokenCount != 1 || cancelSawValidAfter != 0 || cancelSawDeletionAt != nil {
		t.Fatalf("Cancel was not invoked before revoking tokens/scheduling deletion: tokens=%d validAfter=%d deletionAt=%v", cancelSawTokenCount, cancelSawValidAfter, cancelSawDeletionAt)
	}

	var resp struct {
		ScheduledAt int64 `json:"scheduled_at"`
		ExecutesAt  int64 `json:"executes_at"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ScheduledAt == 0 || resp.ExecutesAt <= resp.ScheduledAt {
		t.Fatalf("unexpected schedule response: %+v", resp)
	}

	var scheduledAt *int64
	var validAfter int64
	if err := testDB.QueryRow(t.Context(), `SELECT deletion_requested_at, token_valid_after FROM users WHERE id = $1`, userID).Scan(&scheduledAt, &validAfter); err != nil {
		t.Fatalf("read user state: %v", err)
	}
	if scheduledAt == nil || *scheduledAt != resp.ScheduledAt {
		t.Fatalf("deletion_requested_at = %v, want %d", scheduledAt, resp.ScheduledAt)
	}
	if validAfter == 0 {
		t.Fatal("expected token_valid_after to be advanced")
	}

	var refreshTokenCount int
	if err := testDB.QueryRow(t.Context(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, userID).Scan(&refreshTokenCount); err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	if refreshTokenCount != 0 {
		t.Fatalf("refresh token count = %d, want 0", refreshTokenCount)
	}
}

func TestDeleteAccount_IgnoresErrNoActiveSubscription(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "free-delete@example.com",
		password: "Password123",
		name:     "Free User",
	})

	mgr := &spyCancelBillingManager{
		mockBillingManager: &mockBillingManager{cancelErr: billing.ErrNoActiveSubscription},
	}
	h := newAuthTestHandlerWithBilling(testDB, mgr)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(middleware.UserIDKey, userID)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/delete-account", strings.NewReader(`{"password":"Password123"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.DeleteAccount(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	if mgr.cancelCalls != 1 {
		t.Fatalf("Cancel call count = %d, want 1", mgr.cancelCalls)
	}

	var scheduledAt *int64
	if err := testDB.QueryRow(t.Context(), `SELECT deletion_requested_at FROM users WHERE id = $1`, userID).Scan(&scheduledAt); err != nil {
		t.Fatalf("read deletion_requested_at: %v", err)
	}
	if scheduledAt == nil {
		t.Fatal("expected deletion_requested_at to be set")
	}
}

func TestDeleteAccount_AbortsWhenBillingCancelFails(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "cancel-fails@example.com",
		password: "Password123",
		name:     "Failing Cancel",
	})

	transientErr := errors.New("upstream billing provider down")
	mgr := &spyCancelBillingManager{
		mockBillingManager: &mockBillingManager{cancelErr: transientErr},
	}
	h := newAuthTestHandlerWithBilling(testDB, mgr)
	if _, err := h.issueTokens(&model.User{ID: userID}); err != nil {
		t.Fatalf("issue tokens: %v", err)
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(middleware.UserIDKey, userID)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/delete-account", strings.NewReader(`{"password":"Password123"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.DeleteAccount(c)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d body=%s", w.Code, w.Body.String())
	}
	if mgr.cancelCalls != 1 {
		t.Fatalf("Cancel call count = %d, want 1", mgr.cancelCalls)
	}

	var errResp map[string]string
	if err := json.NewDecoder(w.Body).Decode(&errResp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if errResp["error"] != "failed to cancel active subscription" {
		t.Fatalf("error = %q, want %q", errResp["error"], "failed to cancel active subscription")
	}
	if strings.Contains(w.Body.String(), transientErr.Error()) {
		t.Fatalf("response leaked internal billing error: %s", w.Body.String())
	}

	var scheduledAt *int64
	var validAfter int64
	if err := testDB.QueryRow(t.Context(), `SELECT deletion_requested_at, token_valid_after FROM users WHERE id = $1`, userID).Scan(&scheduledAt, &validAfter); err != nil {
		t.Fatalf("read user state: %v", err)
	}
	if scheduledAt != nil {
		t.Fatalf("expected deletion_requested_at to remain NULL, got %d", *scheduledAt)
	}
	if validAfter != 0 {
		t.Fatalf("expected token_valid_after to remain 0, got %d", validAfter)
	}

	var refreshTokenCount int
	if err := testDB.QueryRow(t.Context(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, userID).Scan(&refreshTokenCount); err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	if refreshTokenCount != 1 {
		t.Fatalf("refresh token count = %d, want 1", refreshTokenCount)
	}
}

func TestLogoutRevokesAuthenticatedAccessWithoutCurrentRefreshToken(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "logout-revocation@example.com",
		password: "Password123",
	})

	h := newAuthTestHandler(testDB)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(middleware.UserIDKey, userID)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/logout", strings.NewReader(`{"refresh_token":"already-removed"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.Logout(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var validAfter int64
	if err := testDB.QueryRow(t.Context(), `SELECT token_valid_after FROM users WHERE id = $1`, userID).Scan(&validAfter); err != nil {
		t.Fatalf("read token_valid_after: %v", err)
	}
	if validAfter == 0 {
		t.Fatal("token_valid_after was not advanced")
	}
}

func TestLoginRejectsAccountDeletionFinalizationWithoutIssuingTokens(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "finalizing-login@example.com",
		password: "Password123",
	})
	if _, err := testDB.Exec(t.Context(), `UPDATE users SET deletion_finalizing_at = $1 WHERE id = $2`, time.Now().Unix(), userID); err != nil {
		t.Fatalf("mark deletion finalizing: %v", err)
	}

	h := newAuthTestHandler(testDB)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"finalizing-login@example.com","password":"Password123"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.Login(c)

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusConflict, w.Body.String())
	}
	var refreshTokenCount int
	if err := testDB.QueryRow(t.Context(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, userID).Scan(&refreshTokenCount); err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	if refreshTokenCount != 0 {
		t.Fatalf("refresh token count = %d, want 0", refreshTokenCount)
	}
}

func TestMe_DerivesDeletionScheduledAtFromLatestDeletionOrLogin(t *testing.T) {
	testDB := openAuthTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:               "me@example.com",
		password:            "Password123",
		deletionRequestedAt: int64Ptr(1_700_000_000),
		lastLoginAt:         int64Ptr(1_700_000_100),
	})

	h := newAuthTestHandler(testDB)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(middleware.UserIDKey, userID)
	c.Request = httptest.NewRequest(http.MethodGet, "/auth/me", nil)

	h.Me(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		User model.User `json:"user"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	want := int64(1_700_000_100) + int64((30 * 24 * time.Hour).Seconds())
	if resp.User.DeletionScheduledAt == nil {
		t.Fatal("expected deletion_scheduled_at to be present")
	}
	if *resp.User.DeletionScheduledAt != want {
		t.Fatalf("expected deletion_scheduled_at %d, got %d", want, *resp.User.DeletionScheduledAt)
	}
}

type authTestUserSeed struct {
	email               string
	password            string
	name                string
	deletionRequestedAt *int64
	lastLoginAt         *int64
}

func openAuthTestDB(t *testing.T) *db.DB {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	testDB, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { testDB.Close() })

	if err := db.Migrate(testDB); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	if _, err := testDB.Exec(t.Context(), `TRUNCATE TABLE refresh_tokens, subscriptions, user_sync_seq, users RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate test db: %v", err)
	}

	return testDB
}

func insertAuthTestUser(t *testing.T, testDB *db.DB, seed authTestUserSeed) string {
	t.Helper()

	name := seed.name
	if name == "" {
		name = "Test User"
	}

	hash, err := iauth.HashPassword(seed.password)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}

	userID := uuid.NewString()
	now := time.Now().Unix()
	if _, err := testDB.Exec(
		t.Context(),
		`INSERT INTO users (id, name, email, password_hash, is_verified, created_at, updated_at, deletion_requested_at, last_login_at)
		 VALUES ($1, $2, $3, $4, TRUE, $5, $5, $6, $7)`,
		userID, name, seed.email, hash, now, seed.deletionRequestedAt, seed.lastLoginAt,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	return userID
}

type spyCancelBillingManager struct {
	*mockBillingManager
	cancelCalls      int
	lastCancelUserID string
	onCancel         func(ctx context.Context, userID string) error
}

func (m *spyCancelBillingManager) Cancel(ctx context.Context, userID string) error {
	m.cancelCalls++
	m.lastCancelUserID = userID
	if m.onCancel != nil {
		return m.onCancel(ctx, userID)
	}
	return m.mockBillingManager.Cancel(ctx, userID)
}

func newAuthTestHandler(testDB *db.DB) *AuthHandler {
	return newAuthTestHandlerWithBilling(testDB, local.New(testDB))
}

func newAuthTestHandlerWithBilling(testDB *db.DB, bp billing.Provider) *AuthHandler {
	return NewAuthHandler(
		testDB,
		"test-secret",
		bp,
		captcha.New("", ""),
		mailer.New(mailer.Config{}),
		ratelimit.NewInMemoryLimiter(),
		store.NewInMemoryCache(),
		3,
		24*time.Hour,
		5,
		15*time.Minute,
		true,
	)
}

func int64Ptr(v int64) *int64 {
	return &v
}
