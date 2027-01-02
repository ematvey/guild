-- Personal swarms: allow any active Member to own private personal swarm
-- templates and direct personal swarm instances (strictly scoped to owner_user_id).

ALTER TABLE agent_swarms
    ADD COLUMN IF NOT EXISTS owner_user_id uuid REFERENCES users(id) ON DELETE CASCADE;

CREATE INDEX IF NOT EXISTS agent_swarms_owner
    ON agent_swarms (org_id, owner_user_id)
    WHERE owner_user_id IS NOT NULL;

DO $$
DECLARE
    con_name text;
BEGIN
    FOR con_name IN
        SELECT conname
        FROM pg_constraint
        WHERE conrelid = 'agent_swarms'::regclass
          AND contype = 'u'
          AND pg_get_constraintdef(oid) LIKE '%(org_id, slug)%'
    LOOP
        EXECUTE format('ALTER TABLE agent_swarms DROP CONSTRAINT %I', con_name);
    END LOOP;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS agent_swarms_org_team_slug
    ON agent_swarms (org_id, slug)
    WHERE owner_user_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS agent_swarms_owner_slug
    ON agent_swarms (org_id, owner_user_id, slug)
    WHERE owner_user_id IS NOT NULL;

ALTER TABLE swarm_instances
    ADD COLUMN IF NOT EXISTS owner_user_id uuid REFERENCES users(id) ON DELETE CASCADE;

CREATE INDEX IF NOT EXISTS swarm_instances_owner
    ON swarm_instances (org_id, owner_user_id)
    WHERE owner_user_id IS NOT NULL AND ended_at IS NULL;

DO $$
DECLARE
    con_name text;
BEGIN
    FOR con_name IN
        SELECT conname
        FROM pg_constraint
        WHERE conrelid = 'swarm_instances'::regclass
          AND contype = 'c'
          AND conname = 'direct_team_required'
    LOOP
        EXECUTE format('ALTER TABLE swarm_instances DROP CONSTRAINT %I', con_name);
    END LOOP;
END $$;

ALTER TABLE swarm_instances
    ADD CONSTRAINT direct_team_required
    CHECK (assigned OR team_id IS NOT NULL OR owner_user_id IS NOT NULL);
