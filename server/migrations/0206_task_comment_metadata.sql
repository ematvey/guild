-- Structured metadata for task activity events (e.g. task_created / task_updated snapshots).

ALTER TABLE channel_task_comments
    ADD COLUMN IF NOT EXISTS metadata jsonb NOT NULL DEFAULT '{}'::jsonb;
