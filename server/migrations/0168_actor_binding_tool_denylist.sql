-- Guild v0.9: persist profile MCP tool_denylist on actor_bindings and subagent_runs
-- so Guild Gateway and internal MCP dispatch enforce denied tools server-side across
-- both top-level Threads and inherited child Subagents.

ALTER TABLE actor_bindings
  ADD COLUMN IF NOT EXISTS tool_denylist TEXT[] NOT NULL DEFAULT '{}';

ALTER TABLE subagent_runs
  ADD COLUMN IF NOT EXISTS tool_denylist TEXT[] NOT NULL DEFAULT '{}';
