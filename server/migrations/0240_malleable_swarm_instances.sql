-- Malleable running swarms: Swarm instances (`swarm_instances`) are primary
-- self-contained entities owning their own label, instructions, machine pool,
-- and peer profiles (`profiles.swarm_instance_id`). Templates (`agent_swarms`)
-- are reusable blueprints; deleting a template never deletes running or
-- historical swarm instances.

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS swarm_instance_id uuid REFERENCES swarm_instances(id) ON DELETE CASCADE;

ALTER TABLE profiles
    DROP CONSTRAINT IF EXISTS profiles_single_swarm_owner,
    DROP CONSTRAINT IF EXISTS swarm_profiles_are_private;

ALTER TABLE profiles
    ADD CONSTRAINT profiles_single_swarm_owner
        CHECK (NOT (swarm_id IS NOT NULL AND swarm_instance_id IS NOT NULL)),
    ADD CONSTRAINT swarm_profiles_are_private
        CHECK ((swarm_id IS NULL AND swarm_instance_id IS NULL) OR
            (NOT available_in_work AND NOT is_default_thread AND NOT is_default_routine
             AND session_mode = 'per_task' AND singleton_chat_id IS NULL));

DROP INDEX IF EXISTS profiles_global_slug;
CREATE UNIQUE INDEX profiles_global_slug
    ON profiles (org_id, slug)
    WHERE swarm_id IS NULL AND swarm_instance_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS profiles_swarm_slug
    ON profiles (swarm_id, slug)
    WHERE swarm_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS profiles_swarm_instance_slug
    ON profiles (swarm_instance_id, slug)
    WHERE swarm_instance_id IS NOT NULL;

-- Ensure template profile copy function only copies standalone org profiles
-- and leaves swarm_instance_id NULL.
CREATE OR REPLACE FUNCTION copy_swarm_profile(owner_id uuid, source_id uuid) RETURNS uuid
LANGUAGE plpgsql AS $$
DECLARE
    source profiles%ROWTYPE;
    original_slug text;
    suffix integer := 2;
BEGIN
    SELECT p.* INTO STRICT source FROM profiles p
      JOIN agent_swarms s ON s.org_id=p.org_id
      WHERE s.id=owner_id AND p.id=source_id AND p.swarm_id IS NULL AND p.swarm_instance_id IS NULL;
    source.swarm_id := owner_id;
    source.swarm_instance_id := NULL;
    source.id := gen_random_uuid();
    source.available_in_work := false;
    source.is_default_thread := false;
    source.is_default_routine := false;
    source.session_mode := 'per_task';
    source.singleton_chat_id := NULL;
    source.last_dream_at := NULL;
    source.last_dream_cursor := NULL;
    source.revision := 1;
    source.next_thread_seq := 1;
    source.created_at := now();
    source.updated_at := now();
    original_slug := source.slug;
    WHILE EXISTS (SELECT 1 FROM profiles WHERE swarm_id=owner_id AND slug=source.slug) LOOP
        source.slug := left(original_slug, 63-length(suffix::text)) || '-' || suffix;
        suffix := suffix + 1;
    END LOOP;
    INSERT INTO profiles SELECT source.*;
    INSERT INTO agent_memory_files(id,org_id,profile_id,path,title,content,updated_by)
        VALUES (gen_random_uuid(),source.org_id,source.id,'MEMORY.md','Memory',
                E'# Memory\n\nDurable notes, conventions, and lessons learned across tasks.\n','system');
    RETURN source.id;
END;
$$;

-- Decouple swarm_instances from agent_swarms deletion: ON DELETE CASCADE -> ON DELETE SET NULL.
DO $$
DECLARE
    con_name text;
BEGIN
    FOR con_name IN
        SELECT c.conname
        FROM pg_constraint c
        JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
        WHERE c.conrelid = 'swarm_instances'::regclass
          AND c.contype = 'f'
          AND c.confrelid = 'agent_swarms'::regclass
          AND a.attname = 'swarm_id'
    LOOP
        EXECUTE format('ALTER TABLE swarm_instances DROP CONSTRAINT %I', con_name);
    END LOOP;
END $$;

ALTER TABLE swarm_instances
    ADD CONSTRAINT swarm_instances_swarm_id_fkey
    FOREIGN KEY (swarm_id) REFERENCES agent_swarms(id) ON DELETE SET NULL;

-- Swarm instances own their display label directly.
ALTER TABLE swarm_instances
    ADD COLUMN IF NOT EXISTS label text NOT NULL DEFAULT '';

UPDATE swarm_instances i
SET label = COALESCE(NULLIF(s.label, ''), i.slug)
FROM agent_swarms s
WHERE i.label = '' AND i.swarm_id = s.id;

UPDATE swarm_instances
SET label = slug
WHERE label = '' AND slug <> '';

CREATE OR REPLACE FUNCTION sync_assigned_swarm() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP <> 'INSERT' AND OLD.swarm_instance_id IS NOT NULL AND
       (TG_OP = 'DELETE' OR NEW.deleted_at IS NOT NULL OR OLD.swarm_instance_id IS DISTINCT FROM NEW.swarm_instance_id) THEN
        DELETE FROM swarm_instances WHERE id = OLD.swarm_instance_id AND assigned;
    END IF;
    IF TG_OP <> 'DELETE' AND NEW.swarm_instance_id IS NOT NULL AND NEW.deleted_at IS NULL THEN
        INSERT INTO swarm_instances(id, org_id, swarm_id, team_id, slug, label, instructions, machine_pool, task_id, assigned)
        SELECT NEW.swarm_instance_id, NEW.org_id, s.id, s.team_id,
               COALESCE(NEW.swarm_instance_slug, ''),
               COALESCE(NULLIF(s.label, ''), COALESCE(NEW.swarm_instance_slug, '')),
               s.instructions, s.machine_pool, NEW.id, true
        FROM agent_swarms s
        WHERE s.id = NEW.assignee_id AND s.org_id = NEW.org_id
        ON CONFLICT (id) DO NOTHING;
    END IF;
    RETURN NULL;
END $$;
