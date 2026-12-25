-- Guild OAuth 2.1 authorization server for the external MCP endpoint:
-- dynamic client registration, single-use PKCE authorization codes, and
-- rotating opaque access and refresh tokens stored as SHA-256 hashes.

CREATE TABLE IF NOT EXISTS oauth_mcp_clients (
    id UUID PRIMARY KEY,
    client_id TEXT UNIQUE NOT NULL,
    client_secret_hash TEXT,
    client_name TEXT NOT NULL,
    redirect_uris TEXT[] NOT NULL,
    token_endpoint_auth_method TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS oauth_mcp_codes (
    code_hash TEXT PRIMARY KEY,
    client_id TEXT NOT NULL,
    org_id UUID NOT NULL,
    user_id UUID NOT NULL,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    code_challenge_method TEXT NOT NULL,
    scope TEXT NOT NULL,
    auth_generation INT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS oauth_mcp_tokens (
    token_hash TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    family_id UUID NOT NULL,
    client_id TEXT NOT NULL,
    org_id UUID NOT NULL,
    user_id UUID NOT NULL,
    scope TEXT NOT NULL,
    auth_generation INT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    rotated_at TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS oauth_mcp_tokens_user_idx
    ON oauth_mcp_tokens (user_id);

CREATE INDEX IF NOT EXISTS oauth_mcp_tokens_client_user_idx
    ON oauth_mcp_tokens (client_id, user_id);

CREATE INDEX IF NOT EXISTS oauth_mcp_tokens_family_idx
    ON oauth_mcp_tokens (family_id);
