ALTER TABLE task_swarm_members
    ADD COLUMN IF NOT EXISTS turn_started_at timestamptz,
    ADD COLUMN IF NOT EXISTS status_reason text NOT NULL DEFAULT '';

ALTER TABLE swarm_peers
    ADD COLUMN IF NOT EXISTS turn_count integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS turn_started_at timestamptz,
    ADD COLUMN IF NOT EXISTS last_activity_at timestamptz,
    ADD COLUMN IF NOT EXISTS status_reason text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS last_failed boolean NOT NULL DEFAULT false;
