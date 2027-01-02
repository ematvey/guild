CREATE TABLE IF NOT EXISTS memory_repos (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    scope TEXT NOT NULL DEFAULT 'profile' CHECK (scope IN ('profile', 'channel', 'swarm', 'shared')),
    owner_id UUID NOT NULL,
    slug TEXT NOT NULL DEFAULT 'memory',
    head_sha TEXT NOT NULL DEFAULT '',
    bundle_s3_key TEXT NOT NULL DEFAULT '',
    bundle_bytes BIGINT NOT NULL DEFAULT 0,
    version BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, scope, owner_id, slug)
);

CREATE INDEX IF NOT EXISTS idx_memory_repos_org_owner
    ON memory_repos (org_id, scope, owner_id);

-- Each assignment gets an identity independent of its editable task and template.
ALTER TABLE channel_tasks ADD COLUMN swarm_instance_id uuid;
UPDATE channel_tasks SET swarm_instance_id = gen_random_uuid() WHERE assignee_type = 'swarm';
CREATE FUNCTION bind_task_swarm_instance() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.assignee_type IS DISTINCT FROM 'swarm' THEN
        NEW.swarm_instance_id := NULL;
    ELSIF TG_OP = 'INSERT' OR NEW.assignee_id IS DISTINCT FROM OLD.assignee_id
        OR NEW.swarm_instance_slug IS DISTINCT FROM OLD.swarm_instance_slug
        OR OLD.swarm_instance_id IS NULL THEN
        NEW.swarm_instance_id := gen_random_uuid();
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER task_swarm_instance BEFORE INSERT OR UPDATE OF assignee_type, assignee_id, swarm_instance_slug
    ON channel_tasks FOR EACH ROW EXECUTE FUNCTION bind_task_swarm_instance();
