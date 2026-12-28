-- Generalize Channel Task Boards into First-Class org-wide Tasks that can
-- optionally link to a Channel, a Project, both, or neither (standalone).

ALTER TABLE channel_tasks ALTER COLUMN channel_id DROP NOT NULL;

ALTER TABLE channel_tasks
    ADD COLUMN IF NOT EXISTS project_id uuid REFERENCES projects(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_channel_tasks_project_status
    ON channel_tasks (project_id, status, position, created_at)
    WHERE project_id IS NOT NULL AND deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_channel_tasks_org_status
    ON channel_tasks (org_id, status, updated_at DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_channel_tasks_assignee
    ON channel_tasks (org_id, assignee_id)
    WHERE assignee_id IS NOT NULL AND deleted_at IS NULL;
