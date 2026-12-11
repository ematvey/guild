-- Guild v0.9: Direct Substrate runtime, stateless Harnesses & Profiles,
-- Thread-scoped Native Subagents, Actor identity bindings, runtime-neutral
-- dispatch approvals, and runtime-neutral columns on existing tables.
-- Strictly additive & idempotent; legacy kagent tables/columns remain intact
-- during Wave 1 until the runtime cutover removes pkg/kagent.

-- ============================================================================
-- 1. Harnesses & Stateless Execution Profiles
-- ============================================================================

CREATE TABLE IF NOT EXISTS harnesses (
  id UUID PRIMARY KEY,
  org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
  slug TEXT NOT NULL,
  label TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  image_ref TEXT NOT NULL,
  capabilities JSONB NOT NULL DEFAULT '{}'::jsonb,
  default_cpu_millicores INTEGER NOT NULL DEFAULT 2000 CHECK (default_cpu_millicores > 0),
  default_memory_bytes BIGINT NOT NULL DEFAULT 2147483648 CHECK (default_memory_bytes >= 268435456),
  snapshot_fidelity TEXT NOT NULL DEFAULT 'volumes'
    CHECK (snapshot_fidelity IN ('none', 'volumes', 'disk', 'memory')),
  wakeup_probe_port INTEGER NOT NULL DEFAULT 8081 CHECK (wakeup_probe_port > 0),
  wakeup_probe_path TEXT NOT NULL DEFAULT '/readyz',
  worker_pool TEXT NOT NULL DEFAULT 'guild-default',
  idle_timeout_seconds INTEGER NOT NULL DEFAULT 600 CHECK (idle_timeout_seconds >= 30),
  default_env JSONB NOT NULL DEFAULT '{}'::jsonb,
  builtin BOOLEAN NOT NULL DEFAULT false,
  enabled BOOLEAN NOT NULL DEFAULT true,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS harnesses_org_slug_uniq
  ON harnesses (org_id, slug) WHERE org_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS harnesses_global_slug_uniq
  ON harnesses (slug) WHERE org_id IS NULL;

CREATE TABLE IF NOT EXISTS profiles (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  slug TEXT NOT NULL,
  label TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  harness_id UUID NOT NULL REFERENCES harnesses(id) ON DELETE RESTRICT,
  model_route TEXT NOT NULL DEFAULT '',
  system_prompt TEXT NOT NULL DEFAULT '',
  mcp_policy JSONB NOT NULL DEFAULT '{}'::jsonb,
  egress_profile JSONB NOT NULL DEFAULT '{}'::jsonb,
  hooks_config JSONB,
  subagent_policy JSONB NOT NULL DEFAULT '{}'::jsonb,
  allowed_roles TEXT[] NOT NULL DEFAULT '{}',
  available_in_work BOOLEAN NOT NULL DEFAULT true,
  is_default_thread BOOLEAN NOT NULL DEFAULT false,
  is_default_routine BOOLEAN NOT NULL DEFAULT false,
  revision INTEGER NOT NULL DEFAULT 1,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (org_id, slug)
);

CREATE UNIQUE INDEX IF NOT EXISTS profiles_default_thread_uniq
  ON profiles (org_id) WHERE is_default_thread = true;
CREATE UNIQUE INDEX IF NOT EXISTS profiles_default_routine_uniq
  ON profiles (org_id) WHERE is_default_routine = true;
CREATE INDEX IF NOT EXISTS profiles_org_work_idx
  ON profiles (org_id, available_in_work, label);

-- ============================================================================
-- 2. Thread-Scoped Subagent Runs
-- ============================================================================

CREATE TABLE IF NOT EXISTS subagent_runs (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  parent_chat_id UUID NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
  parent_turn_id UUID REFERENCES turn_commands(id) ON DELETE CASCADE,
  child_chat_id UUID REFERENCES chats(id) ON DELETE SET NULL,
  parent_subagent_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
  profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  actor_uid TEXT,
  actor_name TEXT,
  request_id TEXT,
  role TEXT NOT NULL,
  prompt TEXT NOT NULL,
  mode TEXT NOT NULL CHECK (mode IN ('sync', 'async')),
  depth INTEGER NOT NULL DEFAULT 1 CHECK (depth >= 1 AND depth <= 3),
  status TEXT NOT NULL DEFAULT 'spawning'
    CHECK (status IN ('spawning', 'running', 'waiting_approval', 'completed', 'failed', 'cancelled', 'timed_out')),
  model_route TEXT NOT NULL DEFAULT '',
  tool_allowlist TEXT[],
  result_text TEXT,
  error_text TEXT,
  usage_json JSONB,
  started_at TIMESTAMPTZ,
  completed_at TIMESTAMPTZ,
  delivered_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS subagent_runs_parent_turn_req_uniq
  ON subagent_runs (parent_turn_id, request_id)
  WHERE parent_turn_id IS NOT NULL AND request_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS subagent_runs_parent_chat_idx
  ON subagent_runs (parent_chat_id, created_at DESC);
CREATE INDEX IF NOT EXISTS subagent_runs_active_parent_idx
  ON subagent_runs (parent_chat_id)
  WHERE status IN ('spawning', 'running', 'waiting_approval');
CREATE INDEX IF NOT EXISTS subagent_runs_child_chat_idx
  ON subagent_runs (child_chat_id)
  WHERE child_chat_id IS NOT NULL;

-- ============================================================================
-- 3. Substrate Actor Identity Bindings (Verified by guild-gateway & guild-server)
-- ============================================================================

CREATE TABLE IF NOT EXISTS actor_bindings (
  actor_uid TEXT PRIMARY KEY,
  atespace TEXT NOT NULL,
  actor_name TEXT NOT NULL,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  principal_kind TEXT NOT NULL CHECK (principal_kind IN ('human', 'bot', 'workload')),
  email TEXT NOT NULL DEFAULT '',
  role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member', 'bot')),
  oidc_roles TEXT[] NOT NULL DEFAULT '{}',
  chat_id UUID REFERENCES chats(id) ON DELETE CASCADE,
  subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
  profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  tool_allowlist TEXT[],
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  revoked_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS actor_bindings_chat_idx
  ON actor_bindings (chat_id) WHERE chat_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS actor_bindings_subagent_run_idx
  ON actor_bindings (subagent_run_id) WHERE subagent_run_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS actor_bindings_org_actor_name_idx
  ON actor_bindings (org_id, actor_name);
CREATE INDEX IF NOT EXISTS actor_bindings_active_idx
  ON actor_bindings (actor_uid) WHERE revoked_at IS NULL;

CREATE OR REPLACE FUNCTION guild_notify_actor_binding_revoked() RETURNS trigger AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    PERFORM pg_notify('actor_binding_revoked', OLD.actor_uid);
  ELSIF NEW.revoked_at IS NOT NULL AND OLD.revoked_at IS NULL THEN
    PERFORM pg_notify('actor_binding_revoked', NEW.actor_uid);
  END IF;
  RETURN NULL;
END
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_actor_bindings_revoked_notify ON actor_bindings;
CREATE TRIGGER trg_actor_bindings_revoked_notify
  AFTER UPDATE OF revoked_at OR DELETE ON actor_bindings
  FOR EACH ROW EXECUTE FUNCTION guild_notify_actor_binding_revoked();

-- ============================================================================
-- 4. Runtime-Neutral Dispatch Approvals (clean replacement for kagent_dispatch_approvals)
-- ============================================================================

CREATE TABLE IF NOT EXISTS dispatch_approvals (
  request_event_id UUID PRIMARY KEY REFERENCES thread_events(id) ON DELETE CASCADE,
  org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
  chat_id UUID REFERENCES chats(id) ON DELETE CASCADE,
  runtime_run_id TEXT,
  actor_uid TEXT,
  subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
  tool_name TEXT NOT NULL DEFAULT '',
  arguments_hash TEXT NOT NULL DEFAULT '',
  approved BOOLEAN NOT NULL DEFAULT false,
  decided_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  reason TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  consumed_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS dispatch_approvals_chat_idx
  ON dispatch_approvals (chat_id, created_at DESC) WHERE chat_id IS NOT NULL;

-- ============================================================================
-- 5. Additive Runtime-Neutral Columns on Existing Tables
-- ============================================================================

ALTER TABLE chats
  ADD COLUMN IF NOT EXISTS profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS active_actor_uid TEXT,
  ADD COLUMN IF NOT EXISTS active_actor_name TEXT,
  ADD COLUMN IF NOT EXISTS parent_chat_id UUID REFERENCES chats(id) ON DELETE CASCADE,
  ADD COLUMN IF NOT EXISTS subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS chats_active_actor_uid_idx
  ON chats (active_actor_uid) WHERE active_actor_uid IS NOT NULL;
CREATE INDEX IF NOT EXISTS chats_parent_chat_id_idx
  ON chats (parent_chat_id) WHERE parent_chat_id IS NOT NULL;

ALTER TABLE turn_commands
  ADD COLUMN IF NOT EXISTS runtime_run_id TEXT,
  ADD COLUMN IF NOT EXISTS stop_requested BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'user_message'
    CHECK (kind IN ('user_message', 'subagent_result', 'compaction', 'headless_run')),
  ADD COLUMN IF NOT EXISTS last_harness_seq BIGINT NOT NULL DEFAULT 0;

CREATE UNIQUE INDEX IF NOT EXISTS turn_commands_runtime_run_id_uniq
  ON turn_commands (runtime_run_id) WHERE runtime_run_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS turn_commands_subagent_wakeup_uniq
  ON turn_commands (chat_id, subagent_run_id)
  WHERE kind = 'subagent_result' AND subagent_run_id IS NOT NULL;

ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS actor_uid TEXT,
  ADD COLUMN IF NOT EXISTS subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS agent_runs_profile_created_idx
  ON agent_runs (profile_id, created_at DESC) WHERE profile_id IS NOT NULL;

ALTER TABLE agent_routines
  ADD COLUMN IF NOT EXISTS profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL;

ALTER TABLE routine_occurrences
  ADD COLUMN IF NOT EXISTS runtime_run_id TEXT;

-- ============================================================================
-- 6. Live NOTIFY Trigger for Multi-Replica Subagent Hub Fan-Out
-- ============================================================================

CREATE OR REPLACE FUNCTION guild_notify_subagent_run() RETURNS trigger AS $$
BEGIN
  PERFORM pg_notify('guild_subagent_runs',
    json_build_object(
      'org_id', NEW.org_id,
      'parent_chat_id', NEW.parent_chat_id,
      'subagent_run_id', NEW.id,
      'child_chat_id', NEW.child_chat_id,
      'status', NEW.status,
      'depth', NEW.depth
    )::text);
  RETURN NULL;
END
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_subagent_runs_notify ON subagent_runs;
CREATE TRIGGER trg_subagent_runs_notify
  AFTER INSERT OR UPDATE OF status ON subagent_runs
  FOR EACH ROW EXECUTE FUNCTION guild_notify_subagent_run();
