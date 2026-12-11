-- Decouple hosted kagent runs from legacy PostgreSQL agents and agent_threads
-- container rows, and remove retired personal and shadow agent rows while
-- preserving all chats, transcripts, runs, routines, and historical records.

ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
  ADD COLUMN IF NOT EXISTS chat_id UUID REFERENCES chats(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS kagent_agent TEXT;

ALTER TABLE agent_runs
  ALTER COLUMN agent_id DROP NOT NULL;

-- Ensure removing a legacy agent row detaches runs, routines, and notices
-- rather than cascade-deleting historical activity or member schedules.
ALTER TABLE agent_runs
  DROP CONSTRAINT IF EXISTS agent_runs_agent_id_fkey,
  ADD CONSTRAINT agent_runs_agent_id_fkey
    FOREIGN KEY (agent_id) REFERENCES agents(id) ON DELETE SET NULL;

ALTER TABLE agent_routines
  DROP CONSTRAINT IF EXISTS agent_routines_agent_id_fkey,
  ADD CONSTRAINT agent_routines_agent_id_fkey
    FOREIGN KEY (agent_id) REFERENCES agents(id) ON DELETE SET NULL;

ALTER TABLE agent_notices
  DROP CONSTRAINT IF EXISTS agent_notices_agent_id_fkey,
  ADD CONSTRAINT agent_notices_agent_id_fkey
    FOREIGN KEY (agent_id) REFERENCES agents(id) ON DELETE SET NULL;

-- Guard agent_delegation_artifacts if present on an older schema: detach
-- agent_id on delete instead of cascade-deleting historical delegation rows.
DO $$
DECLARE
  c RECORD;
  col_attnum SMALLINT;
BEGIN
  IF to_regclass('public.agent_delegation_artifacts') IS NULL THEN
    RETURN;
  END IF;

  ALTER TABLE public.agent_delegation_artifacts
    ALTER COLUMN agent_id DROP NOT NULL;

  SELECT attnum INTO col_attnum
  FROM pg_attribute
  WHERE attrelid = 'public.agent_delegation_artifacts'::regclass
    AND attname = 'agent_id'
    AND NOT attisdropped;

  IF col_attnum IS NOT NULL AND to_regclass('public.agents') IS NOT NULL THEN
    FOR c IN
      SELECT conname
      FROM pg_constraint
      WHERE conrelid = 'public.agent_delegation_artifacts'::regclass
        AND contype = 'f'
        AND confrelid = 'public.agents'::regclass
        AND conkey = ARRAY[col_attnum]
        AND confdeltype <> 'n'
    LOOP
      EXECUTE format('ALTER TABLE public.agent_delegation_artifacts DROP CONSTRAINT %I', c.conname);
    END LOOP;

    IF NOT EXISTS (
      SELECT 1
      FROM pg_constraint
      WHERE conrelid = 'public.agent_delegation_artifacts'::regclass
        AND contype = 'f'
        AND confrelid = 'public.agents'::regclass
        AND conkey = ARRAY[col_attnum]
        AND confdeltype = 'n'
    ) THEN
      ALTER TABLE public.agent_delegation_artifacts
        DROP CONSTRAINT IF EXISTS agent_delegation_artifacts_agent_id_fkey,
        ADD CONSTRAINT agent_delegation_artifacts_agent_id_fkey
          FOREIGN KEY (agent_id) REFERENCES public.agents(id) ON DELETE SET NULL;
    END IF;
  END IF;
END
$$;

-- Backfill org_id, chat_id, and kagent_agent on existing agent_runs rows.
UPDATE agent_runs r
SET chat_id = COALESCE(r.chat_id, t.chat_id),
    org_id = COALESCE(r.org_id, c.org_id),
    kagent_agent = COALESCE(NULLIF(r.kagent_agent, ''), NULLIF(c.kagent_agent, ''))
FROM agent_threads t
JOIN chats c ON c.id = t.chat_id
WHERE r.thread_id = t.id
  AND (r.chat_id IS NULL OR r.org_id IS NULL OR r.kagent_agent IS NULL);

UPDATE agent_runs r
SET org_id = COALESCE(r.org_id, c.org_id),
    kagent_agent = COALESCE(NULLIF(r.kagent_agent, ''), NULLIF(c.kagent_agent, ''))
FROM chats c
WHERE r.chat_id = c.id
  AND (r.org_id IS NULL OR r.kagent_agent IS NULL);

UPDATE agent_runs r
SET org_id = a.org_id
FROM agents a
WHERE r.agent_id = a.id
  AND r.org_id IS NULL;

-- Ensure routines have org_id and owner_user_id populated before detaching
-- retired legacy agent rows.
UPDATE agent_routines r
SET org_id = COALESCE(r.org_id, a.org_id),
    owner_user_id = COALESCE(r.owner_user_id, r.created_by_user_id, a.owner_user_id)
FROM agents a
WHERE r.agent_id = a.id
  AND (r.org_id IS NULL OR r.owner_user_id IS NULL);

CREATE INDEX IF NOT EXISTS agent_runs_org_created_idx
  ON agent_runs (org_id, created_at DESC);

CREATE INDEX IF NOT EXISTS agent_runs_chat_created_idx
  ON agent_runs (chat_id, created_at DESC)
  WHERE chat_id IS NOT NULL;

-- Resolve org_id directly from agent_runs.org_id or chats.org_id so runs
-- without a legacy agents row still emit live notifications.
CREATE OR REPLACE FUNCTION guild_notify_agent_run() RETURNS trigger AS $$
DECLARE
  org uuid;
BEGIN
  org := NEW.org_id;
  IF org IS NULL AND NEW.chat_id IS NOT NULL THEN
    SELECT c.org_id INTO org FROM chats c WHERE c.id = NEW.chat_id;
  END IF;
  IF org IS NULL AND NEW.agent_id IS NOT NULL THEN
    SELECT a.org_id INTO org FROM agents a WHERE a.id = NEW.agent_id;
  END IF;
  IF org IS NULL THEN
    RETURN NULL;
  END IF;
  PERFORM pg_notify('guild_agent_runs',
    json_build_object(
      'org_id', org,
      'user_id', NEW.user_id,
      'agent_id', NEW.agent_id,
      'chat_id', NEW.chat_id,
      'run_id', NEW.id
    )::text);
  IF NEW.routine_id IS NOT NULL THEN
    PERFORM pg_notify('guild_agent_routines',
      json_build_object(
        'org_id', org,
        'user_id', NEW.user_id,
        'agent_id', NEW.agent_id
      )::text);
  END IF;
  RETURN NULL;
END
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION guild_notify_agent_routine() RETURNS trigger AS $$
DECLARE
  row_ agent_routines%ROWTYPE;
  org uuid;
BEGIN
  IF TG_OP = 'DELETE' THEN
    row_ := OLD;
  ELSE
    row_ := NEW;
  END IF;
  org := row_.org_id;
  IF org IS NULL AND row_.agent_id IS NOT NULL THEN
    SELECT a.org_id INTO org FROM agents a WHERE a.id = row_.agent_id;
  END IF;
  IF org IS NOT NULL THEN
    PERFORM pg_notify('guild_agent_routines',
      json_build_object(
        'org_id', org,
        'user_id', row_.owner_user_id,
        'agent_id', row_.agent_id
      )::text);
  END IF;
  RETURN NULL;
END
$$ LANGUAGE plpgsql;

-- Remove retired personal assistant rows and synthesized shadow rows for
-- kagent targets (model = '' AND visibility = 'org'), detaching runs,
-- routines, notices, and threads first so all conversations and history stay
-- intact.
DO $$
DECLARE
  retired_agent_ids UUID[];
  retired_thread_ids UUID[];
BEGIN
  SELECT COALESCE(ARRAY_AGG(id), ARRAY[]::UUID[])
    INTO retired_agent_ids
    FROM agents
   WHERE is_personal = true
      OR (model = '' AND visibility = 'org');

  IF cardinality(retired_agent_ids) = 0 THEN
    RETURN;
  END IF;

  SELECT COALESCE(ARRAY_AGG(id), ARRAY[]::UUID[])
    INTO retired_thread_ids
    FROM agent_threads
   WHERE agent_id = ANY(retired_agent_ids);

  UPDATE agent_runs
     SET agent_id = CASE WHEN agent_id = ANY(retired_agent_ids) THEN NULL ELSE agent_id END,
         thread_id = CASE WHEN thread_id = ANY(retired_thread_ids) THEN NULL ELSE thread_id END,
         delegate_agent_id = CASE WHEN delegate_agent_id = ANY(retired_agent_ids) THEN NULL ELSE delegate_agent_id END
   WHERE agent_id = ANY(retired_agent_ids)
      OR thread_id = ANY(retired_thread_ids)
      OR delegate_agent_id = ANY(retired_agent_ids);

  UPDATE agent_routines
     SET agent_id = NULL
   WHERE agent_id = ANY(retired_agent_ids);

  UPDATE agent_notices
     SET agent_id = NULL
   WHERE agent_id = ANY(retired_agent_ids);

  IF cardinality(retired_thread_ids) > 0 THEN
    UPDATE agent_threads
       SET parent_thread_id = NULL
     WHERE parent_thread_id = ANY(retired_thread_ids);

    UPDATE agent_threads
       SET origin_thread_id = NULL
     WHERE origin_thread_id = ANY(retired_thread_ids);

    DELETE FROM agent_threads
     WHERE id = ANY(retired_thread_ids);
  END IF;

  DELETE FROM agents
   WHERE id = ANY(retired_agent_ids);
END
$$;
