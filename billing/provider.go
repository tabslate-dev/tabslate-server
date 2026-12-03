package billing

import (
	"context"
	"net/http"
)

// Provider is the billing abstraction shared by all server editions.
//
// OSS edition uses local.Provider (no external calls).
// Cloud edition implements both Provider and Manager.
type Provider interface {
	// OnUserCreated is called immediately after a new user account is persisted.
	// OSS: no-op.
	// Cloud: creates a billing customer if needed.
	OnUserCreated(ctx context.Context, user UserInfo) error

	// GetLimits returns the resource caps for the given user.
	// OSS: derived from subscription_capacity; falls back to unlimited defaults.
	// Cloud: resolved from the user's active subscription plan.
	GetLimits(ctx context.Context, userID string) (*Limits, error)

	// GetSubscription returns the user's current subscription.
	// OSS: always returns PlanPro.
	// Cloud: reads the user's subscription state.
	GetSubscription(ctx context.Context, userID string) (*Subscription, error)
}

// Manager is an optional interface implemented by billing providers that
// support self-serve subscription management (Cloud only).
// OSS local.Provider does not implement this interface.
type Manager interface {
	Catalog(ctx context.Context) ([]CatalogEntry, error)
	CreateCheckout(ctx context.Context, user UserInfo, plan Plan, interval string) (string, error)
	PreviewChange(ctx context.Context, userID string, plan Plan, interval string) (*ChangePreview, error)
	ChangePlan(ctx context.Context, userID string, plan Plan, interval string) (*ChangeResult, error)
	CancelPendingChange(ctx context.Context, userID string) error
	Cancel(ctx context.Context, userID string) error
	Resume(ctx context.Context, userID string) error
	CreatePaymentMethodSession(ctx context.Context, userID string) (string, error)
	ListInvoices(ctx context.Context, userID string, page, perPage int) ([]Invoice, error)
	Sync(ctx context.Context, userID string) error
}

// WebhookHandler is implemented by providers that process inbound webhook
// events from the billing platform (Cloud only).
type WebhookHandler interface {
	HandleWebhook(ctx context.Context, payload []byte, headers http.Header) error
}

// UserSyncer is an optional interface implemented by providers that support
// proactive reconciliation of user data with the billing platform.
//
// Cloud implements this so that /auth/me can silently re-sync users who
// slipped through during registration (e.g. all OnUserCreated retries failed).
// OSS does not implement this interface.
type UserSyncer interface {
	// EnsureUserSynced checks whether the user exists in the billing platform
	// and creates them if not. It is idempotent and safe to call on every
	// login/profile fetch.
	EnsureUserSynced(ctx context.Context, user UserInfo) error
}

// InstanceLimiter is implemented by providers that enforce instance-level user
// count limits. OSS local.Provider implements this; Cloud meteroid.Provider
// does not. auth.Register uses a type assertion — this is NOT part of
// billing.Provider.
type InstanceLimiter interface {
	// CheckRegistrationAllowed returns an error if registering a new user would
	// exceed the instance's user count limit.
	CheckRegistrationAllowed(ctx context.Context) error
}

// UserDeleter is an optional interface implemented by billing providers that
// need to clean up external records when an account is permanently deleted.
// OSS local.Provider does not implement this. Cloud flexprice.Provider may.
type UserDeleter interface {
	OnUserDeleted(ctx context.Context, userID string) error
}
