-- Non-personal Team Executors: org-owned headless runners (`guild-runner`)
-- enrolled via admin-issued enrollment tokens and assigned to pools/teams
-- with shared or git-worktree root isolation.

ALTER TABLE machines ALTER COLUMN user_id DROP NOT NULL;

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS owner_kind TEXT NOT NULL DEFAULT 'member'
        CHECK (owner_kind IN ('member', 'org'));

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS pool TEXT NOT NULL DEFAULT '';

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS allowed_teams TEXT[] NOT NULL DEFAULT '{}';

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS allow_channels BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS max_concurrent_runs INT NOT NULL DEFAULT 4;

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS exec_policy_name TEXT NOT NULL DEFAULT 'default';

CREATE INDEX IF NOT EXISTS machines_org_executors_idx
    ON machines (org_id, last_connected_at DESC)
    WHERE owner_kind = 'org';

ALTER TABLE machine_roots ALTER COLUMN user_id DROP NOT NULL;

ALTER TABLE machine_roots
    ADD COLUMN IF NOT EXISTS isolation_mode TEXT NOT NULL DEFAULT 'shared'
        CHECK (isolation_mode IN ('shared', 'worktree'));

CREATE UNIQUE INDEX IF NOT EXISTS machine_roots_org_unique_path_idx
    ON machine_roots (org_id, machine_id, folder)
    WHERE user_id IS NULL;

ALTER TABLE pairing_tokens
    ADD COLUMN IF NOT EXISTS owner_kind TEXT NOT NULL DEFAULT 'member'
        CHECK (owner_kind IN ('member', 'org'));

ALTER TABLE pairing_tokens
    ADD COLUMN IF NOT EXISTS pool TEXT NOT NULL DEFAULT '';

ALTER TABLE pairing_tokens
    ADD COLUMN IF NOT EXISTS allowed_teams TEXT[] NOT NULL DEFAULT '{}';

ALTER TABLE pairing_tokens
    ADD COLUMN IF NOT EXISTS allow_channels BOOLEAN NOT NULL DEFAULT false;
