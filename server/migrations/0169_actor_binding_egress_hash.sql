-- 0169_actor_binding_egress_hash.sql
-- Persists a deterministic SHA-256 fingerprint of the effective Substrate EgressPolicy
-- provisioned onto each Actor so ensureThreadActor replaces actors whenever profile
-- or runtime egress restrictions change.
ALTER TABLE actor_bindings
  ADD COLUMN IF NOT EXISTS egress_policy_hash TEXT NOT NULL DEFAULT '';
