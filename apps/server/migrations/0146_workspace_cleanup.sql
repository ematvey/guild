-- Cleanup outlives the purged Agent and retries from the shared workspace root.
CREATE TABLE agent_workspace_cleanup (
    agent_id UUID PRIMARY KEY,
    org_id UUID NOT NULL,
    retry_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX agent_workspace_cleanup_due ON agent_workspace_cleanup(retry_at);
