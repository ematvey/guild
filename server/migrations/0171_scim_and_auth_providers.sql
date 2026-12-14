-- 0171_scim_and_auth_providers.sql
-- Adds native SCIM 2.0 user/group provisioning support (RFC 7643/7644) and
-- multi-schema upstream identity provider configuration (OIDC + SAML 2.0).

-- 1. Rich SCIM / directory user metadata & activation state.
ALTER TABLE users
  ADD COLUMN IF NOT EXISTS active BOOLEAN NOT NULL DEFAULT true,
  ADD COLUMN IF NOT EXISTS external_id TEXT,
  ADD COLUMN IF NOT EXISTS given_name TEXT,
  ADD COLUMN IF NOT EXISTS family_name TEXT,
  ADD COLUMN IF NOT EXISTS title TEXT,
  ADD COLUMN IF NOT EXISTS department TEXT,
  ADD COLUMN IF NOT EXISTS scim_managed BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();

ALTER TABLE users DROP CONSTRAINT IF EXISTS users_identity_type_check;
ALTER TABLE users ADD CONSTRAINT users_identity_type_check
  CHECK (identity_type IN ('managed', 'oidc', 'saml', 'scim'));

ALTER TABLE users DROP CONSTRAINT IF EXISTS users_oidc_subject_pair;
ALTER TABLE users ADD CONSTRAINT users_oidc_subject_pair
  CHECK (
    (oidc_issuer IS NULL AND oidc_subject IS NULL)
    OR (identity_type IN ('oidc', 'saml') AND oidc_issuer IS NOT NULL AND oidc_subject IS NOT NULL)
  );

CREATE UNIQUE INDEX IF NOT EXISTS users_org_external_id_uidx
  ON users (org_id, external_id)
  WHERE external_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS users_org_active_idx
  ON users (org_id, active);

-- 2. SCIM / directory group metadata on teams.
ALTER TABLE teams
  ADD COLUMN IF NOT EXISTS external_id TEXT,
  ADD COLUMN IF NOT EXISTS scim_managed BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();

CREATE UNIQUE INDEX IF NOT EXISTS teams_org_external_id_uidx
  ON teams (org_id, external_id)
  WHERE external_id IS NOT NULL;

-- 3. Multi-schema upstream identity providers (OIDC 1.0 + SAML 2.0).
CREATE TABLE IF NOT EXISTS auth_providers (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  slug TEXT NOT NULL,
  name TEXT NOT NULL,
  protocol TEXT NOT NULL CHECK (protocol IN ('oidc', 'saml')),
  enabled BOOLEAN NOT NULL DEFAULT true,
  is_default BOOLEAN NOT NULL DEFAULT false,
  config JSONB NOT NULL DEFAULT '{}'::jsonb,
  secret_enc TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (org_id, slug)
);

CREATE INDEX IF NOT EXISTS auth_providers_org_idx
  ON auth_providers (org_id, created_at ASC);

CREATE UNIQUE INDEX IF NOT EXISTS auth_providers_org_default_uidx
  ON auth_providers (org_id)
  WHERE is_default = true;

-- 4. Org-scoped SCIM 2.0 provisioning bearer tokens (SHA-256 hashed at rest).
CREATE TABLE IF NOT EXISTS scim_tokens (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_prefix TEXT NOT NULL,
  created_by UUID REFERENCES users(id) ON DELETE SET NULL,
  last_used_at TIMESTAMPTZ,
  expires_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS scim_tokens_org_idx
  ON scim_tokens (org_id, created_at DESC);
