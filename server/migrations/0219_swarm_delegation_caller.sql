ALTER TABLE swarm_delegations
  ADD COLUMN IF NOT EXISTS caller_user_id uuid,
  ADD COLUMN IF NOT EXISTS caller_is_admin boolean NOT NULL DEFAULT FALSE;
