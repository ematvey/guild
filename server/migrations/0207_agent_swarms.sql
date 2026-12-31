-- Top-level reusable org-level Agent Swarms: a designated Swarm Lead profile
-- plus an ordered list of Participant profiles the lead can spawn on demand.

CREATE TABLE IF NOT EXISTS agent_swarms (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    slug text NOT NULL,
    label text NOT NULL,
    description text NOT NULL DEFAULT '',
    lead_profile_id uuid REFERENCES profiles(id) ON DELETE SET NULL,
    participant_profile_ids uuid[] NOT NULL DEFAULT '{}'::uuid[],
    instructions text NOT NULL DEFAULT '',
    max_turns int NOT NULL DEFAULT 30,
    next_instance_seq bigint NOT NULL DEFAULT 0,
    created_by_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, slug)
);

CREATE INDEX IF NOT EXISTS idx_agent_swarms_org
    ON agent_swarms (org_id, created_at ASC);

-- Allow channel_tasks to be assigned directly to a Swarm and record the
-- monotonically numbered swarm instance slug (e.g. delivery-swarm-1).
DO $$
DECLARE
    con_name text;
BEGIN
    FOR con_name IN
        SELECT conname
        FROM pg_constraint
        WHERE conrelid = 'channel_tasks'::regclass
          AND contype = 'c'
          AND pg_get_constraintdef(oid) LIKE '%assignee_type%'
    LOOP
        EXECUTE format('ALTER TABLE channel_tasks DROP CONSTRAINT %I', con_name);
    END LOOP;
END $$;

ALTER TABLE channel_tasks
    ADD CONSTRAINT channel_tasks_assignee_type_check
    CHECK (assignee_type IN ('member', 'profile', 'swarm'));

ALTER TABLE channel_tasks
    ADD COLUMN IF NOT EXISTS swarm_instance_slug text NOT NULL DEFAULT '';
