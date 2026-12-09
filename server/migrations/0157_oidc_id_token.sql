ALTER TABLE oidc_identities
  ADD COLUMN IF NOT EXISTS encrypted_id_token text,
  ADD COLUMN IF NOT EXISTS id_token_expires_at timestamptz;
