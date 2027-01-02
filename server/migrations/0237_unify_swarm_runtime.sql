-- Unify direct and task-assigned swarms onto swarm_instances, swarm_peers,
-- swarm_posts, and swarm_files, and retire the duplicate task-only swarm tables
-- and swarm_delegations sub-assignment protocol.

ALTER TABLE swarm_instances
    ADD COLUMN IF NOT EXISTS org_id uuid REFERENCES orgs(id) ON DELETE CASCADE,
    ADD COLUMN IF NOT EXISTS paused boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS updated_at timestamptz NOT NULL DEFAULT now();

ALTER TABLE swarm_instances ALTER COLUMN swarm_id DROP NOT NULL;

UPDATE swarm_instances i
SET org_id = s.org_id
FROM agent_swarms s
WHERE i.org_id IS NULL AND i.swarm_id = s.id;

UPDATE swarm_instances i
SET org_id = t.org_id
FROM channel_tasks t
WHERE i.org_id IS NULL AND i.task_id = t.id;

UPDATE swarm_instances i
SET org_id = tm.org_id
FROM teams tm
WHERE i.org_id IS NULL AND i.team_id = tm.id;

DELETE FROM swarm_instances WHERE org_id IS NULL;

ALTER TABLE swarm_instances ALTER COLUMN org_id SET NOT NULL;

CREATE INDEX IF NOT EXISTS idx_swarm_instances_org_active
    ON swarm_instances (org_id, created_at DESC)
    WHERE ended_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_swarm_instances_task
    ON swarm_instances (task_id)
    WHERE task_id IS NOT NULL;

ALTER TABLE swarm_peers
    ADD COLUMN IF NOT EXISTS id uuid NOT NULL DEFAULT gen_random_uuid(),
    ADD COLUMN IF NOT EXISTS status text NOT NULL DEFAULT 'idle',
    ADD COLUMN IF NOT EXISTS brief text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS model_override text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS machine_id text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS harness text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS current_focus text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS pending_note text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS pending_is_admin boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS active_caller_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS active_caller_is_admin boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS admission_pending boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS created_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN IF NOT EXISTS updated_at timestamptz NOT NULL DEFAULT now();

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'swarm_peers_status_check'
    ) THEN
        ALTER TABLE swarm_peers
            ADD CONSTRAINT swarm_peers_status_check
            CHECK (status IN ('idle', 'working', 'paused', 'done', 'failed'));
    END IF;
END $$;

UPDATE swarm_peers
SET status = CASE
    WHEN running THEN 'working'
    WHEN last_failed THEN 'failed'
    ELSE status
END
WHERE status = 'idle' AND (running OR last_failed);

CREATE UNIQUE INDEX IF NOT EXISTS idx_swarm_peers_id
    ON swarm_peers (id);

CREATE INDEX IF NOT EXISTS idx_swarm_peers_chat
    ON swarm_peers (chat_id)
    WHERE chat_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_swarm_peers_active_recency
    ON swarm_peers (instance_id, status, last_activity_at DESC NULLS LAST, created_at DESC);

ALTER TABLE swarm_posts
    ADD COLUMN IF NOT EXISTS author_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS author_profile_id uuid REFERENCES profiles(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS sender_handle text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS recipient_handle text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS human_reply boolean NOT NULL DEFAULT false;

UPDATE swarm_posts p
SET sender_handle = sp.handle,
    author_profile_id = COALESCE(p.author_profile_id, sp.profile_id)
FROM swarm_peers sp
WHERE sp.instance_id = p.instance_id
  AND p.sender_handle = ''
  AND p.author = '@' || sp.handle;

CREATE INDEX IF NOT EXISTS idx_swarm_posts_dm
    ON swarm_posts (instance_id, recipient_handle, id)
    WHERE recipient_handle <> '';

CREATE OR REPLACE FUNCTION sync_assigned_swarm() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP <> 'INSERT' AND OLD.swarm_instance_id IS NOT NULL AND
       (TG_OP = 'DELETE' OR NEW.deleted_at IS NOT NULL OR OLD.swarm_instance_id IS DISTINCT FROM NEW.swarm_instance_id) THEN
        DELETE FROM swarm_instances WHERE id = OLD.swarm_instance_id AND assigned;
    END IF;
    IF TG_OP <> 'DELETE' AND NEW.swarm_instance_id IS NOT NULL AND NEW.deleted_at IS NULL THEN
        INSERT INTO swarm_instances(id, org_id, swarm_id, team_id, slug, instructions, machine_pool, task_id, assigned)
        SELECT NEW.swarm_instance_id, NEW.org_id, s.id, s.team_id, COALESCE(NEW.swarm_instance_slug, ''), s.instructions, s.machine_pool, NEW.id, true
        FROM agent_swarms s
        WHERE s.id = NEW.assignee_id AND s.org_id = NEW.org_id
        ON CONFLICT (id) DO NOTHING;
    END IF;
    RETURN NULL;
END $$;

DO $$
DECLARE
    has_swarm_work boolean;
    has_swarm_paused boolean;
    has_swarm_message boolean;
BEGIN
    IF to_regclass('public.task_swarm_members') IS NOT NULL THEN
        has_swarm_work := (to_regclass('public.swarm_work') IS NOT NULL);
        SELECT EXISTS (
            SELECT 1 FROM information_schema.columns
            WHERE table_schema = 'public' AND table_name = 'channel_tasks' AND column_name = 'swarm_paused'
        ) INTO has_swarm_paused;
        SELECT EXISTS (
            SELECT 1 FROM information_schema.columns
            WHERE table_schema = 'public' AND table_name = 'channel_task_comments' AND column_name = 'swarm_message'
        ) INTO has_swarm_message;

        -- Ensure tasks with existing swarm rosters have an assigned swarm_instances row.
        UPDATE channel_tasks t
        SET swarm_instance_id = gen_random_uuid()
        WHERE t.swarm_instance_id IS NULL
          AND t.deleted_at IS NULL
          AND EXISTS (
              SELECT 1 FROM task_swarm_members m WHERE m.task_id = t.id
              OFFSET 1
          );

        INSERT INTO swarm_instances(id, org_id, swarm_id, team_id, slug, instructions, machine_pool, task_id, assigned, paused)
        SELECT t.swarm_instance_id,
               t.org_id,
               CASE WHEN t.assignee_type = 'swarm' THEN s.id ELSE NULL END,
               CASE WHEN t.assignee_type = 'swarm' THEN s.team_id ELSE NULL END,
               COALESCE(NULLIF(t.swarm_instance_slug, ''), COALESCE(NULLIF(t.task_key, ''), 'swarm')),
               COALESCE(s.instructions, ''),
               COALESCE(s.machine_pool, ''),
               t.id,
               true,
               false
        FROM channel_tasks t
        LEFT JOIN agent_swarms s ON t.assignee_type = 'swarm' AND s.id = t.assignee_id AND s.org_id = t.org_id
        WHERE t.swarm_instance_id IS NOT NULL
          AND t.deleted_at IS NULL
        ON CONFLICT (id) DO NOTHING;

        IF has_swarm_paused THEN
            EXECUTE $sql$
                UPDATE swarm_instances i
                SET paused = COALESCE(t.swarm_paused, false)
                FROM channel_tasks t
                WHERE i.id = t.swarm_instance_id AND i.assigned
            $sql$;
        END IF;

        -- Migrate task_swarm_members into swarm_peers.
        IF has_swarm_work THEN
            EXECUTE $sql$
                INSERT INTO swarm_peers (
                    id, instance_id, handle, profile_id, chat_id,
                    status, running, last_failed,
                    brief, model_override, machine_id, harness,
                    turn_count, turn_started_at, last_activity_at, status_reason, current_focus,
                    pending_by, pending_note, pending_is_admin,
                    active_caller_user_id, active_caller_is_admin, admission_pending,
                    created_at, updated_at
                )
                SELECT
                    m.id, t.swarm_instance_id, m.handle, m.profile_id, m.chat_id,
                    m.status, (m.status = 'working'), (m.status = 'failed'),
                    COALESCE(m.brief, ''), COALESCE(m.model_override, ''), COALESCE(m.machine_id, ''), COALESCE(m.harness, ''),
                    m.turn_count, m.turn_started_at, m.last_activity_at, COALESCE(m.status_reason, ''),
                    COALESCE((SELECT w.title FROM swarm_work w WHERE w.owner_id = m.id AND w.result IS NULL ORDER BY w.updated_at DESC LIMIT 1), ''),
                    CASE WHEN m.pending_wakeup THEN COALESCE(m.pending_wakeup_caller_user_id, m.active_caller_user_id) ELSE NULL END,
                    CASE WHEN m.pending_wakeup THEN COALESCE(m.pending_wakeup_note, '') ELSE '' END,
                    CASE WHEN m.pending_wakeup THEN COALESCE(m.pending_wakeup_caller_is_admin, false) ELSE false END,
                    m.active_caller_user_id, COALESCE(m.active_caller_is_admin, false), COALESCE(m.admission_pending, false),
                    m.created_at, m.updated_at
                FROM task_swarm_members m
                JOIN channel_tasks t ON t.id = m.task_id AND t.org_id = m.org_id
                JOIN swarm_instances i ON i.id = t.swarm_instance_id
                WHERE t.swarm_instance_id IS NOT NULL AND t.deleted_at IS NULL
                ON CONFLICT (instance_id, handle) DO UPDATE SET
                    chat_id = COALESCE(EXCLUDED.chat_id, swarm_peers.chat_id),
                    status = EXCLUDED.status,
                    running = EXCLUDED.running,
                    last_failed = EXCLUDED.last_failed,
                    brief = EXCLUDED.brief,
                    model_override = EXCLUDED.model_override,
                    machine_id = EXCLUDED.machine_id,
                    harness = EXCLUDED.harness,
                    turn_count = GREATEST(swarm_peers.turn_count, EXCLUDED.turn_count),
                    turn_started_at = EXCLUDED.turn_started_at,
                    last_activity_at = GREATEST(COALESCE(swarm_peers.last_activity_at, to_timestamp(0)), COALESCE(EXCLUDED.last_activity_at, to_timestamp(0))),
                    status_reason = EXCLUDED.status_reason,
                    current_focus = EXCLUDED.current_focus,
                    updated_at = now()
            $sql$;
        ELSE
            EXECUTE $sql$
                INSERT INTO swarm_peers (
                    id, instance_id, handle, profile_id, chat_id,
                    status, running, last_failed,
                    brief, model_override, machine_id, harness,
                    turn_count, turn_started_at, last_activity_at, status_reason,
                    pending_by, pending_note, pending_is_admin,
                    active_caller_user_id, active_caller_is_admin, admission_pending,
                    created_at, updated_at
                )
                SELECT
                    m.id, t.swarm_instance_id, m.handle, m.profile_id, m.chat_id,
                    m.status, (m.status = 'working'), (m.status = 'failed'),
                    COALESCE(m.brief, ''), COALESCE(m.model_override, ''), COALESCE(m.machine_id, ''), COALESCE(m.harness, ''),
                    m.turn_count, m.turn_started_at, m.last_activity_at, COALESCE(m.status_reason, ''),
                    CASE WHEN m.pending_wakeup THEN COALESCE(m.pending_wakeup_caller_user_id, m.active_caller_user_id) ELSE NULL END,
                    CASE WHEN m.pending_wakeup THEN COALESCE(m.pending_wakeup_note, '') ELSE '' END,
                    CASE WHEN m.pending_wakeup THEN COALESCE(m.pending_wakeup_caller_is_admin, false) ELSE false END,
                    m.active_caller_user_id, COALESCE(m.active_caller_is_admin, false), COALESCE(m.admission_pending, false),
                    m.created_at, m.updated_at
                FROM task_swarm_members m
                JOIN channel_tasks t ON t.id = m.task_id AND t.org_id = m.org_id
                JOIN swarm_instances i ON i.id = t.swarm_instance_id
                WHERE t.swarm_instance_id IS NOT NULL AND t.deleted_at IS NULL
                ON CONFLICT (instance_id, handle) DO UPDATE SET
                    chat_id = COALESCE(EXCLUDED.chat_id, swarm_peers.chat_id),
                    status = EXCLUDED.status,
                    running = EXCLUDED.running,
                    last_failed = EXCLUDED.last_failed,
                    turn_count = GREATEST(swarm_peers.turn_count, EXCLUDED.turn_count),
                    updated_at = now()
            $sql$;
        END IF;

        -- Migrate task-scoped swarm messages and peer DMs into swarm_posts.
        IF has_swarm_message THEN
            EXECUTE $sql$
                INSERT INTO swarm_posts (
                    instance_id, author, author_user_id, author_profile_id,
                    sender_handle, recipient_handle, addressed_handles, human_reply,
                    body, created_at
                )
                SELECT
                    t.swarm_instance_id,
                    CASE WHEN COALESCE(c.sender_handle, '') <> '' THEN '@' || c.sender_handle ELSE COALESCE(NULLIF(c.author_label, ''), 'Member') END,
                    c.author_user_id,
                    c.author_profile_id,
                    COALESCE(c.sender_handle, ''),
                    COALESCE(c.recipient_handle, ''),
                    CASE
                        WHEN c.metadata ? 'swarm_targets' AND jsonb_typeof(c.metadata->'swarm_targets') = 'object' THEN
                            COALESCE(ARRAY(SELECT value FROM jsonb_each_text(c.metadata->'swarm_targets') ORDER BY value), ARRAY[]::text[])
                        ELSE ARRAY[]::text[]
                    END,
                    (c.metadata ? 'swarm_targets' AND c.metadata->'swarm_targets' = '{}'::jsonb),
                    c.body,
                    c.created_at
                FROM channel_task_comments c
                JOIN channel_tasks t ON t.id = c.task_id AND t.org_id = c.org_id
                JOIN swarm_instances i ON i.id = t.swarm_instance_id
                WHERE (c.swarm_message = true OR c.recipient_member_id IS NOT NULL OR COALESCE(c.recipient_handle, '') <> '')
                  AND t.swarm_instance_id IS NOT NULL
                  AND t.deleted_at IS NULL
                ORDER BY c.created_at ASC, c.id ASC
            $sql$;

            EXECUTE $sql$
                UPDATE swarm_peers p
                SET consumed = COALESCE((SELECT MAX(id) FROM swarm_posts WHERE instance_id = p.instance_id AND topic = ''), 0)
                FROM swarm_instances i
                WHERE i.id = p.instance_id AND i.assigned AND p.consumed = 0
            $sql$;

            DELETE FROM channel_task_comments
            WHERE swarm_message = true OR recipient_member_id IS NOT NULL OR COALESCE(recipient_handle, '') <> '';
        END IF;
    END IF;
END $$;

-- Update thread_supervision to project unified swarm_peers ownership.
CREATE OR REPLACE VIEW thread_supervision AS
SELECT c.id AS chat_id,
       c.org_id,
       CASE WHEN sp.id IS NOT NULL THEN 'swarm'
            WHEN c.type = 'routine' THEN 'routine'
            WHEN c.type = 'subagent' OR c.subagent_run_id IS NOT NULL OR c.parent_chat_id IS NOT NULL OR sr.id IS NOT NULL THEN 'subagent'
            WHEN c.internal THEN 'profile'
            ELSE 'user' END AS owner_kind,
       COALESCE(sr.parent_chat_id, c.parent_chat_id) AS supervisor_chat_id,
       si.task_id,
       sp.id AS member_id
FROM chats c
LEFT JOIN LATERAL (
    SELECT id, instance_id FROM swarm_peers
    WHERE chat_id = c.id
    ORDER BY created_at DESC, id DESC LIMIT 1
) sp ON true
LEFT JOIN swarm_instances si ON si.id = sp.instance_id AND si.org_id = c.org_id
LEFT JOIN LATERAL (
    SELECT id, parent_chat_id FROM subagent_runs
    WHERE child_chat_id = c.id AND org_id = c.org_id
    ORDER BY created_at DESC, id DESC LIMIT 1
) sr ON true;

-- Retire legacy task-only swarm tables, views, triggers, and columns.
DROP VIEW IF EXISTS active_swarm_children;
DROP VIEW IF EXISTS swarm_work_snapshot;
DROP TABLE IF EXISTS swarm_delegations CASCADE;
DROP TABLE IF EXISTS swarm_steer_recipients CASCADE;
DROP TABLE IF EXISTS swarm_steers CASCADE;
DROP TABLE IF EXISTS swarm_work CASCADE;
DROP TABLE IF EXISTS swarm_artifact_disputes CASCADE;
DROP TABLE IF EXISTS swarm_artifact_versions CASCADE;
DROP TABLE IF EXISTS task_swarm_members CASCADE;
DROP FUNCTION IF EXISTS settle_worker_assignment();
DROP FUNCTION IF EXISTS remember_interrupted_assignment();
DROP FUNCTION IF EXISTS release_swarm_work_after_settlement();

ALTER TABLE channel_task_comments
    DROP COLUMN IF EXISTS sender_member_id,
    DROP COLUMN IF EXISTS recipient_member_id,
    DROP COLUMN IF EXISTS recipient_handle,
    DROP COLUMN IF EXISTS swarm_message;

ALTER TABLE channel_tasks
    DROP COLUMN IF EXISTS swarm_paused,
    DROP COLUMN IF EXISTS swarm_max_turns;
