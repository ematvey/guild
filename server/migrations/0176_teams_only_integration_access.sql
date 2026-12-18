-- 0176_teams_only_integration_access.sql
-- Unify integration and execution-profile access control strictly on Guild Teams.
-- Retires legacy integrations.audience_mode, audience_ceiling, team_grants,
-- per-connector IdP role allow-lists (allowed_roles / member_allowed_roles),
-- and profiles.allowed_roles.

DO $$
DECLARE
  con RECORD;
BEGIN
  -- 1. Drop legacy CHECK constraints on integration_connections.audience_mode
  --    and integrations.member_audience_mode so 'roles' can be migrated to 'teams'.
  FOR con IN
    SELECT c.conname
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    WHERE t.relname = 'integration_connections'
      AND c.contype = 'c'
      AND pg_get_constraintdef(c.oid) ILIKE '%audience_mode%'
  LOOP
    EXECUTE format('ALTER TABLE integration_connections DROP CONSTRAINT %I', con.conname);
  END LOOP;

  FOR con IN
    SELECT c.conname
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    WHERE t.relname = 'integrations'
      AND c.contype = 'c'
      AND pg_get_constraintdef(c.oid) ILIKE '%member_audience_mode%'
  LOOP
    EXECUTE format('ALTER TABLE integrations DROP CONSTRAINT %I', con.conname);
  END LOOP;
END $$;

-- 2. Add Guild Team allow-list columns.
ALTER TABLE integration_connections
  ADD COLUMN IF NOT EXISTS allowed_teams TEXT[] NOT NULL DEFAULT '{}';

ALTER TABLE integrations
  ADD COLUMN IF NOT EXISTS member_allowed_teams TEXT[] NOT NULL DEFAULT '{}';

-- 3. Normalize 'roles' -> 'teams' and backfill allowed_teams / member_allowed_teams / required_teams
--    from legacy allowed_roles and team_grants before dropping legacy columns.
DO $$
DECLARE
  has_conn_allowed_roles BOOLEAN;
  has_int_member_allowed_roles BOOLEAN;
  has_int_team_grants BOOLEAN;
  has_int_audience_mode BOOLEAN;
BEGIN
  SELECT EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND table_name = 'integration_connections'
      AND column_name = 'allowed_roles'
  ) INTO has_conn_allowed_roles;

  SELECT EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND table_name = 'integrations'
      AND column_name = 'member_allowed_roles'
  ) INTO has_int_member_allowed_roles;

  SELECT EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND table_name = 'integrations'
      AND column_name = 'team_grants'
  ) INTO has_int_team_grants;

  SELECT EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND table_name = 'integrations'
      AND column_name = 'audience_mode'
  ) INTO has_int_audience_mode;

  -- Copy explicit allowed_roles into allowed_teams on integration_connections.
  IF has_conn_allowed_roles THEN
    UPDATE integration_connections
    SET allowed_teams = allowed_roles
    WHERE cardinality(allowed_teams) = 0
      AND cardinality(allowed_roles) > 0;
  END IF;

  -- Normalize shared connection audience_mode ('roles' -> 'teams').
  UPDATE integration_connections
  SET audience_mode = 'teams'
  WHERE audience_mode = 'roles';

  -- Copy explicit member_allowed_roles into member_allowed_teams on integrations.
  IF has_int_member_allowed_roles THEN
    UPDATE integrations
    SET member_allowed_teams = member_allowed_roles
    WHERE cardinality(member_allowed_teams) = 0
      AND cardinality(member_allowed_roles) > 0;
  END IF;

  -- Normalize member_audience_mode ('roles' -> 'teams').
  UPDATE integrations
  SET member_audience_mode = 'teams'
  WHERE member_audience_mode = 'roles';

  -- Migrate legacy integrations.team_grants into shared connections, member_allowed_teams, and required_teams.
  IF has_int_team_grants AND has_int_audience_mode THEN
    -- Ensure every legacy shared team-scoped integration with team_grants has a default shared connection
    -- (covers rows whose team_grants were repaired by 0167 after 0162).
    INSERT INTO integration_connections (
      org_id, integration_name, name, label, priority, enabled,
      ceiling, audience_mode, allowed_teams, updated_at
    )
    SELECT
      i.org_id,
      i.name,
      'default',
      'Default',
      100,
      true,
      CASE
        WHEN EXISTS (
          SELECT 1 FROM jsonb_each(i.team_grants) AS kv(k, v)
          WHERE COALESCE(v->>'ceiling', 'read') = 'admin'
        ) THEN 'admin'
        WHEN EXISTS (
          SELECT 1 FROM jsonb_each(i.team_grants) AS kv(k, v)
          WHERE COALESCE(v->>'ceiling', 'read') = 'write'
        ) THEN 'write'
        ELSE 'read'
      END,
      'teams',
      COALESCE((
        SELECT array_agg(k ORDER BY k)
        FROM jsonb_object_keys(i.team_grants) AS k
      ), '{}'),
      now()
    FROM integrations i
    WHERE i.mode = 'shared'
      AND i.audience_mode = 'team'
      AND i.team_grants <> '{}'::jsonb
      AND NOT EXISTS (
        SELECT 1 FROM integration_connections ic
        WHERE ic.org_id = i.org_id AND ic.integration_name = i.name
      );

    -- Backfill existing default shared connection when allowed_teams is still empty.
    UPDATE integration_connections ic
    SET audience_mode = 'teams',
        ceiling = CASE
          WHEN ic.audience_mode = 'admins' AND EXISTS (
            SELECT 1 FROM jsonb_each(i.team_grants) AS kv(k, v)
            WHERE COALESCE(v->>'ceiling', 'read') = 'admin'
          ) THEN 'admin'
          WHEN ic.audience_mode = 'admins' AND EXISTS (
            SELECT 1 FROM jsonb_each(i.team_grants) AS kv(k, v)
            WHERE COALESCE(v->>'ceiling', 'read') = 'write'
          ) THEN 'write'
          ELSE ic.ceiling
        END,
        allowed_teams = COALESCE((
          SELECT array_agg(k ORDER BY k)
          FROM jsonb_object_keys(i.team_grants) AS k
        ), '{}')
    FROM integrations i
    WHERE ic.org_id = i.org_id
      AND ic.integration_name = i.name
      AND ic.name = 'default'
      AND ic.audience_mode IN ('teams', 'admins')
      AND cardinality(ic.allowed_teams) = 0
      AND i.audience_mode = 'team'
      AND i.team_grants <> '{}'::jsonb;

    -- Backfill member_allowed_teams for team-scoped Member Auth when still empty.
    UPDATE integrations i
    SET member_audience_mode = 'teams',
        member_allowed_teams = COALESCE((
          SELECT array_agg(k ORDER BY k)
          FROM jsonb_object_keys(i.team_grants) AS k
        ), '{}')
    WHERE i.member_auth_enabled = true
      AND i.member_audience_mode = 'teams'
      AND cardinality(i.member_allowed_teams) = 0
      AND i.audience_mode = 'team'
      AND i.team_grants <> '{}'::jsonb;

    -- Merge any required=true entries from legacy team_grants into required_teams.
    UPDATE integrations i
    SET required_teams = COALESCE((
      SELECT array_agg(DISTINCT t ORDER BY t)
      FROM (
        SELECT unnest(COALESCE(i.required_teams, '{}')) AS t
        UNION
        SELECT kv.k AS t
        FROM jsonb_each(i.team_grants) AS kv(k, v)
        WHERE COALESCE((kv.v->>'required')::boolean, false) = true
      ) merged
      WHERE btrim(t) <> ''
    ), '{}')
    WHERE i.team_grants <> '{}'::jsonb
      AND EXISTS (
        SELECT 1 FROM jsonb_each(i.team_grants) AS kv(k, v)
        WHERE COALESCE((kv.v->>'required')::boolean, false) = true
      );
  END IF;
END $$;

-- 4. Enforce updated CHECK constraints and defaults.
ALTER TABLE integration_connections
  ALTER COLUMN audience_mode SET DEFAULT 'teams',
  ADD CONSTRAINT integration_connections_audience_mode_check
    CHECK (audience_mode IN ('org', 'teams', 'admins'));

ALTER TABLE integrations
  ALTER COLUMN member_audience_mode SET DEFAULT 'org',
  ADD CONSTRAINT integrations_member_audience_mode_check
    CHECK (member_audience_mode IN ('org', 'teams', 'admins'));

-- 5. Drop retired legacy columns on integration_connections and integrations.
ALTER TABLE integration_connections
  DROP COLUMN IF EXISTS allowed_roles;

ALTER TABLE integrations
  DROP COLUMN IF EXISTS audience_mode,
  DROP COLUMN IF EXISTS audience_ceiling,
  DROP COLUMN IF EXISTS team_grants,
  DROP COLUMN IF EXISTS member_allowed_roles;

-- 6. Execution Profiles: switch allowed_roles -> allowed_teams (Guild Teams).
ALTER TABLE profiles
  ADD COLUMN IF NOT EXISTS allowed_teams TEXT[] NOT NULL DEFAULT '{}';

DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND table_name = 'profiles'
      AND column_name = 'allowed_roles'
  ) THEN
    UPDATE profiles
    SET allowed_teams = allowed_roles
    WHERE cardinality(allowed_teams) = 0
      AND cardinality(allowed_roles) > 0;
  END IF;
END $$;

ALTER TABLE profiles
  DROP COLUMN IF EXISTS allowed_roles;
