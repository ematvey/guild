-- Coalesced pending wakeup flag and optional trigger note for busy Task Swarm members.

ALTER TABLE task_swarm_members
    ADD COLUMN IF NOT EXISTS pending_wakeup boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS pending_wakeup_note text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS last_consumed_message_at timestamptz;
