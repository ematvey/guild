-- A refresh token may only be replayed against the deployment's configured
-- provider and client that issued it.
ALTER TABLE oidc_identities ADD COLUMN provider_key text;
