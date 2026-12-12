-- Core schema additions for Guild 0.8.0: PostgreSQL usage and skill read
-- analytics, Member-owned recurring Routines with durable once-only
-- occurrence claims, kagent Session context occupancy, and Stop-and-send
-- Turn command queueing. All statements are strictly additive and idempotent.

CREATE TABLE IF NOT EXISTS usage_events (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  team_id UUID REFERENCES teams(id) ON DELETE SET NULL,
  chat_id UUID REFERENCES chats(id) ON DELETE SET NULL,
  run_id UUID REFERENCES agent_runs(id) ON DELETE SET NULL,
  execution_key TEXT UNIQUE,
  model TEXT NOT NULL DEFAULT '',
  input_tokens BIGINT,
  output_tokens BIGINT,
  reasoning_tokens BIGINT,
  cached_tokens BIGINT,
  token_known BOOLEAN NOT NULL DEFAULT false,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS usage_events_org_created_idx
  ON usage_events (org_id, created_at DESC);
CREATE INDEX IF NOT EXISTS usage_events_org_user_created_idx
  ON usage_events (org_id, user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS usage_events_org_model_created_idx
  ON usage_events (org_id, model, created_at DESC);

CREATE TABLE IF NOT EXISTS skill_read_events (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  skill_id UUID NOT NULL REFERENCES registry_items(id) ON DELETE CASCADE,
  user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS skill_read_events_org_skill_created_idx
  ON skill_read_events (org_id, skill_id, created_at DESC);

ALTER TABLE agent_routines
  ALTER COLUMN agent_id DROP NOT NULL;

ALTER TABLE agent_routines
  ADD COLUMN IF NOT EXISTS org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
  ADD COLUMN IF NOT EXISTS owner_user_id UUID REFERENCES users(id) ON DELETE CASCADE,
  ADD COLUMN IF NOT EXISTS delivery_chat_id UUID REFERENCES chats(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS consecutive_failures INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS last_failure_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS auto_paused_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS retired_native_schedule_id UUID;

UPDATE agent_routines r
SET org_id = COALESCE(r.org_id, a.org_id),
    owner_user_id = COALESCE(r.owner_user_id, r.created_by_user_id, a.owner_user_id)
FROM agents a
WHERE r.agent_id = a.id
  AND (r.org_id IS NULL OR r.owner_user_id IS NULL);

CREATE INDEX IF NOT EXISTS agent_routines_org_owner_idx
  ON agent_routines (org_id, owner_user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS routine_occurrences (
  id UUID PRIMARY KEY,
  routine_id UUID NOT NULL REFERENCES agent_routines(id) ON DELETE CASCADE,
  occurrence_key TEXT NOT NULL UNIQUE,
  scheduled_for TIMESTAMPTZ NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending'
    CHECK (status IN ('pending', 'claimed', 'running', 'succeeded', 'failed', 'skipped')),
  kagent_task_id TEXT,
  run_id UUID REFERENCES agent_runs(id) ON DELETE SET NULL,
  claimed_by TEXT,
  lease_until TIMESTAMPTZ,
  error_text TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  settled_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS routine_occurrences_routine_sched_idx
  ON routine_occurrences (routine_id, scheduled_for DESC);
CREATE INDEX IF NOT EXISTS routine_occurrences_status_lease_idx
  ON routine_occurrences (status, lease_until);

ALTER TABLE chats
  ADD COLUMN IF NOT EXISTS context_occupied_tokens INTEGER,
  ADD COLUMN IF NOT EXISTS context_limit_tokens INTEGER,
  ADD COLUMN IF NOT EXISTS context_session_id TEXT,
  ADD COLUMN IF NOT EXISTS context_updated_at TIMESTAMPTZ;

ALTER TABLE turn_commands
  ADD COLUMN IF NOT EXISTS stop_and_send BOOLEAN NOT NULL DEFAULT false;
