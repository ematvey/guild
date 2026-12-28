-- Channel agent attribution (author_profile_id) and per-user @mention tracking.

ALTER TABLE channel_messages
    ADD COLUMN IF NOT EXISTS author_profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL;

CREATE TABLE IF NOT EXISTS channel_mentions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    channel_id UUID NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    message_id UUID NOT NULL REFERENCES channel_messages(id) ON DELETE CASCADE,
    mentioned_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    read_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_channel_mentions_user_unread
    ON channel_mentions (mentioned_user_id, read_at)
    WHERE read_at IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_channel_mentions_msg_user
    ON channel_mentions (message_id, mentioned_user_id);
