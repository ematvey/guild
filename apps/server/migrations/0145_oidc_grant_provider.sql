-- A refresh grant belongs to the provider configuration that issued it.
-- Rows without provenance can be bound after verifying the discovered endpoint.
ALTER TABLE oidc_identities ADD COLUMN config_id UUID REFERENCES oidc_configs(id) ON DELETE CASCADE;
