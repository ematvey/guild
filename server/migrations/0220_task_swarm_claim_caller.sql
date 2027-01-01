ALTER TABLE task_swarm_members
  ADD COLUMN IF NOT EXISTS active_caller_user_id uuid,
  ADD COLUMN IF NOT EXISTS active_caller_is_admin boolean NOT NULL DEFAULT FALSE;
