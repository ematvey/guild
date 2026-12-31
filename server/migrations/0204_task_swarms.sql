-- Design A Task Swarms: compact Swarm Roster inside a Task + threaded replies
-- and peer-to-peer agent DMs on the Task Message Board.

ALTER TABLE channel_tasks
    ADD COLUMN IF NOT EXISTS swarm_paused boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS swarm_max_turns integer NOT NULL DEFAULT 40;

CREATE TABLE IF NOT EXISTS task_swarm_members (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    task_id uuid NOT NULL REFERENCES channel_tasks(id) ON DELETE CASCADE,
    profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    handle text NOT NULL,
    role text NOT NULL DEFAULT 'worker' CHECK (role IN ('lead', 'worker')),
    status text NOT NULL DEFAULT 'idle' CHECK (status IN ('idle', 'working', 'paused', 'done', 'failed')),
    chat_id uuid REFERENCES chats(id) ON DELETE SET NULL,
    brief text NOT NULL DEFAULT '',
    model_override text NOT NULL DEFAULT '',
    machine_id text NOT NULL DEFAULT '',
    harness text NOT NULL DEFAULT '',
    turn_count integer NOT NULL DEFAULT 0,
    last_activity_at timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (task_id, handle)
);

CREATE INDEX IF NOT EXISTS idx_task_swarm_members_task
    ON task_swarm_members (task_id, created_at ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_task_swarm_members_chat
    ON task_swarm_members (chat_id)
    WHERE chat_id IS NOT NULL;

ALTER TABLE channel_task_comments
    ADD COLUMN IF NOT EXISTS parent_comment_id uuid REFERENCES channel_task_comments(id) ON DELETE CASCADE,
    ADD COLUMN IF NOT EXISTS sender_member_id uuid REFERENCES task_swarm_members(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS recipient_member_id uuid REFERENCES task_swarm_members(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS sender_handle text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS recipient_handle text NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_channel_task_comments_parent
    ON channel_task_comments (task_id, parent_comment_id)
    WHERE parent_comment_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_channel_task_comments_dm
    ON channel_task_comments (task_id, recipient_member_id)
    WHERE recipient_member_id IS NOT NULL;
