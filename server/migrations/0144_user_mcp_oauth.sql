ALTER TABLE user_mcp_servers ADD COLUMN oauth_enc bytea;

CREATE TABLE user_mcp_oauth_attempts (
  state_hash text PRIMARY KEY,
  org_id uuid NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  draft_enc bytea NOT NULL,
  expires_at timestamptz NOT NULL
);
