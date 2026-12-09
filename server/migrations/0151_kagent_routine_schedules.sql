ALTER TABLE agent_routines
  ADD COLUMN kagent_schedule_id UUID UNIQUE,
  ADD COLUMN kagent_schedule_paused BOOLEAN,
  ADD COLUMN kagent_next_execution_at TIMESTAMPTZ;
