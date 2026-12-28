-- Multiplayer Channels core tables: channels, channel_access sharing grants,
-- ordered channel_messages with idempotency keys, and per-member read markers.

CREATE TABLE IF NOT EXISTS channels (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    topic TEXT NOT NULL DEFAULT '',
    owner_user_id UUID NOT NULL REFERENCES users(id),
    visibility TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'org')),
    project_id UUID REFERENCES projects(id) ON DELETE SET NULL,
    archived BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS channels_org_name_uniq
    ON channels (org_id, lower(name))
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS channels_org_active_idx
    ON channels (org_id, lower(name))
    WHERE deleted_at IS NULL AND archived = false;

CREATE TABLE IF NOT EXISTS channel_access (
    channel_id UUID NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE CASCADE,
    team_id UUID REFERENCES teams(id) ON DELETE CASCADE,
    level TEXT NOT NULL CHECK (level IN ('read', 'edit')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((user_id IS NULL) <> (team_id IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS channel_access_user_idx
    ON channel_access (channel_id, user_id)
    WHERE user_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS channel_access_team_idx
    ON channel_access (channel_id, team_id)
    WHERE team_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS channel_access_user_lookup_idx
    ON channel_access (user_id)
    WHERE user_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS channel_access_team_lookup_idx
    ON channel_access (team_id)
    WHERE team_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS channel_messages (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    channel_id UUID NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    seq BIGINT NOT NULL,
    author_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    author_label TEXT NOT NULL,
    author_avatar_url TEXT,
    body TEXT NOT NULL,
    client_msg_id TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (channel_id, seq)
);

CREATE UNIQUE INDEX IF NOT EXISTS channel_messages_client_msg_uniq
    ON channel_messages (channel_id, client_msg_id)
    WHERE client_msg_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS channel_messages_channel_seq_desc_idx
    ON channel_messages (channel_id, seq DESC);

CREATE TABLE IF NOT EXISTS channel_read_markers (
    channel_id UUID NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    last_read_seq BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (channel_id, user_id)
);
