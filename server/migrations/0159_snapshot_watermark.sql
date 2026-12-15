-- Per-Thread monotonic snapshot watermark so queue-only and status-only state
-- changes advance thread_state.seq without altering thread_events.seq pagination.
ALTER TABLE chats
  ADD COLUMN IF NOT EXISTS state_seq BIGINT NOT NULL DEFAULT 0;
