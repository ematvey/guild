-- Unify profile memory onto memory_repos (scope = 'profile', slug = 'memory')
-- with shared bundle garbage collection and Git commit revision tracking.

ALTER TABLE agent_memory_files
    ADD COLUMN IF NOT EXISTS revision TEXT NOT NULL DEFAULT '';

ALTER TABLE swarm_archive_gc
    ADD COLUMN IF NOT EXISTS retired_at TIMESTAMPTZ NOT NULL DEFAULT now();

CREATE OR REPLACE FUNCTION retire_swarm_archive() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.bundle_s3_key <> '' AND
       (TG_OP = 'DELETE' OR OLD.bundle_s3_key IS DISTINCT FROM NEW.bundle_s3_key) THEN
        INSERT INTO swarm_archive_gc (object_key, retired_at)
        VALUES (OLD.bundle_s3_key, now())
        ON CONFLICT (object_key) DO NOTHING;
    END IF;
    RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION retire_profile_memory_repo() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM memory_repos WHERE scope = 'profile' AND owner_id = OLD.id;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS retire_profile_memory_repo ON profiles;
CREATE TRIGGER retire_profile_memory_repo
    AFTER DELETE ON profiles
    FOR EACH ROW EXECUTE FUNCTION retire_profile_memory_repo();
