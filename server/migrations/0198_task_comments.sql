-- Task Activity & Comments timeline for First-Class Tasks.

CREATE TABLE IF NOT EXISTS channel_task_comments (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    task_id uuid NOT NULL REFERENCES channel_tasks(id) ON DELETE CASCADE,
    kind text NOT NULL DEFAULT 'comment' CHECK (kind IN ('comment', 'event')),
    author_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
    author_profile_id uuid REFERENCES profiles(id) ON DELETE SET NULL,
    author_label text NOT NULL DEFAULT '',
    author_avatar_url text,
    body text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_channel_task_comments_task_created
    ON channel_task_comments (task_id, created_at ASC, id ASC);
