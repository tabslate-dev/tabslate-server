package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tabslate-dev/tabslate-server/billing"
	"github.com/tabslate-dev/tabslate-server/billing/local"
	"github.com/tabslate-dev/tabslate-server/internal/middleware"
	"github.com/tabslate-dev/tabslate-server/internal/ratelimit"
	"github.com/tabslate-dev/tabslate-server/internal/store"
)

type mockBillingManager struct {
	limits *billing.Limits
	sub    *billing.Subscription

	catalogEntries []billing.CatalogEntry
	catalogErr     error

	checkoutURL  string
	checkoutErr  error
	lastCheckout struct {
		user     billing.UserInfo
		plan     billing.Plan
		interval string
	}

	previewResp *billing.ChangePreview
	previewErr  error

	changeResp *billing.ChangeResult
	changeErr  error

	cancelPendingErr error
	cancelErr        error
	resumeErr        error

	paymentMethodURL string
	paymentMethodErr error

	invoices    []billing.Invoice
	invoicesErr error

	syncErr error
}

func (m *mockBillingManager) OnUserCreated(context.Context, billing.UserInfo) error { return nil }

func (m *mockBillingManager) GetLimits(context.Context, string) (*billing.Limits, error) {
	if m.limits != nil {
		return m.limits, nil
	}
	return &billing.Limits{MaxWorkspaces: 10, MaxBookmarks: 1000, MaxCollections: -1, MaxTags: 100, MaxSavedGroups: 50, TrashGraceDays: 30}, nil
}

func (m *mockBillingManager) GetSubscription(context.Context, string) (*billing.Subscription, error) {
	if m.sub != nil {
		return m.sub, nil
	}
	return &billing.Subscription{Plan: billing.PlanFree, Status: "active"}, nil
}

func (m *mockBillingManager) Catalog(context.Context) ([]billing.CatalogEntry, error) {
	return m.catalogEntries, m.catalogErr
}

func (m *mockBillingManager) CreateCheckout(_ context.Context, user billing.UserInfo, plan billing.Plan, interval string) (string, error) {
	m.lastCheckout.user = user
	m.lastCheckout.plan = plan
	m.lastCheckout.interval = interval
	return m.checkoutURL, m.checkoutErr
}

func (m *mockBillingManager) PreviewChange(context.Context, string, billing.Plan, string) (*billing.ChangePreview, error) {
	return m.previewResp, m.previewErr
}

func (m *mockBillingManager) ChangePlan(context.Context, string, billing.Plan, string) (*billing.ChangeResult, error) {
	return m.changeResp, m.changeErr
}

func (m *mockBillingManager) CancelPendingChange(context.Context, string) error {
	return m.cancelPendingErr
}

func (m *mockBillingManager) Cancel(context.Context, string) error {
	return m.cancelErr
}

func (m *mockBillingManager) Resume(context.Context, string) error {
	return m.resumeErr
}

func (m *mockBillingManager) CreatePaymentMethodSession(context.Context, string) (string, error) {
	return m.paymentMethodURL, m.paymentMethodErr
}

func (m *mockBillingManager) ListInvoices(context.Context, string, int, int) ([]billing.Invoice, error) {
	return m.invoices, m.invoicesErr
}

func (m *mockBillingManager) Sync(context.Context, string) error {
	return m.syncErr
}

var (
	_ billing.Provider = (*mockBillingManager)(nil)
	_ billing.Manager  = (*mockBillingManager)(nil)
)

func setupBillingTestRouter(h *BillingHandler, limiter ratelimit.Limiter, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(middleware.UserIDKey, userID)
		c.Next()
	})

	api := r.Group("/api")
	{
		api.GET("/plan", h.GetPlan)
		api.GET("/subscription", h.GetSubscription)
		api.GET("/limits", h.GetLimits)
		api.GET("/invoices", h.ListInvoices)

		bm := api.Group("/billing")
		{
			bm.GET("/catalog", h.Catalog)
			bm.POST("/checkout", middleware.RateLimitByUser(limiter, 10, time.Minute), h.CreateCheckout)
			bm.POST("/change/preview", middleware.RateLimitByUser(limiter, 10, time.Minute), h.PreviewChange)
			bm.POST("/change", middleware.RateLimitByUser(limiter, 10, time.Minute), h.ChangePlan)
			bm.DELETE("/change", middleware.RateLimitByUser(limiter, 10, time.Minute), h.CancelPendingChange)
			bm.POST("/cancel", middleware.RateLimitByUser(limiter, 10, time.Minute), h.Cancel)
			bm.POST("/resume", middleware.RateLimitByUser(limiter, 10, time.Minute), h.Resume)
			bm.POST("/payment-method", middleware.RateLimitByUser(limiter, 10, time.Minute), h.CreatePaymentMethodSession)
			bm.POST("/sync", middleware.RateLimitByUser(limiter, 6, time.Minute), h.Sync)
		}
	}
	return r
}

func doBillingJSONRequest(t *testing.T, r http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reqBody *bytes.Buffer
	if body != "" {
		reqBody = bytes.NewBufferString(body)
	} else {
		reqBody = &bytes.Buffer{}
	}
	req := httptest.NewRequest(method, path, reqBody)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestBillingHandler_OSSProviderReturnsBillingDisabledAnd404(t *testing.T) {
	cache := store.NewInMemoryCache()
	defer cache.Close()
	limiter := ratelimit.NewInMemoryLimiter()
	defer limiter.Close()

	h := NewBillingHandler(local.New(nil), cache, nil)
	r := setupBillingTestRouter(h, limiter, "oss-user-1")

	planRec := doBillingJSONRequest(t, r, http.MethodGet, "/api/plan", "")
	if planRec.Code != http.StatusOK {
		t.Fatalf("GET /api/plan status = %d, body = %s", planRec.Code, planRec.Body.String())
	}
	var planBody struct {
		Billing struct {
			Enabled bool `json:"enabled"`
		} `json:"billing"`
	}
	if err := json.Unmarshal(planRec.Body.Bytes(), &planBody); err != nil {
		t.Fatalf("decode /api/plan: %v", err)
	}
	if planBody.Billing.Enabled {
		t.Fatalf("expected billing.enabled = false for OSS provider, got true")
	}

	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/billing/catalog", ""},
		{http.MethodPost, "/api/billing/checkout", `{"plan":"pro","interval":"month"}`},
		{http.MethodPost, "/api/billing/change/preview", `{"plan":"premium","interval":"month"}`},
		{http.MethodPost, "/api/billing/change", `{"plan":"premium","interval":"month"}`},
		{http.MethodDelete, "/api/billing/change", ""},
		{http.MethodPost, "/api/billing/cancel", ""},
		{http.MethodPost, "/api/billing/resume", ""},
		{http.MethodPost, "/api/billing/payment-method", ""},
		{http.MethodPost, "/api/billing/sync", ""},
		{http.MethodGet, "/api/invoices", ""},
	}

	for _, ep := range endpoints {
		rec := doBillingJSONRequest(t, r, ep.method, ep.path, ep.body)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404 (body=%s)", ep.method, ep.path, rec.Code, rec.Body.String())
			continue
		}
		var errBody map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Errorf("%s %s decode error body: %v", ep.method, ep.path, err)
			continue
		}
		if errBody["error"] != "billing_not_available" {
			t.Errorf("%s %s error = %q, want %q", ep.method, ep.path, errBody["error"], "billing_not_available")
		}
	}
}

func TestBillingHandler_ManagerRoutesAndErrorMapping(t *testing.T) {
	periodEnd := int64(1800000000)
	effectiveAt := int64(1800000000)
	subtotal := int64(500)
	tax := int64(50)

	mgr := &mockBillingManager{
		sub: &billing.Subscription{
			Plan:              billing.PlanPro,
			Status:            "active",
			Interval:          billing.IntervalMonth,
			CurrentPeriodEnd:  &periodEnd,
			CancelAtPeriodEnd: true,
			PendingChange: &billing.PendingChange{
				Plan:        billing.PlanFree,
				Interval:    billing.IntervalMonth,
				EffectiveAt: effectiveAt,
			},
		},
		catalogEntries: []billing.CatalogEntry{
			{
				Plan: billing.PlanPro,
				Limits: billing.Limits{
					MaxWorkspaces: 10,
				},
				Prices: []billing.PriceOption{
					{Interval: billing.IntervalMonth, UnitAmount: 500, Currency: "usd"},
				},
			},
		},
		checkoutURL: "https://checkout.example.com/session_123",
		previewResp: &billing.ChangePreview{
			Effective:   billing.EffectiveNow,
			AmountDue:   550,
			Currency:    "usd",
			EffectiveAt: &effectiveAt,
			Subtotal:    &subtotal,
			Tax:         &tax,
		},
		changeResp: &billing.ChangeResult{
			Effective: billing.EffectiveNow,
			ActionURL: "https://billing.example.com/invoice/inv_1",
		},
		paymentMethodURL: "https://billing.example.com/portal/pm_1",
		invoices: []billing.Invoice{
			{
				ID:        "inv_1",
				Amount:    550,
				Currency:  "usd",
				Status:    "paid",
				IssuedAt:  1700000000,
				PdfURL:    "https://billing.example.com/inv_1.pdf",
				HostedURL: "https://billing.example.com/inv_1",
			},
		},
	}

	cache := store.NewInMemoryCache()
	defer cache.Close()
	limiter := ratelimit.NewInMemoryLimiter()
	defer limiter.Close()

	userID := "cloud-user-1"
	h := NewBillingHandler(mgr, cache, nil)
	r := setupBillingTestRouter(h, limiter, userID)

	t.Run("GET /api/plan includes billing.enabled=true and extended subscription fields", func(t *testing.T) {
		rec := doBillingJSONRequest(t, r, http.MethodGet, "/api/plan", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Subscription billing.Subscription `json:"subscription"`
			Billing      struct {
				Enabled bool `json:"enabled"`
			} `json:"billing"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.Billing.Enabled {
			t.Fatalf("expected billing.enabled = true")
		}
		if resp.Subscription.Interval != billing.IntervalMonth {
			t.Errorf("interval = %q, want %q", resp.Subscription.Interval, billing.IntervalMonth)
		}
		if !resp.Subscription.CancelAtPeriodEnd {
			t.Errorf("cancel_at_period_end = false, want true")
		}
		if resp.Subscription.PendingChange == nil || resp.Subscription.PendingChange.Plan != billing.PlanFree {
			t.Errorf("pending_change = %#v, want plan=free", resp.Subscription.PendingChange)
		}
	})

	t.Run("GET /api/billing/catalog and GET /api/invoices", func(t *testing.T) {
		catRec := doBillingJSONRequest(t, r, http.MethodGet, "/api/billing/catalog", "")
		if catRec.Code != http.StatusOK {
			t.Fatalf("catalog status = %d, body = %s", catRec.Code, catRec.Body.String())
		}
		invRec := doBillingJSONRequest(t, r, http.MethodGet, "/api/invoices", "")
		if invRec.Code != http.StatusOK {
			t.Fatalf("invoices status = %d, body = %s", invRec.Code, invRec.Body.String())
		}
		var invs []billing.Invoice
		if err := json.Unmarshal(invRec.Body.Bytes(), &invs); err != nil {
			t.Fatalf("decode invoices: %v", err)
		}
		if len(invs) != 1 || invs[0].HostedURL != "https://billing.example.com/inv_1" {
			t.Fatalf("invoices = %#v, want hosted_url populated", invs)
		}
	})

	t.Run("POST /api/billing/checkout success and sentinel errors", func(t *testing.T) {
		rec := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/checkout", `{"plan":"pro","interval":"month"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var okBody map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &okBody); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if okBody["url"] != "https://checkout.example.com/session_123" {
			t.Fatalf("url = %q, want checkout URL", okBody["url"])
		}

		internalSecret := "internal-provider-detail-xyz"
		mgr.checkoutErr = fmt.Errorf("%s: %w", internalSecret, billing.ErrAlreadySubscribed)
		rec409 := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/checkout", `{"plan":"pro","interval":"month"}`)
		if rec409.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (body=%s)", rec409.Code, rec409.Body.String())
		}
		if strings.Contains(rec409.Body.String(), internalSecret) {
			t.Fatalf("response leaked internal provider detail: %s", rec409.Body.String())
		}

		mgr.checkoutErr = fmt.Errorf("%s: %w", internalSecret, billing.ErrInvalidPlan)
		rec400 := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/checkout", `{"plan":"bogus","interval":"month"}`)
		if rec400.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body=%s)", rec400.Code, rec400.Body.String())
		}
		if strings.Contains(rec400.Body.String(), internalSecret) {
			t.Fatalf("response leaked internal provider detail: %s", rec400.Body.String())
		}
		mgr.checkoutErr = nil
	})

	t.Run("POST /api/billing/change/preview subtotal, tax, and error mapping", func(t *testing.T) {
		rec := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/change/preview", `{"plan":"premium","interval":"month"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var preview billing.ChangePreview
		if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if preview.Subtotal == nil || *preview.Subtotal != 500 || preview.Tax == nil || *preview.Tax != 50 {
			t.Fatalf("preview = %#v, want subtotal=500 tax=50", preview)
		}

		internalSecret := "raw-sdk-stack-trace"
		mgr.previewErr = fmt.Errorf("%s: %w", internalSecret, billing.ErrSamePlan)
		rec400 := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/change/preview", `{"plan":"pro","interval":"month"}`)
		if rec400.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec400.Code)
		}
		if strings.Contains(rec400.Body.String(), internalSecret) {
			t.Fatalf("leaked internal detail: %s", rec400.Body.String())
		}

		mgr.previewErr = fmt.Errorf("%s: %w", internalSecret, billing.ErrNoActiveSubscription)
		rec404 := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/change/preview", `{"plan":"pro","interval":"month"}`)
		if rec404.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec404.Code)
		}
		if strings.Contains(rec404.Body.String(), internalSecret) {
			t.Fatalf("leaked internal detail: %s", rec404.Body.String())
		}

		mgr.previewErr = errors.New(internalSecret)
		rec500 := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/change/preview", `{"plan":"pro","interval":"month"}`)
		if rec500.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec500.Code)
		}
		if strings.Contains(rec500.Body.String(), internalSecret) {
			t.Fatalf("500 response leaked internal detail: %s", rec500.Body.String())
		}
		mgr.previewErr = nil
	})

	t.Run("mutation endpoints invalidate limits cache on success", func(t *testing.T) {
		cacheKey := "tabslate:billing:limits:" + userID
		seedCache := func() {
			if err := cache.Set(t.Context(), cacheKey, []byte(`{"max_bookmarks":10}`), time.Minute); err != nil {
				t.Fatalf("seed cache: %v", err)
			}
		}
		assertCleared := func(name string) {
			t.Helper()
			if _, found, _ := cache.Get(t.Context(), cacheKey); found {
				t.Errorf("%s did not invalidate %s", name, cacheKey)
			}
		}

		seedCache()
		if rec := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/change", `{"plan":"premium","interval":"month"}`); rec.Code != http.StatusOK {
			t.Fatalf("POST /api/billing/change status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertCleared("POST /api/billing/change")

		seedCache()
		if rec := doBillingJSONRequest(t, r, http.MethodDelete, "/api/billing/change", ""); rec.Code != http.StatusOK {
			t.Fatalf("DELETE /api/billing/change status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertCleared("DELETE /api/billing/change")

		seedCache()
		if rec := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/cancel", ""); rec.Code != http.StatusOK {
			t.Fatalf("POST /api/billing/cancel status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertCleared("POST /api/billing/cancel")

		seedCache()
		if rec := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/resume", ""); rec.Code != http.StatusOK {
			t.Fatalf("POST /api/billing/resume status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertCleared("POST /api/billing/resume")

		seedCache()
		if rec := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/sync", ""); rec.Code != http.StatusOK {
			t.Fatalf("POST /api/billing/sync status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertCleared("POST /api/billing/sync")
	})

	t.Run("ErrNoPendingChange maps to 404 and payment-method returns url", func(t *testing.T) {
		mgr.cancelPendingErr = fmt.Errorf("internal: %w", billing.ErrNoPendingChange)
		rec := doBillingJSONRequest(t, r, http.MethodDelete, "/api/billing/change", "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("DELETE /api/billing/change status = %d, want 404", rec.Code)
		}
		mgr.cancelPendingErr = nil

		pmRec := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/payment-method", "")
		if pmRec.Code != http.StatusOK {
			t.Fatalf("POST /api/billing/payment-method status = %d, body = %s", pmRec.Code, pmRec.Body.String())
		}
		var pmBody map[string]string
		if err := json.Unmarshal(pmRec.Body.Bytes(), &pmBody); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if pmBody["url"] != "https://billing.example.com/portal/pm_1" {
			t.Fatalf("url = %q, want payment method URL", pmBody["url"])
		}
	})

	t.Run("rate limits enforced per user on checkout and sync", func(t *testing.T) {
		rlLimiter := ratelimit.NewInMemoryLimiter()
		defer rlLimiter.Close()
		rlRouter := setupBillingTestRouter(h, rlLimiter, "rl-user-1")

		for i := 0; i < 10; i++ {
			rec := doBillingJSONRequest(t, rlRouter, http.MethodPost, "/api/billing/checkout", `{"plan":"pro","interval":"month"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("checkout request %d status = %d, want 200", i+1, rec.Code)
			}
		}
		rec11 := doBillingJSONRequest(t, rlRouter, http.MethodPost, "/api/billing/checkout", `{"plan":"pro","interval":"month"}`)
		if rec11.Code != http.StatusTooManyRequests {
			t.Fatalf("checkout request 11 status = %d, want 429", rec11.Code)
		}

		for i := 0; i < 6; i++ {
			rec := doBillingJSONRequest(t, rlRouter, http.MethodPost, "/api/billing/sync", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("sync request %d status = %d, want 200", i+1, rec.Code)
			}
		}
		rec7 := doBillingJSONRequest(t, rlRouter, http.MethodPost, "/api/billing/sync", "")
		if rec7.Code != http.StatusTooManyRequests {
			t.Fatalf("sync request 7 status = %d, want 429", rec7.Code)
		}
	})
}

func TestBillingHandler_CreateCheckoutLoadsUserFromDB(t *testing.T) {
	testDB := openSyncTestDB(t)
	userID := insertAuthTestUser(t, testDB, authTestUserSeed{
		email:    "checkout-user@example.com",
		password: "Password123",
	})

	mgr := &mockBillingManager{
		checkoutURL: "https://checkout.example.com/db_user_session",
	}
	cache := store.NewInMemoryCache()
	defer cache.Close()
	limiter := ratelimit.NewInMemoryLimiter()
	defer limiter.Close()

	h := NewBillingHandler(mgr, cache, testDB)
	r := setupBillingTestRouter(h, limiter, userID)

	rec := doBillingJSONRequest(t, r, http.MethodPost, "/api/billing/checkout", `{"plan":"pro","interval":"year"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if mgr.lastCheckout.user.ID != userID {
		t.Errorf("user.ID = %q, want %q", mgr.lastCheckout.user.ID, userID)
	}
	if mgr.lastCheckout.user.Email != "checkout-user@example.com" {
		t.Errorf("user.Email = %q, want %q", mgr.lastCheckout.user.Email, "checkout-user@example.com")
	}
	if mgr.lastCheckout.user.Name == "" {
		t.Errorf("expected non-empty user.Name from DB")
	}
	if mgr.lastCheckout.plan != billing.PlanPro || mgr.lastCheckout.interval != billing.IntervalYear {
		t.Errorf("plan/interval = %q/%q, want pro/year", mgr.lastCheckout.plan, mgr.lastCheckout.interval)
	}
}
