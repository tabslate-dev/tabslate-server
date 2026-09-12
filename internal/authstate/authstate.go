// Package authstate answers "is this access token still allowed to act as
// this user right now" — a question a stateless JWT cannot answer on its
// own. It is consulted by middleware.Auth on every authenticated request.
package authstate

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/TabSlate-dev/TabSlate-server/db"
	"github.com/TabSlate-dev/TabSlate-server/internal/store"
)

// cacheTTL bounds how stale a cached decision may be after Revoke's cache
// invalidation is skipped due to a transient cache error.
const cacheTTL = 60 * time.Second

// State is the current authorization state of a user.
type State struct {
	IsVerified bool
	Suspended  bool
	// ValidAfter is the unix-second threshold below which an access token's
	// issued-at time makes it revoked, even if not yet expired.
	ValidAfter int64
}

// Store reads and invalidates per-user authorization state, backed by the
// database with a short-lived cache in front of it.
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

func encodeState(s State) []byte {
	return []byte(fmt.Sprintf("%s|%s|%d", flag(s.IsVerified), flag(s.Suspended), s.ValidAfter))
}

func flag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func decodeState(b []byte) (State, bool) {
	parts := strings.SplitN(string(b), "|", 3)
	if len(parts) != 3 {
		return State{}, false
	}
	validAfter, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return State{}, false
	}
	return State{
		IsVerified: parts[0] == "1",
		Suspended:  parts[1] == "1",
		ValidAfter: validAfter,
	}, true
}

// Get returns the current authorization state for userID, preferring a
// short-lived cache entry and falling back to the database on a miss.
func (s *Store) Get(ctx context.Context, userID string) (State, error) {
	if val, found, err := s.cache.Get(ctx, cacheKey(userID)); err == nil && found {
		if state, ok := decodeState(val); ok {
			return state, nil
		}
	}

	var state State
	var suspendedAt *int64
	if err := s.db.QueryRow(ctx,
		`SELECT is_verified, suspended_at, token_valid_after FROM users WHERE id = $1`, userID,
	).Scan(&state.IsVerified, &suspendedAt, &state.ValidAfter); err != nil {
		return State{}, fmt.Errorf("authstate: get: %w", err)
	}
	state.Suspended = suspendedAt != nil

	s.cache.Set(ctx, cacheKey(userID), encodeState(state), cacheTTL)
	return state, nil
}

// Revoke invalidates every access token issued before now for userID. Call
// this on logout, password reset, and account-deletion scheduling.
func (s *Store) Revoke(ctx context.Context, userID string) error {
	now := time.Now().Unix()
	if _, err := s.db.Exec(ctx,
		`UPDATE users SET token_valid_after = $1 WHERE id = $2`, now, userID,
	); err != nil {
		return fmt.Errorf("authstate: revoke: %w", err)
	}
	// Best-effort: a failed Del just means the next Get() sees the stale
	// cached state for up to cacheTTL before falling back to the database.
	s.cache.Del(ctx, cacheKey(userID))
	return nil
}
