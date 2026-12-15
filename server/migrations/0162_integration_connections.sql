-- Multi-connection Integration model, Keycloak OIDC role persistence, per-connection
-- secret scoping, audit connection tracking, and lossless migration of existing rows.
-- Strictly additive & idempotent.

ALTER TABLE users
  ADD COLUMN IF NOT EXISTS oidc_roles TEXT[] NOT NULL DEFAULT '{}';

ALTER TABLE integrations
  ADD COLUMN IF NOT EXISTS member_auth_enabled BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS member_auth_method TEXT NOT NULL DEFAULT 'oauth_dcr'
    CHECK (member_auth_method IN ('oauth_dcr', 'oauth_static', 'personal_token')),
  ADD COLUMN IF NOT EXISTS member_url_override TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS member_ceiling TEXT NOT NULL DEFAULT 'write'
    CHECK (member_ceiling IN ('read', 'write', 'admin')),
  ADD COLUMN IF NOT EXISTS member_audience_mode TEXT NOT NULL DEFAULT 'org'
    CHECK (member_audience_mode IN ('org', 'roles', 'admins')),
  ADD COLUMN IF NOT EXISTS member_allowed_roles TEXT[] NOT NULL DEFAULT '{}',
  ADD COLUMN IF NOT EXISTS required_teams TEXT[] NOT NULL DEFAULT '{}';

CREATE TABLE IF NOT EXISTS integration_connections (
  org_id UUID NOT NULL,
  integration_name TEXT NOT NULL,
  name TEXT NOT NULL,
  label TEXT NOT NULL DEFAULT '',
  priority INTEGER NOT NULL DEFAULT 100,
  enabled BOOLEAN NOT NULL DEFAULT true,
  url_override TEXT NOT NULL DEFAULT '',
  ceiling TEXT NOT NULL DEFAULT 'read'
    CHECK (ceiling IN ('read', 'write', 'admin')),
  audience_mode TEXT NOT NULL DEFAULT 'roles'
    CHECK (audience_mode IN ('org', 'roles', 'admins')),
  allowed_roles TEXT[] NOT NULL DEFAULT '{}',
  allow_autonomous BOOLEAN NOT NULL DEFAULT false,
  tool_overrides JSONB NOT NULL DEFAULT '{}'::jsonb,
  config JSONB NOT NULL DEFAULT '{}'::jsonb,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (org_id, integration_name, name),
  FOREIGN KEY (org_id, integration_name)
    REFERENCES integrations(org_id, name) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS integration_connections_org_integration_priority_idx
  ON integration_connections (org_id, integration_name, priority DESC, name ASC);

DROP TRIGGER IF EXISTS trg_integration_connections_notify ON integration_connections;
CREATE TRIGGER trg_integration_connections_notify
  AFTER INSERT OR UPDATE OR DELETE ON integration_connections
  FOR EACH ROW EXECUTE FUNCTION guild_notify_member_connections();

ALTER TABLE integration_secrets
  ADD COLUMN IF NOT EXISTS connection_name TEXT NOT NULL DEFAULT 'default';

DO $$
DECLARE
  pk_name TEXT;
  pk_cols INT;
BEGIN
  SELECT c.conname, array_length(c.conkey, 1)
  INTO pk_name, pk_cols
  FROM pg_constraint c
  WHERE c.conrelid = 'integration_secrets'::regclass
    AND c.contype = 'p'
  LIMIT 1;

  IF pk_name IS NULL THEN
    ALTER TABLE integration_secrets
      ADD PRIMARY KEY (org_id, integration, connection_name, name);
  ELSIF pk_cols < 4 THEN
    EXECUTE format('ALTER TABLE integration_secrets DROP CONSTRAINT %I', pk_name);
    ALTER TABLE integration_secrets
      ADD PRIMARY KEY (org_id, integration, connection_name, name);
  END IF;
END $$;

ALTER TABLE integration_audit_events
  ADD COLUMN IF NOT EXISTS connection_name TEXT NOT NULL DEFAULT '';

-- Lossless migration for existing shared-mode integrations:
-- Create a 'default' shared connection preserving ceiling & audience mode.
-- Existing integration_secrets already received connection_name = 'default'.
INSERT INTO integration_connections (
  org_id, integration_name, name, label, priority, enabled,
  ceiling, audience_mode, allowed_roles, updated_at
)
SELECT
  i.org_id,
  i.name,
  'default',
  'Default',
  100,
  true,
  CASE
    WHEN i.audience_ceiling = 'admin' THEN 'admin'
    WHEN i.audience_mode = 'team'
      AND i.team_grants <> '{}'::jsonb
      AND EXISTS (
        SELECT 1
        FROM jsonb_each(i.team_grants) AS kv(k, v)
        WHERE kv.v->>'ceiling' = 'write'
      ) THEN 'write'
    WHEN i.audience_ceiling IN ('read', 'write', 'admin') THEN i.audience_ceiling
    ELSE 'read'
  END,
  CASE
    WHEN i.audience_mode = 'org' THEN 'org'
    WHEN i.audience_mode = 'team' THEN 'roles'
    WHEN i.audience_mode = 'admins' THEN 'admins'
    ELSE 'roles'
  END,
  '{}'::text[],
  COALESCE(i.updated_at, now())
FROM integrations i
WHERE i.mode = 'shared'
ON CONFLICT (org_id, integration_name, name) DO NOTHING;

-- Lossless migration for existing per_user_oauth integrations:
-- Populate member_auth_* columns and required_teams from legacy team_grants.
UPDATE integrations
SET member_auth_enabled = true,
    member_auth_method = CASE
      WHEN COALESCE((oauth_config->>'static_oauth_required')::boolean, false) THEN 'oauth_static'
      ELSE 'oauth_dcr'
    END,
    member_ceiling = CASE
      WHEN audience_ceiling IN ('read', 'write', 'admin') THEN audience_ceiling
      ELSE 'write'
    END,
    member_audience_mode = CASE
      WHEN audience_mode = 'org' THEN 'org'
      WHEN audience_mode = 'admins' THEN 'admins'
      ELSE 'roles'
    END,
    required_teams = COALESCE(
      (
        SELECT array_agg(kv.k ORDER BY kv.k)
        FROM jsonb_each(team_grants) AS kv(k, v)
        WHERE COALESCE((kv.v->>'required')::boolean, false) = true
      ),
      '{}'::text[]
    )
WHERE mode = 'per_user_oauth'
  AND member_auth_enabled = false;

-- Copy existing oauth_client_secret rows to the '__member__' scope for member auth.
INSERT INTO integration_secrets (org_id, integration, connection_name, name, secret_enc, masked, updated_at)
SELECT org_id, integration, '__member__', name, secret_enc, masked, updated_at
FROM integration_secrets
WHERE connection_name = 'default'
  AND name = 'oauth_client_secret'
ON CONFLICT (org_id, integration, connection_name, name) DO NOTHING;
