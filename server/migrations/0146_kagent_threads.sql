-- Guild retains the Thread and its product commands. kagent owns the
-- conversation, task history, and execution state behind these links.
ALTER TABLE chats
  ADD COLUMN kagent_agent text,
  ADD COLUMN kagent_session_id text,
  ADD CONSTRAINT chats_kagent_session_agent
    CHECK (kagent_session_id IS NULL OR kagent_agent IS NOT NULL);

CREATE UNIQUE INDEX chats_kagent_session_id
  ON chats(kagent_session_id) WHERE kagent_session_id IS NOT NULL;

ALTER TABLE turn_commands ADD COLUMN kagent_task_id text;

CREATE UNIQUE INDEX turn_commands_kagent_task_id
  ON turn_commands(kagent_task_id) WHERE kagent_task_id IS NOT NULL;

CREATE UNIQUE INDEX turn_commands_kagent_active_thread
  ON turn_commands(chat_id) WHERE status = 'running' AND invocation_id LIKE 'kagent:%';
