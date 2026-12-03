package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/tabslate-dev/tabslate-server/billing"
	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/middleware"
	"github.com/tabslate-dev/tabslate-server/internal/store"
)

const billingLimitsCachePrefix = "tabslate:billing:limits:"

// BillingHandler exposes plan, limits, and self-serve billing endpoints.
type BillingHandler struct {
	billing billing.Provider
	cache   store.Cache
	db      *db.DB
}

type billingMeta struct {
	Enabled bool `json:"enabled"`
}

type planResponse struct {
	Subscription *billing.Subscription `json:"subscription"`
	Limits       *billing.Limits       `json:"limits"`
	Usage        planUsage             `json:"usage"`
	TrashUsage   planUsage             `json:"trash_usage"`
	Billing      billingMeta           `json:"billing"`
}

type planUsage struct {
	Workspaces  int `json:"workspaces"`
	Collections int `json:"collections"`
	Bookmarks   int `json:"bookmarks"`
	Tags        int `json:"tags"`
	SavedGroups int `json:"saved_groups"`
}

type planSelectionRequest struct {
	Plan     billing.Plan `json:"plan" binding:"required"`
	Interval string       `json:"interval" binding:"required"`
}

func NewBillingHandler(bp billing.Provider, cache store.Cache, d *db.DB) *BillingHandler {
	return &BillingHandler{billing: bp, cache: cache, db: d}
}

func (h *BillingHandler) requireManager(c *gin.Context) (billing.Manager, bool) {
	mgr, ok := h.billing.(billing.Manager)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "billing_not_available"})
		return nil, false
	}
	return mgr, true
}

func (h *BillingHandler) invalidateLimitsCache(ctx context.Context, userID string) {
	if h.cache != nil {
		_ = h.cache.Del(ctx, billingLimitsCachePrefix+userID)
	}
}

func (h *BillingHandler) writeBillingError(c *gin.Context, op string, err error) {
	switch {
	case errors.Is(err, billing.ErrInvalidPlan):
		c.JSON(http.StatusBadRequest, gin.H{"error": billing.ErrInvalidPlan.Error()})
	case errors.Is(err, billing.ErrSamePlan):
		c.JSON(http.StatusBadRequest, gin.H{"error": billing.ErrSamePlan.Error()})
	case errors.Is(err, billing.ErrNoActiveSubscription):
		c.JSON(http.StatusNotFound, gin.H{"error": billing.ErrNoActiveSubscription.Error()})
	case errors.Is(err, billing.ErrNoPendingChange):
		c.JSON(http.StatusNotFound, gin.H{"error": billing.ErrNoPendingChange.Error()})
	case errors.Is(err, billing.ErrAlreadySubscribed):
		c.JSON(http.StatusConflict, gin.H{"error": billing.ErrAlreadySubscribed.Error()})
	default:
		log.Printf("billing %s: %v", op, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to " + op})
	}
}

// GET /api/subscription
func (h *BillingHandler) GetSubscription(c *gin.Context) {
	userID := middleware.UserID(c)
	sub, err := h.billing.GetSubscription(c.Request.Context(), userID)
	if err != nil {
		log.Printf("billing get subscription user %s: %v", userID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch subscription"})
		return
	}
	c.JSON(http.StatusOK, sub)
}

// GET /api/limits — result cached for 60s per user.
func (h *BillingHandler) GetLimits(c *gin.Context) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	cacheKey := billingLimitsCachePrefix + userID

	if h.cache != nil {
		if raw, found, _ := h.cache.Get(ctx, cacheKey); found {
			c.Data(http.StatusOK, "application/json", raw)
			return
		}
	}

	limits, err := h.billing.GetLimits(ctx, userID)
	if err != nil {
		log.Printf("billing get limits user %s: %v", userID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch limits"})
		return
	}

	if h.cache != nil {
		if raw, err := json.Marshal(limits); err == nil {
			_ = h.cache.Set(ctx, cacheKey, raw, 60*time.Second)
		}
	}
	c.JSON(http.StatusOK, limits)
}

// GET /api/plan
func (h *BillingHandler) GetPlan(c *gin.Context) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)

	subscription, err := h.billing.GetSubscription(ctx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch subscription"})
		return
	}

	limits, err := h.billing.GetLimits(ctx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch limits"})
		return
	}

	usage := planUsage{}
	trashUsage := planUsage{}
	if h.db != nil {
		if err := h.db.QueryRow(ctx, `
			WITH workspace_usage AS (
				SELECT
					COUNT(*) FILTER (WHERE is_deleted < 2) AS total,
					COUNT(*) FILTER (WHERE is_deleted = 1) AS trash
				FROM workspaces
				WHERE user_id = $1
			), collection_usage AS (
				SELECT
					COUNT(*) FILTER (WHERE c.is_deleted < 2) AS total,
					COUNT(*) FILTER (
						WHERE c.is_deleted < 2 AND (c.is_deleted = 1 OR w.is_deleted = 1)
					) AS trash
				FROM collections c
				LEFT JOIN workspaces w ON w.id = c.workspace_id AND w.user_id = c.user_id
				WHERE c.user_id = $1
			), bookmark_usage AS (
				SELECT
					COUNT(*) FILTER (WHERE b.is_trashed < 2) AS total,
					COUNT(*) FILTER (
						WHERE b.is_trashed < 2
						  AND (b.is_trashed = 1 OR c.is_deleted = 1 OR w.is_deleted = 1)
					) AS trash
				FROM bookmarks b
				LEFT JOIN collections c ON c.id = b.collection_id AND c.user_id = b.user_id
				LEFT JOIN workspaces w ON w.id = c.workspace_id AND w.user_id = c.user_id
				WHERE b.user_id = $1
			), tag_usage AS (
				SELECT COUNT(*) FILTER (WHERE deleted_at IS NULL) AS total
				FROM tags
				WHERE user_id = $1
			), group_usage AS (
				SELECT
					COUNT(*) FILTER (WHERE g.is_deleted < 2) AS total,
					COUNT(*) FILTER (
						WHERE g.is_deleted < 2 AND (g.is_deleted = 1 OR w.is_deleted = 1)
					) AS trash
				FROM groups g
				LEFT JOIN workspaces w ON w.id = g.workspace_id AND w.user_id = g.user_id
				WHERE g.user_id = $1
			)
			SELECT
				workspace_usage.total,
				collection_usage.total,
				bookmark_usage.total,
				tag_usage.total,
				group_usage.total,
				workspace_usage.trash,
				collection_usage.trash,
				bookmark_usage.trash,
				0,
				group_usage.trash
			FROM workspace_usage, collection_usage, bookmark_usage, tag_usage, group_usage`,
			userID,
		).Scan(
			&usage.Workspaces,
			&usage.Collections,
			&usage.Bookmarks,
			&usage.Tags,
			&usage.SavedGroups,
			&trashUsage.Workspaces,
			&trashUsage.Collections,
			&trashUsage.Bookmarks,
			&trashUsage.Tags,
			&trashUsage.SavedGroups,
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch usage"})
			return
		}
	}

	_, billingEnabled := h.billing.(billing.Manager)
	c.JSON(http.StatusOK, planResponse{
		Subscription: subscription,
		Limits:       limits,
		Usage:        usage,
		TrashUsage:   trashUsage,
		Billing:      billingMeta{Enabled: billingEnabled},
	})
}

// GET /api/billing/catalog
func (h *BillingHandler) Catalog(c *gin.Context) {
	mgr, ok := h.requireManager(c)
	if !ok {
		return
	}
	entries, err := mgr.Catalog(c.Request.Context())
	if err != nil {
		h.writeBillingError(c, "fetch catalog", err)
		return
	}
	if entries == nil {
		entries = []billing.CatalogEntry{}
	}
	c.JSON(http.StatusOK, entries)
}

// POST /api/billing/checkout  body: {"plan": "pro", "interval": "month"}
func (h *BillingHandler) CreateCheckout(c *gin.Context) {
	mgr, ok := h.requireManager(c)
	if !ok {
		return
	}

	var body planSelectionRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	userInfo := billing.UserInfo{ID: userID}
	if h.db != nil {
		if err := h.db.QueryRow(ctx, `SELECT name, email FROM users WHERE id = $1`, userID).Scan(&userInfo.Name, &userInfo.Email); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
				return
			}
			log.Printf("billing create checkout load user %s: %v", userID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load user"})
			return
		}
	}

	url, err := mgr.CreateCheckout(ctx, userInfo, body.Plan, body.Interval)
	if err != nil {
		h.writeBillingError(c, "create checkout", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"url": url})
}

// POST /api/billing/change/preview  body: {"plan": "premium", "interval": "month"}
func (h *BillingHandler) PreviewChange(c *gin.Context) {
	mgr, ok := h.requireManager(c)
	if !ok {
		return
	}

	var body planSelectionRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	preview, err := mgr.PreviewChange(c.Request.Context(), middleware.UserID(c), body.Plan, body.Interval)
	if err != nil {
		h.writeBillingError(c, "preview plan change", err)
		return
	}
	c.JSON(http.StatusOK, preview)
}

// POST /api/billing/change  body: {"plan": "premium", "interval": "month"}
func (h *BillingHandler) ChangePlan(c *gin.Context) {
	mgr, ok := h.requireManager(c)
	if !ok {
		return
	}

	var body planSelectionRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	result, err := mgr.ChangePlan(ctx, userID, body.Plan, body.Interval)
	if err != nil {
		h.writeBillingError(c, "change plan", err)
		return
	}
	h.invalidateLimitsCache(ctx, userID)
	c.JSON(http.StatusOK, result)
}

func (h *BillingHandler) handleManagerMutation(c *gin.Context, op string, fn func(context.Context, billing.Manager, string) error) {
	mgr, ok := h.requireManager(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	if err := fn(ctx, mgr, userID); err != nil {
		h.writeBillingError(c, op, err)
		return
	}
	h.invalidateLimitsCache(ctx, userID)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// DELETE /api/billing/change
func (h *BillingHandler) CancelPendingChange(c *gin.Context) {
	h.handleManagerMutation(c, "cancel pending change", func(ctx context.Context, mgr billing.Manager, userID string) error {
		return mgr.CancelPendingChange(ctx, userID)
	})
}

// POST /api/billing/cancel
func (h *BillingHandler) Cancel(c *gin.Context) {
	h.handleManagerMutation(c, "cancel subscription", func(ctx context.Context, mgr billing.Manager, userID string) error {
		return mgr.Cancel(ctx, userID)
	})
}

// POST /api/billing/resume
func (h *BillingHandler) Resume(c *gin.Context) {
	h.handleManagerMutation(c, "resume subscription", func(ctx context.Context, mgr billing.Manager, userID string) error {
		return mgr.Resume(ctx, userID)
	})
}

// POST /api/billing/payment-method
func (h *BillingHandler) CreatePaymentMethodSession(c *gin.Context) {
	mgr, ok := h.requireManager(c)
	if !ok {
		return
	}
	url, err := mgr.CreatePaymentMethodSession(c.Request.Context(), middleware.UserID(c))
	if err != nil {
		h.writeBillingError(c, "create payment method session", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"url": url})
}

// POST /api/billing/sync
func (h *BillingHandler) Sync(c *gin.Context) {
	h.handleManagerMutation(c, "sync subscription", func(ctx context.Context, mgr billing.Manager, userID string) error {
		return mgr.Sync(ctx, userID)
	})
}

// GET /api/invoices?page=1&per_page=20
func (h *BillingHandler) ListInvoices(c *gin.Context) {
	mgr, ok := h.requireManager(c)
	if !ok {
		return
	}
	userID := middleware.UserID(c)
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	perPage, _ := strconv.Atoi(c.DefaultQuery("per_page", "20"))
	if page < 1 {
		page = 1
	}
	if perPage < 1 || perPage > 100 {
		perPage = 20
	}

	invoices, err := mgr.ListInvoices(c.Request.Context(), userID, page, perPage)
	if err != nil {
		h.writeBillingError(c, "list invoices", err)
		return
	}
	if invoices == nil {
		invoices = []billing.Invoice{}
	}
	c.JSON(http.StatusOK, invoices)
}
