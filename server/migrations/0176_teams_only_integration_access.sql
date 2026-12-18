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
  rec RECORD;
  tier RECORD;
  src_rank INTEGER;
  tier_count INTEGER;
  tier_idx INTEGER;
  conn_name TEXT;
  conn_label TEXT;
  conn_priority INTEGER;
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
    -- Ensure every legacy shared team-scoped integration with team_grants has priority-ordered shared
    -- connections preserving per-team ceilings (covers rows repaired by 0167 after 0162).
    FOR rec IN
      SELECT i.org_id, i.name AS integration_name, i.team_grants,
             i.discovered_tools, i.last_probe_status, i.last_probe_error, i.last_probed_at
      FROM integrations i
      WHERE i.mode = 'shared'
        AND i.audience_mode = 'team'
        AND i.team_grants <> '{}'::jsonb
        AND NOT EXISTS (
          SELECT 1 FROM integration_connections ic
          WHERE ic.org_id = i.org_id AND ic.integration_name = i.name
        )
    LOOP
      tier_idx := 0;
      FOR tier IN
        SELECT
          CASE COALESCE(kv.v->>'ceiling', 'read')
            WHEN 'admin' THEN 'admin'
            WHEN 'write' THEN 'write'
            ELSE 'read'
          END AS eff_ceiling,
          CASE COALESCE(kv.v->>'ceiling', 'read')
            WHEN 'admin' THEN 3
            WHEN 'write' THEN 2
            ELSE 1
          END AS ceil_rank,
          array_agg(kv.k ORDER BY kv.k) AS teams
        FROM jsonb_each(rec.team_grants) AS kv(k, v)
        GROUP BY 1, 2
        ORDER BY 2 DESC
      LOOP
        tier_idx := tier_idx + 1;
        IF tier_idx = 1 THEN
          conn_name := 'default';
          conn_label := 'Default';
          conn_priority := 100;
        ELSE
          conn_name := 'legacy_' || tier.eff_ceiling;
          conn_label := 'Legacy ' || initcap(tier.eff_ceiling);
          conn_priority := 100 - (tier_idx - 1) * 10;
        END IF;

        INSERT INTO integration_connections (
          org_id, integration_name, name, label, priority, enabled,
          ceiling, audience_mode, allowed_teams,
          discovered_tools, last_probe_status, last_probe_error, last_probed_at,
          updated_at
        ) VALUES (
          rec.org_id, rec.integration_name, conn_name, conn_label, conn_priority, true,
          tier.eff_ceiling, 'teams', tier.teams,
          rec.discovered_tools, rec.last_probe_status, rec.last_probe_error, rec.last_probed_at,
          now()
        )
        ON CONFLICT (org_id, integration_name, name) DO NOTHING;

        IF conn_name <> 'default' THEN
          INSERT INTO integration_secrets (org_id, integration, connection_name, name, secret_enc, masked, updated_at)
          SELECT org_id, integration, conn_name, name, secret_enc, masked, now()
          FROM integration_secrets
          WHERE org_id = rec.org_id
            AND integration = rec.integration_name
            AND connection_name = 'default'
          ON CONFLICT (org_id, integration, connection_name, name) DO NOTHING;
        END IF;
      END LOOP;
    END LOOP;

    -- Backfill existing default shared connection when allowed_teams is still empty, splitting mixed
    -- team_grants ceilings into separate priority-ordered connections so read-only teams stay restricted.
    -- Named non-default shared connections never inherited legacy team_grants and are left untouched.
    FOR rec IN
      SELECT ic.org_id, ic.integration_name, ic.name AS src_name, ic.label, ic.priority,
             ic.enabled, ic.url_override, ic.ceiling AS src_ceiling, ic.audience_mode AS src_mode,
             ic.allow_autonomous, ic.tool_overrides, ic.config,
             ic.discovered_tools, ic.last_probe_status, ic.last_probe_error, ic.last_probed_at,
             i.team_grants
      FROM integration_connections ic
      JOIN integrations i
        ON i.org_id = ic.org_id AND i.name = ic.integration_name
      WHERE ic.name = 'default'
        AND ic.audience_mode IN ('teams', 'admins')
        AND cardinality(ic.allowed_teams) = 0
        AND i.audience_mode = 'team'
        AND i.team_grants <> '{}'::jsonb
    LOOP
      src_rank := CASE rec.src_ceiling WHEN 'admin' THEN 3 WHEN 'write' THEN 2 ELSE 1 END;
      SELECT count(DISTINCT eff_rank) INTO tier_count
      FROM (
        SELECT
          CASE
            WHEN rec.src_mode = 'admins' THEN
              CASE COALESCE(kv.v->>'ceiling', 'read') WHEN 'admin' THEN 3 WHEN 'write' THEN 2 ELSE 1 END
            ELSE
              LEAST(
                src_rank,
                CASE COALESCE(kv.v->>'ceiling', 'read') WHEN 'admin' THEN 3 WHEN 'write' THEN 2 ELSE 1 END
              )
          END AS eff_rank
        FROM jsonb_each(rec.team_grants) AS kv(k, v)
      ) distinct_tiers;

      -- Reserve contiguous priority slots [rec.priority .. rec.priority + tier_count - 1]
      -- by shifting higher-priority connections up, so split tiers never drop below
      -- lower-priority connections that previously lost to default.
      IF tier_count > 1 THEN
        UPDATE integration_connections
        SET priority = priority + (tier_count - 1)
        WHERE org_id = rec.org_id
          AND integration_name = rec.integration_name
          AND priority > rec.priority;
      END IF;

      tier_idx := 0;
      FOR tier IN
        SELECT
          CASE eff_rank WHEN 3 THEN 'admin' WHEN 2 THEN 'write' ELSE 'read' END AS eff_ceiling,
          eff_rank AS ceil_rank,
          array_agg(k ORDER BY k) AS teams
        FROM (
          SELECT
            kv.k,
            CASE
              WHEN rec.src_mode = 'admins' THEN
                CASE COALESCE(kv.v->>'ceiling', 'read') WHEN 'admin' THEN 3 WHEN 'write' THEN 2 ELSE 1 END
              ELSE
                LEAST(
                  src_rank,
                  CASE COALESCE(kv.v->>'ceiling', 'read') WHEN 'admin' THEN 3 WHEN 'write' THEN 2 ELSE 1 END
                )
            END AS eff_rank
          FROM jsonb_each(rec.team_grants) AS kv(k, v)
        ) per_team
        GROUP BY eff_rank
        ORDER BY eff_rank DESC
      LOOP
        tier_idx := tier_idx + 1;
        conn_priority := rec.priority + (tier_count - tier_idx);
        IF tier_idx = 1 THEN
          UPDATE integration_connections
          SET audience_mode = 'teams',
              priority = conn_priority,
              ceiling = tier.eff_ceiling,
              allowed_teams = tier.teams,
              updated_at = now()
          WHERE org_id = rec.org_id
            AND integration_name = rec.integration_name
            AND name = rec.src_name;
        ELSE
          conn_name := CASE
            WHEN rec.src_name = 'default' THEN 'legacy_' || tier.eff_ceiling
            ELSE left(rec.src_name, 50) || '_legacy_' || tier.eff_ceiling
          END;
          conn_label := CASE
            WHEN btrim(rec.label) <> '' THEN rec.label || ' (' || initcap(tier.eff_ceiling) || ')'
            ELSE 'Legacy ' || initcap(tier.eff_ceiling)
          END;

          INSERT INTO integration_connections (
            org_id, integration_name, name, label, priority, enabled,
            url_override, ceiling, audience_mode, allowed_teams,
            allow_autonomous, tool_overrides, config,
            discovered_tools, last_probe_status, last_probe_error, last_probed_at,
            updated_at
          ) VALUES (
            rec.org_id, rec.integration_name, conn_name, conn_label, conn_priority, rec.enabled,
            rec.url_override, tier.eff_ceiling, 'teams', tier.teams,
            rec.allow_autonomous, rec.tool_overrides, rec.config,
            rec.discovered_tools, rec.last_probe_status, rec.last_probe_error, rec.last_probed_at,
            now()
          )
          ON CONFLICT (org_id, integration_name, name) DO NOTHING;

          INSERT INTO integration_secrets (org_id, integration, connection_name, name, secret_enc, masked, updated_at)
          SELECT org_id, integration, conn_name, name, secret_enc, masked, now()
          FROM integration_secrets
          WHERE org_id = rec.org_id
            AND integration = rec.integration_name
            AND connection_name = rec.src_name
          ON CONFLICT (org_id, integration, connection_name, name) DO NOTHING;
        END IF;
      END LOOP;
    END LOOP;

    -- Backfill member_allowed_teams for team-scoped Member Auth when still empty,
    -- capping member_ceiling fail-closed at the lowest granted team ceiling so no
    -- formerly read-only team is escalated to write/admin.
    UPDATE integrations i
    SET member_audience_mode = 'teams',
        member_ceiling = CASE LEAST(
          CASE i.member_ceiling WHEN 'admin' THEN 3 WHEN 'write' THEN 2 ELSE 1 END,
          COALESCE((
            SELECT MIN(CASE COALESCE(kv.v->>'ceiling', 'read') WHEN 'admin' THEN 3 WHEN 'write' THEN 2 ELSE 1 END)
            FROM jsonb_each(i.team_grants) AS kv(k, v)
          ), 1)
        )
          WHEN 3 THEN 'admin'
          WHEN 2 THEN 'write'
          ELSE 'read'
        END,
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
