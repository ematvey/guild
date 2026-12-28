-- Channel Task Boards: shared task queue with atomic claim semantics,
-- subtask and blocker links, message promotion, and linked execution Threads.

CREATE TABLE IF NOT EXISTS channel_tasks (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    channel_id uuid NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    title text NOT NULL,
    description text NOT NULL DEFAULT '',
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'in_progress', 'blocked', 'needs_review', 'done')),
    assignee_type text CHECK (assignee_type IN ('member', 'profile')),
    assignee_id uuid,
    assignee_label text NOT NULL DEFAULT '',
    claimed_by_type text CHECK (claimed_by_type IN ('member', 'profile')),
    claimed_by_id uuid,
    claimed_by_label text NOT NULL DEFAULT '',
    claim_version bigint NOT NULL DEFAULT 0,
    parent_task_id uuid REFERENCES channel_tasks(id) ON DELETE SET NULL,
    blocked_by_task_id uuid REFERENCES channel_tasks(id) ON DELETE SET NULL,
    source_message_id uuid REFERENCES channel_messages(id) ON DELETE SET NULL,
    chat_id uuid REFERENCES chats(id) ON DELETE SET NULL,
    position double precision NOT NULL DEFAULT 0,
    created_by_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
    created_by_label text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);

CREATE INDEX IF NOT EXISTS idx_channel_tasks_channel_status
    ON channel_tasks (channel_id, status, position, created_at)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_channel_tasks_parent
    ON channel_tasks (parent_task_id)
    WHERE parent_task_id IS NOT NULL AND deleted_at IS NULL;
