ALTER TABLE task_swarm_members
  ADD COLUMN IF NOT EXISTS admission_pending boolean NOT NULL DEFAULT FALSE;
