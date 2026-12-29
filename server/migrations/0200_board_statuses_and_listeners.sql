-- Customizable per-board statuses (columns) and per-column Agent Profile listeners.
-- Drops the fixed 5-status CHECK on channel_tasks so each channel/project board
-- can define custom workflow stages (e.g. "needs_testing") and attach listening agents.

ALTER TABLE channel_tasks
    DROP CONSTRAINT IF EXISTS channel_tasks_status_check;

ALTER TABLE channel_tasks
    ADD CONSTRAINT channel_tasks_status_nonempty_check
        CHECK (length(trim(status)) >= 1 AND length(status) <= 64);

CREATE TABLE IF NOT EXISTS board_statuses (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    channel_id UUID REFERENCES channels(id) ON DELETE CASCADE,
    project_id UUID REFERENCES projects(id) ON DELETE CASCADE,
    slug TEXT NOT NULL CHECK (length(trim(slug)) >= 1 AND length(slug) <= 64),
    label TEXT NOT NULL CHECK (length(trim(label)) >= 1 AND length(label) <= 80),
    color TEXT NOT NULL DEFAULT 'muted',
    position DOUBLE PRECISION NOT NULL DEFAULT 0,
    listener_profile_ids UUID[] NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((channel_id IS NOT NULL) <> (project_id IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS board_statuses_channel_slug_uniq
    ON board_statuses (channel_id, lower(slug))
    WHERE channel_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS board_statuses_project_slug_uniq
    ON board_statuses (project_id, lower(slug))
    WHERE project_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS board_statuses_channel_pos_idx
    ON board_statuses (channel_id, position ASC, created_at ASC)
    WHERE channel_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS board_statuses_project_pos_idx
    ON board_statuses (project_id, position ASC, created_at ASC)
    WHERE project_id IS NOT NULL;
