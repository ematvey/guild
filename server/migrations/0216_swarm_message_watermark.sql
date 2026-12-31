-- Each worker tracks the last board message consumed by a Turn.
ALTER TABLE task_swarm_members
    ADD COLUMN IF NOT EXISTS last_consumed_message_at timestamptz;
