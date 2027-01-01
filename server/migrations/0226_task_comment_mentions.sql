CREATE TABLE task_comment_mentions (
    comment_id uuid NOT NULL REFERENCES channel_task_comments(id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    read_at timestamptz,
    PRIMARY KEY (comment_id, user_id)
);
CREATE INDEX task_comment_mentions_unread ON task_comment_mentions(user_id) WHERE read_at IS NULL;
