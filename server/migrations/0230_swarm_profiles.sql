ALTER TABLE profiles
    ADD COLUMN swarm_id uuid REFERENCES agent_swarms(id) ON DELETE CASCADE,
    DROP CONSTRAINT profiles_org_id_slug_key,
    ADD CONSTRAINT swarm_profiles_are_private CHECK (swarm_id IS NULL OR
        (NOT available_in_work AND NOT is_default_thread AND NOT is_default_routine
         AND session_mode = 'per_task' AND singleton_chat_id IS NULL));
CREATE UNIQUE INDEX profiles_global_slug ON profiles(org_id,slug) WHERE swarm_id IS NULL;
CREATE UNIQUE INDEX profiles_swarm_slug ON profiles(swarm_id,slug) WHERE swarm_id IS NOT NULL;

-- Copy configuration only. Each template owns its own identity, memory and sessions.
CREATE FUNCTION copy_swarm_profile(owner_id uuid, source_id uuid) RETURNS uuid
LANGUAGE plpgsql AS $$
DECLARE
    source profiles%ROWTYPE;
    original_slug text;
    suffix integer := 2;
BEGIN
    SELECT p.* INTO STRICT source FROM profiles p
      JOIN agent_swarms s ON s.org_id=p.org_id
      WHERE s.id=owner_id AND p.id=source_id AND p.swarm_id IS NULL;
    source.swarm_id := owner_id;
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

-- Replace template references only. Running instances keep their exact original
-- profile IDs, including their execution history and running turns.
DO $$
DECLARE
    sw record;
    pid uuid;
    roster uuid[];
BEGIN
    FOR sw IN SELECT * FROM agent_swarms LOOP
        roster := sw.participant_profile_ids;
        FOR pid IN SELECT DISTINCT id FROM profiles
                    WHERE org_id=sw.org_id AND id=ANY(sw.participant_profile_ids) LOOP
            roster := array_replace(roster,pid,copy_swarm_profile(sw.id,pid));
        END LOOP;
        UPDATE agent_swarms SET participant_profile_ids=roster WHERE id=sw.id;
    END LOOP;
END;
$$;
