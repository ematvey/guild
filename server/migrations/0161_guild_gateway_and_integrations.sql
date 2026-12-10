-- Guild Gateway (Hosted LLM + Tool & Integrations Gateway), per-Team required
-- personal OAuth connections, isolated Member OAuth credential storage, audit
-- events, and live WebSocket NOTIFY triggers. Strictly additive & idempotent.

ALTER TABLE integrations
  ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS label TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS mode TEXT NOT NULL DEFAULT 'shared'
    CHECK (mode IN ('shared', 'per_user_oauth')),
  ADD COLUMN IF NOT EXISTS url TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS oauth_config JSONB NOT NULL DEFAULT '{}'::jsonb,
  ADD COLUMN IF NOT EXISTS audience_mode TEXT NOT NULL DEFAULT 'admins'
    CHECK (audience_mode IN ('admins', 'org', 'team')),
  ADD COLUMN IF NOT EXISTS audience_ceiling TEXT NOT NULL DEFAULT 'read'
    CHECK (audience_ceiling IN ('read', 'write')),
  ADD COLUMN IF NOT EXISTS team_grants JSONB NOT NULL DEFAULT '{}'::jsonb,
  ADD COLUMN IF NOT EXISTS tool_curation JSONB NOT NULL DEFAULT '{}'::jsonb,
  ADD COLUMN IF NOT EXISTS discovered_tools JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN IF NOT EXISTS last_probe_status TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS last_probe_error TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS last_probed_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS member_integration_connections (
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  integration_name TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'disconnected'
    CHECK (status IN ('connected', 'expired', 'error', 'disconnected')),
  account_label TEXT NOT NULL DEFAULT '',
  oauth_enc BYTEA,
  headers_enc BYTEA,
  last_error TEXT NOT NULL DEFAULT '',
  connected_at TIMESTAMPTZ,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (org_id, user_id, integration_name),
  FOREIGN KEY (org_id, integration_name)
    REFERENCES integrations(org_id, name) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS member_integration_connections_org_user_idx
  ON member_integration_connections (org_id, user_id);

CREATE TABLE IF NOT EXISTS integration_audit_events (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  integration_name TEXT NOT NULL,
  tool_name TEXT NOT NULL,
  via TEXT NOT NULL DEFAULT 'mcp',
  outcome TEXT NOT NULL DEFAULT 'ok',
  latency_ms INTEGER NOT NULL DEFAULT 0,
  error_text TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS integration_audit_events_org_created_idx
  ON integration_audit_events (org_id, created_at DESC);
CREATE INDEX IF NOT EXISTS integration_audit_events_org_integration_idx
  ON integration_audit_events (org_id, integration_name, created_at DESC);

ALTER TABLE provider_keys
  ADD COLUMN IF NOT EXISTS protocol TEXT NOT NULL DEFAULT 'openai',
  ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();

ALTER TABLE model_routes
  ADD COLUMN IF NOT EXISTS alias TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS upstream_model TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS context_window INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS monthly_spend_limit_usd DOUBLE PRECISION;

ALTER TABLE usage_events
  ADD COLUMN IF NOT EXISTS cost_usd DOUBLE PRECISION,
  ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'kagent';

CREATE OR REPLACE FUNCTION guild_notify_member_connections() RETURNS trigger AS $$
DECLARE
  org_val uuid;
  user_val uuid;
BEGIN
  IF TG_TABLE_NAME = 'member_integration_connections' THEN
    IF TG_OP = 'DELETE' THEN
      org_val := OLD.org_id;
      user_val := OLD.user_id;
    ELSE
      org_val := NEW.org_id;
      user_val := NEW.user_id;
    END IF;
    PERFORM pg_notify('guild_member_connections',
      json_build_object('org_id', org_val, 'user_id', user_val)::text);
  ELSE
    IF TG_OP = 'DELETE' THEN
      org_val := OLD.org_id;
    ELSE
      org_val := NEW.org_id;
    END IF;
    PERFORM pg_notify('guild_member_connections',
      json_build_object('org_id', org_val)::text);
  END IF;
  RETURN NULL;
END
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_member_integration_connections_notify ON member_integration_connections;
CREATE TRIGGER trg_member_integration_connections_notify
  AFTER INSERT OR UPDATE OR DELETE ON member_integration_connections
  FOR EACH ROW EXECUTE FUNCTION guild_notify_member_connections();

DROP TRIGGER IF EXISTS trg_integrations_notify ON integrations;
CREATE TRIGGER trg_integrations_notify
  AFTER INSERT OR UPDATE OR DELETE ON integrations
  FOR EACH ROW EXECUTE FUNCTION guild_notify_member_connections();
