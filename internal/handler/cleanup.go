package handler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/tabslate-dev/tabslate-server/billing"
	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/mailer"
	"github.com/tabslate-dev/tabslate-server/internal/model"
	"github.com/tabslate-dev/tabslate-server/internal/search"
	"github.com/jackc/pgx/v5"
)

// tombstoneWindowDays is the maximum expected delta-sync lag across devices.
// It is intentionally fixed (not operator-configurable) — changing it is a protocol decision,
// not an operational one. Operators should adjust TRASH_GRACE_DAYS instead.
const tombstoneWindowDays = 7

const accountDeletionFinalizationLease = time.Hour

// CleanupBillingProvider is the billing capability cleanup needs to resolve
// per-user Workspace retention periods.
type CleanupBillingProvider interface {
	GetLimits(ctx context.Context, userID string) (*billing.Limits, error)
}

// CleanupHandler runs a background goroutine that:
//   - Phase 1: auto-expires state=1 items to state=2 after the grace period,
//     bumping seq so tombstones appear in delta pulls.
//   - Phase 2: hard-deletes state=2 items after the tombstone window.
type CleanupHandler struct {
	db             *db.DB
	trashGraceDays int
	mailer         *mailer.Mailer
	billing        CleanupBillingProvider
	search         *search.Client
	lifecycle      *WorkspaceLifecycleService
}

func NewCleanupHandler(
	d *db.DB,
	trashGraceDays int,
	m *mailer.Mailer,
	bp CleanupBillingProvider,
	sc *search.Client,
	lifecycle ...*WorkspaceLifecycleService,
) *CleanupHandler {
	return &CleanupHandler{
		db:             d,
		trashGraceDays: trashGraceDays,
		mailer:         m,
		billing:        bp,
		search:         sc,
		lifecycle:      firstWorkspaceLifecycleService(lifecycle),
	}
}

// Run starts the cleanup loop. Call as a goroutine; exits when ctx is cancelled.
func (h *CleanupHandler) Run(ctx context.Context) {
	h.runOnce(ctx) // run immediately on start
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.runOnce(ctx)
		}
	}
}

func (h *CleanupHandler) runOnce(ctx context.Context) {
	now := time.Now()
	nowMs := now.UnixMilli()
	graceMs := int64(h.trashGraceDays) * 24 * 60 * 60 * 1000
	tombstoneMs := int64(tombstoneWindowDays) * 24 * 60 * 60 * 1000

	h.phase1(ctx, nowMs)
	if err := h.expireWorkspaces(ctx, now); err != nil {
		log.Printf("cleanup workspace retention: %v", err)
	}
	h.phase2(ctx, nowMs, graceMs, tombstoneMs)
	h.phase3(ctx)
	h.phase4(ctx)
}

// expireWorkspaces purges state=1 Workspace roots after the user's plan
// retention period. The lifecycle service owns the atomic root scrubbing and
// descendant deletion, so a failed purge remains wholly retryable.
func (h *CleanupHandler) expireWorkspaces(ctx context.Context, now time.Time) error {
	type candidate struct {
		userID      string
		workspaceID string
		deletedAt   int64
	}

	rows, err := h.db.Query(ctx, `
		SELECT user_id, id, deleted_at
		FROM workspaces
		WHERE is_deleted = 1 AND deleted_at IS NOT NULL
		ORDER BY user_id, id`)
	if err != nil {
		return fmt.Errorf("query retained workspaces: %w", err)
	}
	defer rows.Close()

	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.userID, &c.workspaceID, &c.deletedAt); err != nil {
			return fmt.Errorf("scan retained workspace: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate retained workspaces: %w", err)
	}

	var failures []error
	for start := 0; start < len(candidates); {
		end := start + 1
		for end < len(candidates) && candidates[end].userID == candidates[start].userID {
			end++
		}

		userID := candidates[start].userID
		limits, err := h.billing.GetLimits(ctx, userID)
		if err != nil {
			failures = append(failures, fmt.Errorf("get cleanup limits for %s: %w", userID, err))
			start = end
			continue
		}
		if limits == nil {
			failures = append(failures, fmt.Errorf("get cleanup limits for %s: empty limits", userID))
			start = end
			continue
		}
		if limits.TrashGraceDays < 0 {
			start = end
			continue
		}

		graceMs := int64(limits.TrashGraceDays) * int64(24*time.Hour/time.Millisecond)
		for _, c := range candidates[start:end] {
			if c.deletedAt > now.UnixMilli()-graceMs {
				continue
			}
			if h.lifecycle == nil {
				failures = append(failures, fmt.Errorf("purge workspace %s: lifecycle service is unavailable", c.workspaceID))
				continue
			}
			_, rejection, err := h.lifecycle.Apply(
				ctx, userID, c.workspaceID, model.WorkspaceLifecyclePurge, 1,
			)
			if err != nil {
				failures = append(failures, fmt.Errorf("purge workspace %s: %w", c.workspaceID, err))
				continue
			}
			if rejection == nil || rejection.Reason == "stale" || rejection.Reason == model.RejectionReasonPermanentlyDeleted {
				continue
			}
			failures = append(failures, fmt.Errorf("purge workspace %s rejected: %s", c.workspaceID, rejection.Reason))
		}

		start = end
	}

	return errors.Join(failures...)
}

// phase1 promotes state=1 items past each user's plan grace period to state=2,
// stamping purged_at so phase2 retains the full tombstone window.
// Each affected user gets a seq bump so the tombstones appear in delta pulls.
func (h *CleanupHandler) phase1(ctx context.Context, nowMs int64) {
	if h.billing == nil {
		log.Printf("cleanup phase1: billing provider is unavailable")
		return
	}

	rows, err := h.db.Query(ctx,
		`SELECT DISTINCT b.user_id
		 FROM bookmarks b
		 LEFT JOIN collections c ON c.id = b.collection_id
		 LEFT JOIN workspaces w ON w.id = c.workspace_id
		 WHERE b.is_trashed = 1 AND (w.id IS NULL OR w.is_deleted = 0)
		 UNION
		 SELECT DISTINCT c.user_id
		 FROM collections c
		 LEFT JOIN workspaces w ON w.id = c.workspace_id
		 WHERE c.is_deleted = 1 AND (w.id IS NULL OR w.is_deleted = 0)
		 UNION
		 SELECT DISTINCT g.user_id
		 FROM groups g
		 LEFT JOIN workspaces w ON w.id = g.workspace_id
		 WHERE g.is_deleted = 1 AND (w.id IS NULL OR w.is_deleted = 0)`)
	if err != nil {
		log.Printf("cleanup phase1 users query: %v", err)
		return
	}
	defer rows.Close()

	var userIDs []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			log.Printf("cleanup phase1 users scan: %v", err)
			continue
		}
		userIDs = append(userIDs, uid)
	}
	if err := rows.Err(); err != nil {
		log.Printf("cleanup phase1 rows err: %v", err)
		return
	}

	const dayMs = int64(24 * time.Hour / time.Millisecond)
	for _, uid := range userIDs {
		limits, err := h.billing.GetLimits(ctx, uid)
		if err != nil {
			log.Printf("cleanup phase1 limits for %s: %v", uid, err)
			continue
		}
		if limits == nil {
			log.Printf("cleanup phase1 limits for %s: empty limits", uid)
			continue
		}
		if limits.TrashGraceDays < 0 {
			continue
		}
		threshold := nowMs - int64(limits.TrashGraceDays)*dayMs
		h.phase1ForUser(ctx, uid, threshold, nowMs)
	}
}

func (h *CleanupHandler) phase1ForUser(ctx context.Context, userID string, threshold, nowMs int64) {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		log.Printf("cleanup phase1 begin tx for %s: %v", userID, err)
		return
	}
	defer tx.Rollback(ctx)

	newSeq, err := incrementSeq(ctx, tx, userID)
	if err != nil {
		log.Printf("cleanup phase1 incrementSeq for %s: %v", userID, err)
		return
	}

	bmTag, err := tx.Exec(ctx,
		`UPDATE bookmarks b
		 SET is_trashed = 2, purged_at = COALESCE(b.purged_at, $4), seq = $1
		 WHERE b.user_id = $2
		   AND b.is_trashed = 1
		   AND b.deleted_at < $3
		   AND NOT EXISTS (
		       SELECT 1
		       FROM collections c
		       JOIN workspaces w ON w.id = c.workspace_id
		       WHERE c.id = b.collection_id AND w.is_deleted > 0
		   )`,
		newSeq, userID, threshold, nowMs)
	if err != nil {
		log.Printf("cleanup phase1 bookmarks for %s: %v", userID, err)
		return
	}
	colTag, err := tx.Exec(ctx,
		`UPDATE collections c
		 SET is_deleted = 2, purged_at = COALESCE(c.purged_at, $4), seq = $1
		 WHERE c.user_id = $2
		   AND c.is_deleted = 1
		   AND c.deleted_at < $3
		   AND NOT EXISTS (
		       SELECT 1
		       FROM workspaces w
		       WHERE w.id = c.workspace_id AND w.is_deleted > 0
		   )`,
		newSeq, userID, threshold, nowMs)
	if err != nil {
		log.Printf("cleanup phase1 collections for %s: %v", userID, err)
		return
	}
	grpTag, err := tx.Exec(ctx,
		`UPDATE groups g
		 SET is_deleted = 2, purged_at = COALESCE(g.purged_at, $4), seq = $1
		 WHERE g.user_id = $2
		   AND g.is_deleted = 1
		   AND g.deleted_at < $3
		   AND NOT EXISTS (
		       SELECT 1
		       FROM workspaces w
		       WHERE w.id = g.workspace_id AND w.is_deleted > 0
		   )`,
		newSeq, userID, threshold, nowMs)
	if err != nil {
		log.Printf("cleanup phase1 groups for %s: %v", userID, err)
		return
	}
	if bmTag.RowsAffected()+colTag.RowsAffected()+grpTag.RowsAffected() == 0 {
		return
	}

	if err := tx.Commit(ctx); err != nil {
		log.Printf("cleanup phase1 commit for %s: %v", userID, err)
	}
}

// phase2 hard-deletes state=2 items past the tombstone window.
// Deletion order: bookmarks first (FK collection_id ON DELETE SET NULL),
// then collections, then groups (group_tabs cascade automatically via FK).
// Workspaces are deliberately excluded: state=2 roots are permanent,
// scrubbed tombstones whose descendants were removed by the lifecycle service.
func (h *CleanupHandler) phase2(ctx context.Context, nowMs, graceMs, tombstoneMs int64) {
	cutoff := nowMs - tombstoneMs

	if _, err := h.db.Exec(ctx,
		`DELETE FROM bookmarks WHERE is_trashed = 2 AND COALESCE(purged_at, deleted_at + $2) < $1`,
		cutoff, graceMs); err != nil {
		log.Printf("cleanup phase2 bookmarks: %v", err)
		return
	}
	if _, err := h.db.Exec(ctx,
		`DELETE FROM collections WHERE is_deleted = 2 AND COALESCE(purged_at, deleted_at + $2) < $1`,
		cutoff, graceMs); err != nil {
		log.Printf("cleanup phase2 collections: %v", err)
		return
	}
	if _, err := h.db.Exec(ctx,
		`DELETE FROM groups WHERE is_deleted = 2 AND COALESCE(purged_at, deleted_at + $2) < $1`,
		cutoff, graceMs); err != nil {
		log.Printf("cleanup phase2 groups: %v", err)
	}
	if _, err := h.db.Exec(ctx,
		`DELETE FROM tags WHERE deleted_at IS NOT NULL AND deleted_at < $1`, cutoff); err != nil {
		log.Printf("cleanup phase2 tags: %v", err)
	}
}

// phase3 sends the 3-day reminder email to users whose deletion is due within
// 3 days and who haven't yet received the reminder.
func (h *CleanupHandler) phase3(ctx context.Context) {
	now := time.Now().Unix()
	threeDays := int64(3 * 24 * 60 * 60)
	thirtyDays := int64(30 * 24 * 60 * 60)

	rows, err := h.db.Query(ctx,
		`SELECT id, name, email, deletion_requested_at
		 FROM users
		 WHERE deletion_requested_at IS NOT NULL
		   AND deletion_requested_at + $1 > $2
		   AND deletion_requested_at + $1 <= $2 + $3
		   AND deletion_reminder_sent_at IS NULL`,
		thirtyDays, now, threeDays,
	)
	if err != nil {
		log.Printf("cleanup phase3 query: %v", err)
		return
	}
	defer rows.Close()

	type candidate struct {
		id                  string
		name                string
		email               string
		deletionRequestedAt int64
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.name, &c.email, &c.deletionRequestedAt); err != nil {
			log.Printf("cleanup phase3 scan: %v", err)
			continue
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		log.Printf("cleanup phase3 rows err: %v", err)
		return
	}

	for _, c := range candidates {
		executesAt := time.Unix(c.deletionRequestedAt+thirtyDays, 0)
		go func(email, name string, execAt time.Time) {
			if err := h.mailer.SendAccountDeletion(context.Background(), email, name,
				"deletion_reminder", "en",
				mailer.AccountDeletionEmailData{ExecutesAt: execAt},
			); err != nil {
				log.Printf("cleanup phase3 send reminder to %s: %v", email, err)
			}
		}(c.email, c.name, executesAt)

		if _, err := h.db.Exec(ctx,
			`UPDATE users SET deletion_reminder_sent_at = $1 WHERE id = $2`,
			now, c.id,
		); err != nil {
			log.Printf("cleanup phase3 mark reminder sent for %s: %v", c.id, err)
		}
	}
}

// phase4 hard-deletes accounts whose 30-day grace period has elapsed.
func (h *CleanupHandler) phase4(ctx context.Context) {
	now := time.Now().Unix()
	thirtyDays := int64(30 * 24 * 60 * 60)

	rows, err := h.db.Query(ctx,
		`SELECT id
		 FROM users
		 WHERE deletion_requested_at IS NOT NULL
		   AND deletion_requested_at + $1 <= $2
		   AND (deletion_finalizing_at IS NULL OR deletion_finalizing_at < $3)`,
		thirtyDays, now, now-int64(accountDeletionFinalizationLease.Seconds()),
	)
	if err != nil {
		log.Printf("cleanup phase4 query: %v", err)
		return
	}
	defer rows.Close()

	type account struct {
		id    string
		name  string
		email string
	}
	var accounts []account
	for rows.Next() {
		var a account
		if err := rows.Scan(&a.id); err != nil {
			log.Printf("cleanup phase4 scan: %v", err)
			continue
		}
		accounts = append(accounts, a)
	}
	if err := rows.Err(); err != nil {
		log.Printf("cleanup phase4 rows err: %v", err)
		return
	}

	for _, a := range accounts {
		var claimed account
		err := h.db.QueryRow(ctx, `
			UPDATE users
			SET deletion_finalizing_at = $1
			WHERE id = $2
			  AND deletion_requested_at IS NOT NULL
			  AND deletion_requested_at + $3 <= $1
			  AND (deletion_finalizing_at IS NULL OR deletion_finalizing_at < $4)
			RETURNING id, name, email`,
			now, a.id, thirtyDays, now-int64(accountDeletionFinalizationLease.Seconds()),
		).Scan(&claimed.id, &claimed.name, &claimed.email)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			log.Printf("cleanup phase4 claim user %s: %v", a.id, err)
			continue
		}

		if ud, ok := h.billing.(billing.UserDeleter); ok {
			if err := ud.OnUserDeleted(context.Background(), claimed.id); err != nil {
				log.Printf("cleanup phase4 billing OnUserDeleted %s: %v", claimed.id, err)
				if _, clearErr := h.db.Exec(ctx,
					`UPDATE users SET deletion_finalizing_at = NULL WHERE id = $1 AND deletion_finalizing_at = $2`,
					claimed.id, now,
				); clearErr != nil {
					log.Printf("cleanup phase4 release user %s: %v", claimed.id, clearErr)
				}
				continue
			}
		}

		tag, err := h.db.Exec(ctx,
			`DELETE FROM users WHERE id = $1 AND deletion_finalizing_at = $2`, claimed.id, now)
		if err != nil {
			log.Printf("cleanup phase4 delete user %s: %v", claimed.id, err)
			continue
		}
		if tag.RowsAffected() == 0 {
			continue
		}

		if err := h.mailer.SendAccountDeletion(context.Background(), claimed.email, claimed.name,
			"deletion_executed", "en",
			mailer.AccountDeletionEmailData{},
		); err != nil {
			log.Printf("cleanup phase4 send confirmation to %s: %v", claimed.email, err)
		}

		h.search.DeleteUserDocumentsAsync(claimed.id)

		log.Printf("cleanup phase4: deleted account %s (%s)", claimed.id, claimed.email)
	}
}
