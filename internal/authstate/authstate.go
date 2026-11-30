// Package authstate answers "is this access token still allowed to act as
// this user right now" — a question a stateless JWT cannot answer on its
// own. It is consulted by middleware.Auth on every authenticated request.
package authstate

import (
	"context"
	"fmt"

	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/store"
	"github.com/jackc/pgx/v5"
)

// State is the current authorization state of a user.
type State struct {
	IsVerified bool
	Suspended  bool
	// ValidAfter is the Unix-nanosecond watermark at or before which an access
	// token's signed issue time is revoked, even if not yet expired.
	ValidAfter int64
}

// Store reads authoritative per-user authorization state from the database
// and invalidates the legacy cache after committed mutations.
type Store struct {
	db    *db.DB
	cache store.Cache
}

// New creates a Store. Both d and c are required.
func New(d *db.DB, c store.Cache) *Store {
	return &Store{db: d, cache: c}
}

func cacheKey(userID string) string {
	return "tabslate:authstate:" + userID
}

// Get returns the current authorization state for userID from the database.
// A stale cache cannot be authoritative here: it could accept a token that a
// completed revocation, suspension, or verification-state update has invalidated.
func (s *Store) Get(ctx context.Context, userID string) (State, error) {
	var state State
	var suspendedAt *int64
	if err := s.db.QueryRow(ctx,
		`SELECT is_verified, suspended_at, token_valid_after FROM users WHERE id = $1`, userID,
	).Scan(&state.IsVerified, &suspendedAt, &state.ValidAfter); err != nil {
		return State{}, fmt.Errorf("authstate: get: %w", err)
	}
	state.Suspended = suspendedAt != nil
	return state, nil
}

// RevokeInTx invalidates every access token issued at or before validAfter for
// userID. Call it in the same transaction as the credential mutation.
func (s *Store) RevokeInTx(ctx context.Context, tx pgx.Tx, userID string, validAfter int64) error {
	if _, err := tx.Exec(ctx,
		`UPDATE users SET token_valid_after = $1 WHERE id = $2`, validAfter, userID,
	); err != nil {
		return fmt.Errorf("authstate: revoke in transaction: %w", err)
	}
	return nil
}

// Invalidate removes a legacy cached state after a committed mutation. Get
// never trusts that cache for authorization, so cache failure cannot revive a
// revoked token.
func (s *Store) Invalidate(ctx context.Context, userID string) error {
	if err := s.cache.Del(ctx, cacheKey(userID)); err != nil {
		return fmt.Errorf("authstate: invalidate cache: %w", err)
	}
	return nil
}
