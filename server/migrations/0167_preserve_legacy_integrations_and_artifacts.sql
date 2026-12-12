-- Idempotent upgrade compatibility for already-migrated v0.9 databases:
--   1. Ensure agent_delegation_artifacts (if present) detaches agent_id with
--      ON DELETE SET NULL instead of cascade-deleting historical rows.
--   2. Backfill blank integrations.kind, label, and url from legacy metadata.
--   3. Backfill integrations.audience_mode, audience_ceiling, and team_grants
--      ONLY where legacy audience <> 'admins' or integration_grants exist AND
--      audience_mode = 'admins', without overwriting already-customized
--      integration_connections rows.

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

UPDATE integrations
SET kind = COALESCE(NULLIF(kind, ''), name),
    label = COALESCE(NULLIF(label, ''), name)
WHERE COALESCE(kind, '') = ''
   OR COALESCE(label, '') = '';

UPDATE integrations
SET url = COALESCE(
      NULLIF(BTRIM(config->>'url'), ''),
      NULLIF(BTRIM(config->>'endpoint'), ''),
      ''
    )
WHERE url = ''
  AND (
    NULLIF(BTRIM(config->>'url'), '') IS NOT NULL
    OR NULLIF(BTRIM(config->>'endpoint'), '') IS NOT NULL
  );

DO $$
DECLARE
  has_audience BOOLEAN;
  has_org_ceiling BOOLEAN;
  has_grants BOOLEAN;
BEGIN
  SELECT EXISTS (
    SELECT 1
    FROM information_schema.columns
    WHERE table_schema = 'public'
      AND table_name = 'integrations'
      AND column_name = 'audience'
  ) INTO has_audience;

  SELECT EXISTS (
    SELECT 1
    FROM information_schema.columns
    WHERE table_schema = 'public'
      AND table_name = 'integrations'
      AND column_name = 'org_ceiling'
  ) INTO has_org_ceiling;

  has_grants := (
    to_regclass('public.integration_grants') IS NOT NULL
    AND to_regclass('public.teams') IS NOT NULL
  );

  IF NOT has_audience AND NOT has_grants THEN
    RETURN;
  END IF;

  IF has_audience AND has_org_ceiling AND has_grants THEN
    WITH grants_agg AS (
      SELECT ig.integration_id,
             jsonb_object_agg(t.name, jsonb_build_object('ceiling', ig.ceiling)) AS grants
      FROM integration_grants ig
      JOIN teams t ON t.id = ig.team_id
      GROUP BY ig.integration_id
    )
    UPDATE integrations i
    SET audience_mode = CASE
          WHEN i.audience IN ('org', 'team') THEN i.audience
          ELSE i.audience_mode
        END,
        audience_ceiling = CASE
          WHEN i.org_ceiling IN ('read', 'write')
           AND i.audience_ceiling = 'read'
           AND i.org_ceiling <> 'read'
            THEN i.org_ceiling
          ELSE i.audience_ceiling
        END,
        team_grants = CASE
          WHEN i.team_grants = '{}'::jsonb AND g.grants IS NOT NULL
            THEN g.grants
          ELSE i.team_grants
        END
    FROM (SELECT id FROM integrations) base
    LEFT JOIN grants_agg g ON g.integration_id = base.id
    WHERE i.id = base.id
      AND i.audience_mode = 'admins'
      AND (
        i.audience <> 'admins'
        OR g.grants IS NOT NULL
      )
      AND (
        (i.audience IN ('org', 'team') AND i.audience_mode IS DISTINCT FROM i.audience)
        OR (i.org_ceiling IN ('read', 'write') AND i.audience_ceiling = 'read' AND i.org_ceiling <> 'read')
        OR (i.team_grants = '{}'::jsonb AND g.grants IS NOT NULL)
      );
  ELSIF has_audience AND has_org_ceiling THEN
    UPDATE integrations
    SET audience_mode = CASE
          WHEN audience IN ('org', 'team') THEN audience
          ELSE audience_mode
        END,
        audience_ceiling = CASE
          WHEN org_ceiling IN ('read', 'write')
           AND audience_ceiling = 'read'
           AND org_ceiling <> 'read'
            THEN org_ceiling
          ELSE audience_ceiling
        END
    WHERE audience_mode = 'admins'
      AND audience <> 'admins'
      AND (
        (audience IN ('org', 'team') AND audience_mode IS DISTINCT FROM audience)
        OR (org_ceiling IN ('read', 'write') AND audience_ceiling = 'read' AND org_ceiling <> 'read')
      );
  ELSIF has_grants THEN
    WITH grants_agg AS (
      SELECT ig.integration_id,
             jsonb_object_agg(t.name, jsonb_build_object('ceiling', ig.ceiling)) AS grants
      FROM integration_grants ig
      JOIN teams t ON t.id = ig.team_id
      GROUP BY ig.integration_id
    )
    UPDATE integrations i
    SET team_grants = g.grants
    FROM grants_agg g
    WHERE i.id = g.integration_id
      AND i.audience_mode = 'admins'
      AND i.team_grants = '{}'::jsonb;
  END IF;
END
$$;
