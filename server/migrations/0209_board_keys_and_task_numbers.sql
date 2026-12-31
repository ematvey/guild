-- Jira-style org-unique Board Codes (RES, FAC, ENG, ...) on channels and projects,
-- plus serial per-board Task Keys (RES-1, RES-2, FAC-1, ...) on channel_tasks.

ALTER TABLE channels
    ADD COLUMN IF NOT EXISTS board_key text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS next_task_number integer NOT NULL DEFAULT 0;

ALTER TABLE projects
    ADD COLUMN IF NOT EXISTS board_key text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS next_task_number integer NOT NULL DEFAULT 0;

CREATE UNIQUE INDEX IF NOT EXISTS idx_channels_org_board_key
    ON channels (org_id, board_key)
    WHERE board_key <> '';

CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_org_board_key
    ON projects (org_id, board_key)
    WHERE board_key <> '';

ALTER TABLE channel_tasks
    ADD COLUMN IF NOT EXISTS task_number integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS task_key text NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_channel_tasks_org_task_key
    ON channel_tasks (org_id, task_key)
    WHERE task_key <> '';

DO $$
DECLARE
    rec RECORD;
    cleaned text;
    base_key text;
    candidate text;
    suffix integer;
    taken boolean;
BEGIN
    -- 1. Backfill channels.board_key ordered by created_at ASC, id ASC.
    FOR rec IN
        SELECT id, org_id, name
        FROM channels
        WHERE board_key = ''
        ORDER BY created_at ASC, id ASC
    LOOP
        cleaned := UPPER(regexp_replace(COALESCE(rec.name, ''), '[^A-Za-z0-9]', '', 'g'));
        base_key := substr(cleaned, 1, 3);
        IF length(base_key) = 0 THEN
            base_key := 'TSK';
        ELSIF length(base_key) = 1 THEN
            base_key := rpad(base_key, 3, 'X');
        END IF;

        candidate := base_key;
        suffix := 2;
        LOOP
            SELECT (
                EXISTS (SELECT 1 FROM channels WHERE org_id = rec.org_id AND board_key = candidate)
                OR EXISTS (SELECT 1 FROM projects WHERE org_id = rec.org_id AND board_key = candidate)
            ) INTO taken;
            EXIT WHEN NOT taken;
            candidate := substr(base_key, 1, 5) || suffix::text;
            suffix := suffix + 1;
        END LOOP;

        UPDATE channels SET board_key = candidate WHERE id = rec.id;
    END LOOP;

    -- 2. Backfill projects.board_key ordered by created_at ASC, id ASC.
    FOR rec IN
        SELECT id, org_id, name
        FROM projects
        WHERE board_key = ''
        ORDER BY created_at ASC, id ASC
    LOOP
        cleaned := UPPER(regexp_replace(COALESCE(rec.name, ''), '[^A-Za-z0-9]', '', 'g'));
        base_key := substr(cleaned, 1, 3);
        IF length(base_key) = 0 THEN
            base_key := 'TSK';
        ELSIF length(base_key) = 1 THEN
            base_key := rpad(base_key, 3, 'X');
        END IF;

        candidate := base_key;
        suffix := 2;
        LOOP
            SELECT (
                EXISTS (SELECT 1 FROM channels WHERE org_id = rec.org_id AND board_key = candidate)
                OR EXISTS (SELECT 1 FROM projects WHERE org_id = rec.org_id AND board_key = candidate)
            ) INTO taken;
            EXIT WHEN NOT taken;
            candidate := substr(base_key, 1, 5) || suffix::text;
            suffix := suffix + 1;
        END LOOP;

        UPDATE projects SET board_key = candidate WHERE id = rec.id;
    END LOOP;

    -- 3. Backfill channel_tasks.task_number and channel_tasks.task_key.
    WITH existing_max AS (
        SELECT
            org_id,
            COALESCE(channel_id, project_id) AS scope_id,
            COALESCE(MAX(task_number), 0) AS max_num
        FROM channel_tasks
        WHERE task_number > 0
        GROUP BY org_id, COALESCE(channel_id, project_id)
    ),
    numbered AS (
        SELECT
            t.id,
            COALESCE(em.max_num, 0) + row_number() OVER (
                PARTITION BY t.org_id, COALESCE(t.channel_id, t.project_id)
                ORDER BY t.created_at ASC, t.id ASC
            ) AS seq_num,
            COALESCE(
                NULLIF(c.board_key, ''),
                NULLIF(p.board_key, ''),
                'TASK'
            ) AS prefix
        FROM channel_tasks t
        LEFT JOIN channels c ON c.id = t.channel_id
        LEFT JOIN projects p ON p.id = t.project_id
        LEFT JOIN existing_max em
            ON em.org_id = t.org_id
           AND em.scope_id IS NOT DISTINCT FROM COALESCE(t.channel_id, t.project_id)
        WHERE t.task_number = 0
    )
    UPDATE channel_tasks t
    SET task_number = n.seq_num,
        task_key = n.prefix || '-' || n.seq_num::text
    FROM numbered n
    WHERE t.id = n.id;

    -- 4. Sync channels.next_task_number and projects.next_task_number.
    UPDATE channels c
    SET next_task_number = GREATEST(
        c.next_task_number,
        COALESCE((SELECT MAX(t.task_number) FROM channel_tasks t WHERE t.channel_id = c.id), 0)
    );

    UPDATE projects p
    SET next_task_number = GREATEST(
        p.next_task_number,
        COALESCE((SELECT MAX(t.task_number) FROM channel_tasks t WHERE t.channel_id IS NULL AND t.project_id = p.id), 0)
    );
END $$;
