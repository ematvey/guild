-- Pure APEC infinite-thread persistence, Unified Agent Profiles & Agent Graph,
-- DeepSeek 3-tier thread subscriptions, and Team Machine harness/GPU telemetry & alerts.

-- 1. Pure APEC immutable append-only compaction chunks on stable prefix.
CREATE TABLE IF NOT EXISTS thread_apec_chunks (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    chat_id UUID NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    chunk_index INT NOT NULL,
    start_seq BIGINT NOT NULL,
    end_seq BIGINT NOT NULL,
    summary TEXT NOT NULL,
    raw_tokens BIGINT NOT NULL DEFAULT 0,
    summary_tokens BIGINT NOT NULL DEFAULT 0,
    model TEXT NOT NULL DEFAULT '',
    archived_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (chat_id, chunk_index)
);

CREATE INDEX IF NOT EXISTS thread_apec_chunks_active_idx
    ON thread_apec_chunks (chat_id, chunk_index ASC)
    WHERE archived_at IS NULL;

CREATE INDEX IF NOT EXISTS thread_apec_chunks_archived_idx
    ON thread_apec_chunks (chat_id, chunk_index ASC)
    WHERE archived_at IS NOT NULL;

-- 2. Unified Agent Profiles: runtime binding, Model A/B session mode toggle,
-- Agent Graph (can_invoke), external harness config, and Space Curator target.
ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS runtime_kind TEXT NOT NULL DEFAULT 'guild'
        CHECK (runtime_kind IN ('guild', 'external_harness'));

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS session_mode TEXT NOT NULL DEFAULT 'per_task'
        CHECK (session_mode IN ('per_task', 'singleton'));

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS singleton_chat_id UUID REFERENCES chats(id) ON DELETE SET NULL;

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS can_invoke TEXT[] NOT NULL DEFAULT '{}';

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS external_harness TEXT NOT NULL DEFAULT '';

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS machine_pool TEXT NOT NULL DEFAULT '';

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS curator_space_id UUID REFERENCES spaces(id) ON DELETE SET NULL;

-- 3. DeepSeek 3-tier routing: external thread subscriptions (many-to-many).
CREATE TABLE IF NOT EXISTS thread_subscriptions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    source TEXT NOT NULL,
    external_id TEXT NOT NULL,
    chat_id UUID NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
    parent_chat_id UUID REFERENCES chats(id) ON DELETE SET NULL,
    wake_parent BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, source, external_id, chat_id)
);

CREATE INDEX IF NOT EXISTS thread_subscriptions_lookup_idx
    ON thread_subscriptions (org_id, source, external_id);

CREATE INDEX IF NOT EXISTS thread_subscriptions_chat_idx
    ON thread_subscriptions (chat_id);

-- 4. Team Machine GPU & external harness telemetry + edge-triggered channel alerts.
ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS alert_channel_id UUID REFERENCES channels(id) ON DELETE SET NULL;

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS telemetry_json JSONB NOT NULL DEFAULT '{}'::jsonb;

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS harness_status_json JSONB NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE machines
    ADD COLUMN IF NOT EXISTS telemetry_updated_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS machine_harness_alerts (
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    machine_id TEXT NOT NULL,
    harness TEXT NOT NULL,
    last_status TEXT NOT NULL DEFAULT 'healthy',
    last_message TEXT NOT NULL DEFAULT '',
    last_alerted_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, machine_id, harness)
);
