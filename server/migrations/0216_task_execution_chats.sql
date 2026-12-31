-- Preserve immutable task <-> execution-chat ACL bindings across swarm roster
-- resets and task chat rebindings so historical internal execution chats remain
-- governed by their task's channel/project/board ACL.
CREATE TABLE IF NOT EXISTS task_execution_chats (
    org_id     UUID NOT NULL,
    task_id    UUID NOT NULL REFERENCES channel_tasks(id) ON DELETE CASCADE,
    chat_id    UUID NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, chat_id)
);

CREATE INDEX IF NOT EXISTS idx_task_execution_chats_chat_id
    ON task_execution_chats (org_id, chat_id);

INSERT INTO task_execution_chats (org_id, task_id, chat_id)
SELECT org_id, id, chat_id
FROM channel_tasks
WHERE chat_id IS NOT NULL
ON CONFLICT (task_id, chat_id) DO NOTHING;

INSERT INTO task_execution_chats (org_id, task_id, chat_id)
SELECT org_id, task_id, chat_id
FROM task_swarm_members
WHERE chat_id IS NOT NULL
ON CONFLICT (task_id, chat_id) DO NOTHING;
