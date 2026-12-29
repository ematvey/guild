-- Migration 0201: First-class per-agent Memory files & decoupled Dreaming (consolidation).
-- Replaces the old APEC-compaction Space Curator with one dedicated, self-contained
-- memory store per Agent Profile (MEMORY.md index + concise topic notes) and a
-- time/activity-gated background Dreamer.

ALTER TABLE profiles
  ADD COLUMN IF NOT EXISTS dream_enabled BOOLEAN NOT NULL DEFAULT TRUE,
  ADD COLUMN IF NOT EXISTS dream_interval_hours INT NOT NULL DEFAULT 6,
  ADD COLUMN IF NOT EXISTS dream_min_events INT NOT NULL DEFAULT 5,
  ADD COLUMN IF NOT EXISTS last_dream_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS last_dream_cursor TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS agent_memory_files (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  profile_id UUID NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
  path TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  content TEXT NOT NULL DEFAULT '',
  updated_by TEXT NOT NULL DEFAULT 'dream',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (profile_id, path)
);

CREATE INDEX IF NOT EXISTS idx_agent_memory_files_profile
  ON agent_memory_files (profile_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS agent_dream_runs (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  profile_id UUID NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
  status TEXT NOT NULL,
  trigger TEXT NOT NULL DEFAULT 'auto',
  summary TEXT NOT NULL DEFAULT '',
  files_changed TEXT[] NOT NULL DEFAULT '{}',
  sources_scanned INT NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '',
  started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  finished_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_agent_dream_runs_profile
  ON agent_dream_runs (profile_id, started_at DESC);
