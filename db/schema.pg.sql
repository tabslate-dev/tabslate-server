-- TabSlate Server Schema — PostgreSQL 17+

CREATE TABLE IF NOT EXISTS users (
    id                      TEXT PRIMARY KEY,
    name                    TEXT NOT NULL,
    email                   TEXT NOT NULL UNIQUE,
    password_hash           TEXT NOT NULL,
    is_verified             BOOLEAN NOT NULL DEFAULT FALSE,
    verification_token      TEXT,
    verification_expires_at BIGINT,
    verification_attempts   INT NOT NULL DEFAULT 0,
    reset_otp_hash          TEXT,
    reset_otp_expires_at    BIGINT,
    reset_attempts          INT NOT NULL DEFAULT 0,
    otp_last_sent_at        BIGINT,
    preferences             JSONB NOT NULL DEFAULT '{}',
    billing_synced_at       BIGINT,
    created_at              BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT,
    updated_at              BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT
);

-- Backfill: existing rows keep billing_synced_at = NULL (re-sync will be attempted on next
-- GET /auth/me call, which is correct — the sync may genuinely be incomplete for old rows).
ALTER TABLE users ADD COLUMN IF NOT EXISTS billing_synced_at BIGINT;

CREATE TABLE IF NOT EXISTS refresh_tokens (
    id         TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    expires_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT
);

CREATE TABLE IF NOT EXISTS subscriptions (
    id                       TEXT PRIMARY KEY,
    user_id                  TEXT NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
    plan                     TEXT NOT NULL DEFAULT 'free',
    status                   TEXT NOT NULL DEFAULT 'active',
    expires_at               BIGINT,
    billing_interval         TEXT,
    current_period_end       BIGINT,
    cancel_at_period_end     BOOLEAN NOT NULL DEFAULT false,
    pending_plan             TEXT,
    pending_interval         TEXT,
    pending_effective_at     BIGINT,
    provider_customer_id     TEXT,
    provider_subscription_id TEXT,
    provider_synced_at       BIGINT,
    created_at               BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT,
    updated_at               BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT
);

ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS billing_interval         TEXT;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS current_period_end       BIGINT;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS cancel_at_period_end     BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS pending_plan             TEXT;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS pending_interval         TEXT;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS pending_effective_at     BIGINT;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS provider_customer_id     TEXT;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS provider_subscription_id TEXT;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS provider_synced_at       BIGINT;
CREATE INDEX IF NOT EXISTS idx_subscriptions_provider_customer_id ON subscriptions(provider_customer_id) WHERE provider_customer_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS user_sync_seq (
    user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    seq     BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS workspaces (
    id         TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    icon       TEXT,
    color      TEXT,
    position   INTEGER NOT NULL DEFAULT 0,
    seq        BIGINT NOT NULL DEFAULT 0,
    deleted_at BIGINT,
    created_at BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT,
    updated_at BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT
);

CREATE TABLE IF NOT EXISTS collections (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    workspace_id TEXT REFERENCES workspaces(id) ON DELETE SET NULL,
    name         TEXT NOT NULL,
    icon         TEXT,
    position     INTEGER NOT NULL DEFAULT 0,
    seq          BIGINT NOT NULL DEFAULT 0,
    deleted_at   BIGINT,
    purged_at    BIGINT,
    archived_at  BIGINT,
    is_deleted   INT NOT NULL DEFAULT 0,
    created_at   BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT,
    updated_at   BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT
);

CREATE TABLE IF NOT EXISTS bookmarks (
    id            TEXT PRIMARY KEY,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    collection_id TEXT REFERENCES collections(id) ON DELETE SET NULL,
    title         TEXT NOT NULL,
    url           TEXT NOT NULL,
    favicon_url   TEXT,
    description   TEXT,
    is_favorite   BOOLEAN NOT NULL DEFAULT FALSE,
    is_archived   BOOLEAN NOT NULL DEFAULT FALSE,
    is_trashed    INT NOT NULL DEFAULT 0,
    tag_ids       TEXT[] NOT NULL DEFAULT '{}',
    position      INTEGER NOT NULL DEFAULT 0,
    seq           BIGINT NOT NULL DEFAULT 0,
    deleted_at    BIGINT,
    purged_at     BIGINT,
    created_at    BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT,
    updated_at    BIGINT NOT NULL DEFAULT EXTRACT(EPOCH FROM NOW())::BIGINT
);

CREATE TABLE IF NOT EXISTS tags (
    parent_id  TEXT,
    id         TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    color      TEXT,
    seq        BIGINT NOT NULL DEFAULT 0,
    deleted_at BIGINT,
    updated_at BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS bookmark_tags (
    bookmark_id TEXT NOT NULL REFERENCES bookmarks(id) ON DELETE CASCADE,
    tag_id      TEXT NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    PRIMARY KEY (bookmark_id, tag_id)
);

CREATE TABLE IF NOT EXISTS groups (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    workspace_id TEXT REFERENCES workspaces(id) ON DELETE CASCADE,
    name         TEXT NOT NULL,
    color        TEXT NOT NULL,
    is_compact   BOOLEAN NOT NULL DEFAULT FALSE,
    seq          BIGINT NOT NULL DEFAULT 0,
    deleted_at   BIGINT,
    purged_at    BIGINT,
    is_deleted   INT NOT NULL DEFAULT 0,
    created_at   BIGINT NOT NULL,
    updated_at   BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS group_tabs (
    id       TEXT PRIMARY KEY,
    group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    title    TEXT NOT NULL,
    url      TEXT NOT NULL,
    favicon  TEXT NOT NULL,
    position INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS subscription_capacity (
    plan_code        TEXT         PRIMARY KEY,
    plan_id          TEXT         NOT NULL DEFAULT '',
    max_workspaces   INTEGER      NOT NULL DEFAULT -1,
    max_bookmarks    INTEGER      NOT NULL DEFAULT -1,
    max_collections  INTEGER      NOT NULL DEFAULT -1,
    max_tags         INTEGER      NOT NULL DEFAULT -1,
    max_saved_groups INTEGER      NOT NULL DEFAULT -1,
    trash_grace_days INTEGER      NOT NULL DEFAULT 7,
    updated_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);
ALTER TABLE subscription_capacity ADD COLUMN IF NOT EXISTS max_saved_groups INTEGER NOT NULL DEFAULT -1;
ALTER TABLE subscription_capacity ADD COLUMN IF NOT EXISTS trash_grace_days INTEGER NOT NULL DEFAULT 7;

CREATE TABLE IF NOT EXISTS schema_migrations (
    name TEXT PRIMARY KEY,
    applied_at BIGINT NOT NULL
);

ALTER TABLE workspaces ADD COLUMN IF NOT EXISTS is_deleted INT NOT NULL DEFAULT 0;
ALTER TABLE workspaces ADD COLUMN IF NOT EXISTS deletion_model SMALLINT NOT NULL DEFAULT 1;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'workspaces_is_deleted_check'
          AND conrelid = 'workspaces'::regclass
    ) THEN
        ALTER TABLE workspaces ADD CONSTRAINT workspaces_is_deleted_check
        CHECK (is_deleted IN (0, 1, 2));
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'workspaces_deletion_model_check'
          AND conrelid = 'workspaces'::regclass
    ) THEN
        ALTER TABLE workspaces ADD CONSTRAINT workspaces_deletion_model_check
        CHECK (deletion_model IN (0, 1));
    END IF;
END $$;

WITH first_run AS (
    INSERT INTO schema_migrations (name, applied_at)
    VALUES ('workspace_parent_tombstone_v1', EXTRACT(EPOCH FROM NOW())::BIGINT)
    ON CONFLICT DO NOTHING
    RETURNING name
)
UPDATE workspaces
SET is_deleted = 1,
    deletion_model = 0
WHERE deleted_at IS NOT NULL
  AND EXISTS (SELECT 1 FROM first_run);

CREATE INDEX IF NOT EXISTS idx_workspaces_user_deleted
ON workspaces (user_id, is_deleted);

CREATE INDEX IF NOT EXISTS idx_workspaces_retention
ON workspaces (user_id, is_deleted, deleted_at);

-- Historical trashed collections with deleted_at set and archived_at NULL were
-- stored as is_deleted = 0 due to a frontend bug. Promote them to trashed so
-- the cleanup goroutine can auto-expire them. This backfill is idempotent.
UPDATE collections
SET is_deleted = 1
WHERE is_deleted = 0 AND deleted_at IS NOT NULL AND archived_at IS NULL;

-- Indexes
CREATE INDEX IF NOT EXISTS idx_workspaces_user       ON workspaces  (user_id);
CREATE INDEX IF NOT EXISTS idx_workspaces_updated    ON workspaces  (user_id, updated_at);
CREATE INDEX IF NOT EXISTS idx_workspaces_user_seq   ON workspaces  (user_id, seq);
CREATE INDEX IF NOT EXISTS idx_collections_user      ON collections (user_id);
CREATE INDEX IF NOT EXISTS idx_collections_ws        ON collections (workspace_id);
CREATE INDEX IF NOT EXISTS idx_collections_updated   ON collections (user_id, updated_at);
CREATE INDEX IF NOT EXISTS idx_collections_user_seq  ON collections (user_id, seq);
CREATE INDEX IF NOT EXISTS idx_bookmarks_user        ON bookmarks   (user_id);
CREATE INDEX IF NOT EXISTS idx_bookmarks_coll        ON bookmarks   (collection_id);
CREATE INDEX IF NOT EXISTS idx_bookmarks_updated     ON bookmarks   (user_id, updated_at);
CREATE INDEX IF NOT EXISTS idx_bookmarks_user_seq    ON bookmarks   (user_id, seq);
CREATE INDEX IF NOT EXISTS idx_tags_user             ON tags        (user_id);
CREATE INDEX IF NOT EXISTS idx_tags_user_seq         ON tags        (user_id, seq);
CREATE INDEX IF NOT EXISTS idx_groups_user_seq       ON groups      (user_id, seq);
CREATE INDEX IF NOT EXISTS idx_group_tabs_group      ON group_tabs  (group_id);

-- keygen.sh license: user suspension for limit enforcement
ALTER TABLE users ADD COLUMN IF NOT EXISTS suspended_at BIGINT;

-- keygen.sh license: machine fingerprint persistence
CREATE TABLE IF NOT EXISTS server_config (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- OSS billing: seed unlimited plan so local.GetLimits always finds a row
INSERT INTO subscription_capacity
    (plan_code, plan_id, max_workspaces, max_bookmarks, max_collections, max_tags, max_saved_groups, trash_grace_days)
VALUES ('unlimited', '', -1, -1, -1, -1, -1, -1)
ON CONFLICT (plan_code) DO NOTHING;

-- Account deletion grace period
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_login_at             BIGINT;
ALTER TABLE users ADD COLUMN IF NOT EXISTS deletion_requested_at     BIGINT;
ALTER TABLE users ADD COLUMN IF NOT EXISTS deletion_reminder_sent_at BIGINT;
ALTER TABLE users ADD COLUMN IF NOT EXISTS deletion_finalizing_at    BIGINT;

-- Access-token revocation: tokens issued at or before this Unix-nanosecond
-- watermark are rejected by middleware.Auth even if still cryptographically
-- valid. Bumped on logout, password reset, and account-deletion scheduling.
ALTER TABLE users ADD COLUMN IF NOT EXISTS token_valid_after BIGINT NOT NULL DEFAULT 0;
UPDATE users
SET token_valid_after = token_valid_after * 1000000000
WHERE token_valid_after > 0 AND token_valid_after < 1000000000000;

-- Before tag tombstones were validated, clients could persist a far-future
-- deleted_at value and prevent retention cleanup from reclaiming the row.
-- Normalize those historical values to the migration time; future pushes are
-- stamped by the server in SyncHandler.Push.
UPDATE tags
SET deleted_at = FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT
WHERE deleted_at > FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT;

-- Sync lifecycle integrity: a crafted push could previously write tri-state
-- lifecycle columns outside {0,1,2}, producing rows that neither counted
-- against quota baselines (which filter state < 2) nor were ever cleaned up
-- (which only matches state = 1 or = 2). Conservatively promote any such
-- rows to the terminal state so they are captured by existing cleanup, then
-- enforce the invariant going forward.
UPDATE collections SET is_deleted = 2 WHERE is_deleted NOT IN (0, 1, 2);
UPDATE bookmarks   SET is_trashed = 2 WHERE is_trashed NOT IN (0, 1, 2);
UPDATE groups      SET is_deleted = 2 WHERE is_deleted NOT IN (0, 1, 2);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'collections_is_deleted_check'
          AND conrelid = 'collections'::regclass
    ) THEN
        ALTER TABLE collections ADD CONSTRAINT collections_is_deleted_check
        CHECK (is_deleted IN (0, 1, 2));
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'bookmarks_is_trashed_check'
          AND conrelid = 'bookmarks'::regclass
    ) THEN
        ALTER TABLE bookmarks ADD CONSTRAINT bookmarks_is_trashed_check
        CHECK (is_trashed IN (0, 1, 2));
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'groups_is_deleted_check'
          AND conrelid = 'groups'::regclass
    ) THEN
        ALTER TABLE groups ADD CONSTRAINT groups_is_deleted_check
        CHECK (is_deleted IN (0, 1, 2));
    END IF;
END $$;

-- Bookmark notes and the client-reported time of the user's last edit.
-- edited_at stays NULL for rows written before it existed; clients fall back
-- to updated_at for those.
ALTER TABLE bookmarks ADD COLUMN IF NOT EXISTS notes TEXT NOT NULL DEFAULT '';
ALTER TABLE bookmarks ADD COLUMN IF NOT EXISTS edited_at BIGINT;

-- Bookmark cover: the page's og:image URL, which the extension reads when it
-- saves the page. '' means no cover.
ALTER TABLE bookmarks ADD COLUMN IF NOT EXISTS image_url TEXT NOT NULL DEFAULT '';

-- Nullable for old records; no FK so sync tombstones can retain historical edges.
ALTER TABLE tags ADD COLUMN IF NOT EXISTS parent_id TEXT;

-- Server-stamped tombstone purge time so phase2 preserves the 7-day delta-sync
-- window regardless of per-plan trash_grace_days.
ALTER TABLE collections ADD COLUMN IF NOT EXISTS purged_at BIGINT;
ALTER TABLE bookmarks   ADD COLUMN IF NOT EXISTS purged_at BIGINT;
ALTER TABLE groups      ADD COLUMN IF NOT EXISTS purged_at BIGINT;
