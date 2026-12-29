CREATE TABLE IF NOT EXISTS chat_external_sessions (
    chat_id UUID PRIMARY KEY REFERENCES chats(id) ON DELETE CASCADE,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    machine_id TEXT NOT NULL,
    harness TEXT NOT NULL,
    external_session_id TEXT NOT NULL,
    model TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL DEFAULT '',
    thought_level TEXT NOT NULL DEFAULT '',
    options_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_chat_external_sessions_org_machine
    ON chat_external_sessions (org_id, machine_id);
