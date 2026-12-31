-- First-class Boards entity decoupled from Channels.
-- Boards own board_key, serial task numbering (next_task_number), collective
-- membership (member_profile_ids / member_swarm_ids), tasks, and workflow statuses.

CREATE TABLE IF NOT EXISTS boards (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    board_key text NOT NULL,
    name text NOT NULL,
    description text NOT NULL DEFAULT '',
    next_task_number integer NOT NULL DEFAULT 0,
    member_profile_ids uuid[] NOT NULL DEFAULT '{}'::uuid[],
    member_swarm_ids uuid[] NOT NULL DEFAULT '{}'::uuid[],
    created_by_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, board_key)
);

CREATE INDEX IF NOT EXISTS idx_boards_org
    ON boards (org_id, created_at ASC);

ALTER TABLE channel_tasks
    ADD COLUMN IF NOT EXISTS board_id uuid REFERENCES boards(id) ON DELETE CASCADE,
    ADD COLUMN IF NOT EXISTS coordinator_profile_id uuid REFERENCES profiles(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS source_channel_id uuid REFERENCES channels(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_channel_tasks_org_board
    ON channel_tasks (org_id, board_id)
    WHERE board_id IS NOT NULL AND deleted_at IS NULL;

ALTER TABLE board_statuses
    ADD COLUMN IF NOT EXISTS board_id uuid REFERENCES boards(id) ON DELETE CASCADE;

ALTER TABLE board_statuses
    DROP CONSTRAINT IF EXISTS board_statuses_check;

ALTER TABLE board_statuses
    DROP CONSTRAINT IF EXISTS board_statuses_scope_check;

ALTER TABLE board_statuses
    ADD CONSTRAINT board_statuses_scope_check
        CHECK (channel_id IS NOT NULL OR project_id IS NOT NULL OR board_id IS NOT NULL);

CREATE UNIQUE INDEX IF NOT EXISTS idx_board_statuses_org_board_slug
    ON board_statuses (org_id, board_id, slug)
    WHERE board_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_board_statuses_board_pos
    ON board_statuses (board_id, position ASC, created_at ASC)
    WHERE board_id IS NOT NULL;

-- Idempotent backfill from existing channels with board_key (or tasks).
INSERT INTO boards (org_id, board_key, name, next_task_number)
SELECT
    c.org_id,
    c.board_key,
    initcap(replace(c.name, '-', ' ')),
    GREATEST(c.next_task_number, 0)
FROM channels c
WHERE c.board_key <> ''
ON CONFLICT (org_id, board_key) DO NOTHING;

UPDATE channel_tasks t
SET board_id = b.id
FROM channels c
JOIN boards b
    ON b.org_id = c.org_id
   AND b.board_key = c.board_key
WHERE t.channel_id = c.id
  AND t.board_id IS NULL
  AND c.board_key <> '';

UPDATE channel_tasks
SET source_channel_id = channel_id
WHERE source_channel_id IS NULL
  AND channel_id IS NOT NULL;

UPDATE board_statuses bs
SET board_id = b.id
FROM channels c
JOIN boards b
    ON b.org_id = c.org_id
   AND b.board_key = c.board_key
WHERE bs.channel_id = c.id
  AND bs.board_id IS NULL
  AND c.board_key <> '';

UPDATE boards b
SET next_task_number = GREATEST(
    b.next_task_number,
    COALESCE((SELECT MAX(t.task_number) FROM channel_tasks t WHERE t.board_id = b.id), 0)
);
