-- Strict per-connection discovered MCP tools & probe health metadata.
-- Each personal connection and each named shared connection maintains its own
-- isolated tool list and schemas; runtime selects a single winning connection
-- per (user, integration) without mixing tools across connections.
-- Strictly additive & idempotent.

ALTER TABLE member_integration_connections
    ADD COLUMN IF NOT EXISTS discovered_tools jsonb NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE integration_connections
    ADD COLUMN IF NOT EXISTS discovered_tools jsonb NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS last_probe_status text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS last_probe_error text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS last_probed_at timestamptz;

-- Backfill existing shared connection rows from integration-level probe state
-- where the connection has not yet been individually probed.
UPDATE integration_connections ic
SET discovered_tools = i.discovered_tools,
    last_probe_status = CASE WHEN ic.last_probe_status = '' THEN i.last_probe_status ELSE ic.last_probe_status END,
    last_probe_error = CASE WHEN ic.last_probe_error = '' THEN i.last_probe_error ELSE ic.last_probe_error END,
    last_probed_at = COALESCE(ic.last_probed_at, i.last_probed_at)
FROM integrations i
WHERE ic.org_id = i.org_id
  AND ic.integration_name = i.name
  AND ic.discovered_tools = '[]'::jsonb
  AND i.discovered_tools <> '[]'::jsonb;
