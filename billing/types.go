package billing

// UserInfo carries the minimal user data needed by the billing provider
// when a new account is created.
type UserInfo struct {
	ID    string
	Name  string
	Email string
}

// Plan represents a subscription tier.
type Plan string

const (
	PlanFree       Plan = "free"
	PlanPro        Plan = "pro"
	PlanPremium    Plan = "premium"
	PlanEnterprise Plan = "enterprise" // OSS self-hosted enterprise license
)

const (
	IntervalMonth = "month"
	IntervalYear  = "year"
)

const (
	EffectiveNow       = "now"
	EffectivePeriodEnd = "period_end"
)

// Limits defines the resource caps for a plan. -1 means unlimited.
type Limits struct {
	MaxWorkspaces  int `json:"max_workspaces"`
	MaxBookmarks   int `json:"max_bookmarks"`
	MaxCollections int `json:"max_collections"`
	MaxTags        int `json:"max_tags"`
	MaxSavedGroups int `json:"max_saved_groups"`
	TrashGraceDays int `json:"trash_grace_days"`
}

// PendingChange describes a scheduled plan/interval change at period end.
type PendingChange struct {
	Plan        Plan   `json:"plan"`
	Interval    string `json:"interval"`
	EffectiveAt int64  `json:"effective_at"`
}

// Subscription holds the user's current subscription state.
type Subscription struct {
	Plan              Plan           `json:"plan"`
	Status            string         `json:"status"`               // active | canceled | past_due
	ExpiresAt         *int64         `json:"expires_at"`           // unix timestamp; nil = never
	Interval          string         `json:"interval,omitempty"`
	CurrentPeriodEnd  *int64         `json:"current_period_end,omitempty"`
	CancelAtPeriodEnd bool           `json:"cancel_at_period_end"`
	PendingChange     *PendingChange `json:"pending_change,omitempty"`
}

// Invoice represents a billing invoice.
type Invoice struct {
	ID        string `json:"id"`
	Amount    int    `json:"amount_cents"`
	Currency  string `json:"currency"`
	Status    string `json:"status"`
	IssuedAt  int64  `json:"issued_at"`
	PdfURL    string `json:"pdf_url,omitempty"`
	HostedURL string `json:"hosted_url,omitempty"`
}

// PriceOption describes a purchasable billing interval and unit amount.
type PriceOption struct {
	Interval   string `json:"interval"`
	UnitAmount int64  `json:"unit_amount"`
	Currency   string `json:"currency"`
}

// CatalogEntry describes a plan available for purchase along with its limits and prices.
type CatalogEntry struct {
	Plan   Plan          `json:"plan"`
	Limits Limits        `json:"limits"`
	Prices []PriceOption `json:"prices"`
}

// ChangePreview describes the estimated cost and timing of a plan change.
type ChangePreview struct {
	Effective   string `json:"effective"`
	AmountDue   int64  `json:"amount_due"`
	Currency    string `json:"currency"`
	EffectiveAt *int64 `json:"effective_at,omitempty"`
	Subtotal    *int64 `json:"subtotal,omitempty"`
	Tax         *int64 `json:"tax,omitempty"`
}

// ChangeResult describes the outcome of applying a plan change.
type ChangeResult struct {
	Effective string `json:"effective"`
	ActionURL string `json:"action_url,omitempty"`
}
