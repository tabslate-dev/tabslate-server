package model

import (
	"net/url"
	"unicode/utf8"
)

// Plan represents a user subscription tier.
type Plan string

const (
	PlanFree       Plan = "free"
	PlanPro        Plan = "pro"
	PlanPremium    Plan = "premium"
	PlanEnterprise Plan = "enterprise"
)

// User represents an authenticated user.
type User struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Email      string `json:"email"`
	IsVerified bool   `json:"is_verified"`

	PasswordHash        string `json:"-"`
	CreatedAt           int64  `json:"created_at"`
	UpdatedAt           int64  `json:"updated_at"`
	SuspendedAt         *int64 `json:"-"`
	DeletionScheduledAt *int64 `json:"deletion_scheduled_at"`
}

// Subscription holds a user's plan info.
type Subscription struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	Plan      Plan   `json:"plan"`
	Status    string `json:"status"`
	ExpiresAt *int64 `json:"expires_at"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// Workspace represents a logical workspace grouping collections.
type Workspace struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	Name      string `json:"name"`
	Icon      string `json:"icon,omitempty"`
	Color     string `json:"color,omitempty"`
	Position  int    `json:"position"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
	Seq       int64  `json:"seq"`
	DeletedAt *int64 `json:"deleted_at,omitempty"`
}

// Collection is a folder of bookmarks inside a workspace.
type Collection struct {
	ID          string  `json:"id"`
	UserID      string  `json:"user_id"`
	WorkspaceID *string `json:"workspace_id"`
	Name        string  `json:"name"`
	Icon        string  `json:"icon,omitempty"`
	Position    int     `json:"position"`
	CreatedAt   int64   `json:"created_at"`
	UpdatedAt   int64   `json:"updated_at"`
	Seq         int64   `json:"seq"`
	DeletedAt   *int64  `json:"deleted_at,omitempty"`
	ArchivedAt  *int64  `json:"archived_at,omitempty"`
	IsDeleted   int     `json:"is_deleted"` // 0=active 1=trashed 2=permanently deleted
	IsDefault   bool    `json:"is_default"`
}

// MaxBookmarkNotesLength is the longest note a bookmark may carry, in characters.
const MaxBookmarkNotesLength = 10000

// MaxBookmarkImageURLLength is the longest cover URL a bookmark may carry, in characters.
const MaxBookmarkImageURLLength = 2048

// ValidBookmarkImageURL reports whether a non-empty cover URL is an absolute
// http or https URL within MaxBookmarkImageURLLength.
func ValidBookmarkImageURL(raw string) bool {
	if utf8.RuneCountInString(raw) > MaxBookmarkImageURLLength {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

// Bookmark is a saved URL.
type Bookmark struct {
	ID           string   `json:"id"`
	UserID       string   `json:"user_id"`
	CollectionID *string  `json:"collection_id"`
	Title        string   `json:"title"`
	URL          string   `json:"url"`
	FaviconURL   string   `json:"favicon_url,omitempty"`
	Description  string   `json:"description,omitempty"`
	IsFavorite   bool     `json:"is_favorite"`
	IsArchived   bool     `json:"is_archived"`
	IsTrashed    int      `json:"is_trashed"` // 0=active 1=trashed 2=permanently deleted
	TagIDs       []string `json:"tag_ids"`
	Position     int      `json:"position"`
	CreatedAt    int64    `json:"created_at"`
	UpdatedAt    int64    `json:"updated_at"`
	Seq          int64    `json:"seq"`
	DeletedAt    *int64   `json:"deleted_at,omitempty"`
	// Notes is nil when a client did not send it; such writes keep the stored notes.
	Notes *string `json:"notes,omitempty"`
	// EditedAt is the client-reported Unix ms of the user's last edit; nil for rows that predate it.
	EditedAt *int64 `json:"edited_at,omitempty"`
	// ImageURL is the page's og:image URL; nil when a client did not send it,
	// and such writes keep the stored cover.
	ImageURL *string `json:"image_url,omitempty"`
}

// Tag is a label that can be applied to bookmarks.
type Tag struct {
	ParentID  *string `json:"parent_id,omitempty"`
	ID        string  `json:"id"`
	UserID    string  `json:"user_id"`
	Name      string  `json:"name"`
	Color     string  `json:"color,omitempty"`
	Seq       int64   `json:"seq"`
	DeletedAt *int64  `json:"deleted_at,omitempty"`
}

// Group is a saved tab group. Tabs sync as a snapshot — no individual tab seq.
type Group struct {
	ID          string     `json:"id"`
	UserID      string     `json:"user_id"`
	Name        string     `json:"name"`
	Color       string     `json:"color"`
	IsCompact   bool       `json:"is_compact"`
	Seq         int64      `json:"seq"`
	DeletedAt   *int64     `json:"deleted_at,omitempty"`
	IsDeleted   int        `json:"is_deleted"` // 0=active 1=trashed 2=permanently deleted
	CreatedAt   int64      `json:"created_at"`
	UpdatedAt   int64      `json:"updated_at"`
	WorkspaceID *string    `json:"workspace_id"`
	Tabs        []GroupTab `json:"tabs"`
}

// GroupTab is a tab inside a saved group.
type GroupTab struct {
	ID       string `json:"id"`
	GroupID  string `json:"group_id"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Favicon  string `json:"favicon"`
	Position int    `json:"position"`
}

// ─── Request / Response DTOs ──────────────────────────────────────────────────

type RegisterRequest struct {
	Name         string `json:"name"          binding:"required,min=1,max=100"`
	Email        string `json:"email"         binding:"required,email"`
	Password     string `json:"password"      binding:"required,min=10"`
	CaptchaToken string `json:"captcha_token"`
}

type LoginRequest struct {
	Email        string `json:"email"         binding:"required,email"`
	Password     string `json:"password"      binding:"required"`
	CaptchaToken string `json:"captcha_token"`
}

type ResendVerificationRequest struct {
	Email        string `json:"email"         binding:"required,email"`
	CaptchaToken string `json:"captcha_token"`
}

type VerifyEmailOTPRequest struct {
	Email string `json:"email" binding:"required,email"`
	Code  string `json:"code"  binding:"required,min=6,max=6"`
}

type ForgotPasswordRequest struct {
	Email        string `json:"email"         binding:"required,email"`
	CaptchaToken string `json:"captcha_token"`
}

type ResetPasswordRequest struct {
	Email       string `json:"email"        binding:"required,email"`
	Code        string `json:"code"         binding:"required,min=6,max=6"`
	NewPassword string `json:"new_password" binding:"required,min=10"`
}

type AuthResponse struct {
	User         *User  `json:"user"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

type RefreshRequest struct {
	RefreshToken string `json:"refresh_token" binding:"required"`
}

// DeleteAccountRequest is the body for POST /auth/delete-account.
type DeleteAccountRequest struct {
	Password string `json:"password" binding:"required"`
}

type WorkspaceRequest struct {
	Name     string `json:"name"     binding:"required,min=1,max=100"`
	Icon     string `json:"icon"`
	Color    string `json:"color"`
	Position int    `json:"position"`
}

type CollectionRequest struct {
	WorkspaceID *string `json:"workspace_id"`
	Name        string  `json:"name"     binding:"required,min=1,max=100"`
	Icon        string  `json:"icon"`
	Position    int     `json:"position"`
}

type BookmarkRequest struct {
	CollectionID *string `json:"collection_id"`
	Title        string  `json:"title"       binding:"required,min=1,max=500"`
	URL          string  `json:"url"         binding:"required,url"`
	FaviconURL   string  `json:"favicon_url"`
	Description  string  `json:"description"`
	Notes        *string `json:"notes"       binding:"omitempty,max=10000"`
	ImageURL     *string `json:"image_url"   binding:"omitempty,max=2048"`
	IsFavorite   bool    `json:"is_favorite"`
	IsArchived   bool    `json:"is_archived"`
	IsTrashed    bool    `json:"is_trashed"`
	Position     int     `json:"position"`
}

type TagRequest struct {
	Name     string  `json:"name"`
	ParentID *string `json:"parent_id,omitempty"`
	Color    string  `json:"color"`
}

// ─── Sync DTOs ────────────────────────────────────────────────────────────────

type WorkspaceLifecycleAction string

const (
	WorkspaceLifecycleDelete  WorkspaceLifecycleAction = "delete"
	WorkspaceLifecycleRestore WorkspaceLifecycleAction = "restore"
	WorkspaceLifecyclePurge   WorkspaceLifecycleAction = "purge"
)

const (
	RejectionReasonLastActiveWorkspace = "last_active_workspace"
	RejectionReasonWorkspaceDeleted    = "workspace_deleted"
	RejectionReasonParentDeleted       = "parent_deleted"
	RejectionReasonPermanentlyDeleted  = "permanently_deleted"
	RejectionReasonInvalidField        = "invalid_field"
)

// SyncWorkspace is the server-authoritative representation returned by pull.
type SyncWorkspace struct {
	ID            string  `json:"id"`
	UserID        string  `json:"user_id"`
	Name          string  `json:"name"`
	Icon          *string `json:"icon"`
	Color         *string `json:"color"`
	Position      int     `json:"position"`
	Seq           int64   `json:"seq"`
	DeletedAt     *int64  `json:"deleted_at"`
	IsDeleted     int     `json:"is_deleted"`
	DeletionModel int     `json:"deletion_model"`
	CreatedAt     int64   `json:"created_at"`
	UpdatedAt     int64   `json:"updated_at"`
}

// SyncWorkspaceMutation is the client representation accepted by push.
type SyncWorkspaceMutation struct {
	ID              string                   `json:"id"`
	Name            string                   `json:"name"`
	Icon            *string                  `json:"icon,omitempty"`
	Color           *string                  `json:"color,omitempty"`
	Position        int                      `json:"position"`
	Seq             int64                    `json:"seq"`
	DeletedAt       *int64                   `json:"deleted_at,omitempty"`
	CreatedAt       int64                    `json:"created_at"`
	UpdatedAt       int64                    `json:"updated_at"`
	LifecycleAction WorkspaceLifecycleAction `json:"lifecycle_action,omitempty"`
}

// SyncEntities is the response shape returned by pull.
type SyncEntities struct {
	Workspaces  []SyncWorkspace `json:"workspaces"`
	Collections []Collection    `json:"collections"`
	Bookmarks   []Bookmark      `json:"bookmarks"`
	Tags        []Tag           `json:"tags"`
	Groups      []Group         `json:"groups"`
}

// SyncPushEntities is the request shape accepted by push.
type SyncPushEntities struct {
	Workspaces  []SyncWorkspaceMutation `json:"workspaces"`
	Collections []Collection            `json:"collections"`
	Bookmarks   []Bookmark              `json:"bookmarks"`
	Tags        []Tag                   `json:"tags"`
	Groups      []Group                 `json:"groups"`
}

type SyncPushRequest struct {
	ProtocolVersion int              `json:"protocol_version,omitempty"`
	Entities        SyncPushEntities `json:"entities"`
}

type SyncPushResponse struct {
	ServerSeq int64      `json:"server_seq"`
	Rejected  []Rejected `json:"rejected"`
}

type Rejected struct {
	Field      string `json:"field,omitempty"`
	ID         string `json:"id"`
	Reason     string `json:"reason"`
	Type       string `json:"type"`
	ParentID   string `json:"parent_id,omitempty"`
	ParentType string `json:"parent_type,omitempty"`
}

type SyncPullResponse struct {
	Entities     SyncEntities     `json:"entities"`
	ServerSeq    int64            `json:"server_seq"`
	Capabilities SyncCapabilities `json:"capabilities"`
}

type SyncCapabilities struct {
	WorkspaceParentTombstone bool `json:"workspace_parent_tombstone"`
}

// SSEToken is a short-lived token for authenticating the SSE stream.
type SSEToken struct {
	Token     string `json:"token"`
	UserID    string `json:"-"`
	ExpiresAt int64  `json:"-"`
}
