-- Channel reply threads: optional parent_message_id referencing a top-level message in the same channel.

ALTER TABLE channel_messages
    ADD COLUMN IF NOT EXISTS parent_message_id UUID REFERENCES channel_messages(id) ON DELETE CASCADE;

CREATE INDEX IF NOT EXISTS idx_channel_messages_parent
    ON channel_messages (channel_id, parent_message_id, seq);
