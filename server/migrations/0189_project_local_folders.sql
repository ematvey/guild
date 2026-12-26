-- Per-Member local folder links on Projects.
-- A link attaches one approved machine root to a Project. The link is visible to
-- Project members, but only the root owner's Turns can act in the folder.
-- Dropping the legacy projects folder/machine binding and workspace Space columns.

CREATE TABLE IF NOT EXISTS project_machine_roots (
    project_id  UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    root_id     UUID NOT NULL REFERENCES machine_roots(id) ON DELETE CASCADE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (project_id, root_id)
);

CREATE INDEX IF NOT EXISTS project_machine_roots_root_idx
    ON project_machine_roots (root_id);

-- Backfill approved roots only for archived legacy Projects that migration 0185
-- intentionally skipped. A non-archived legacy Project without a root is a
-- revoked approval and must not be recreated.
INSERT INTO machine_roots (org_id, user_id, machine_id, label, folder)
SELECT p.org_id, p.user_id, p.machine_id, COALESCE(NULLIF(trim(p.name), ''), p.folder), p.folder
FROM projects p
JOIN machines m
  ON m.machine_id = p.machine_id
 AND m.org_id = p.org_id
 AND m.user_id = p.user_id
WHERE p.archived_at IS NOT NULL
  AND p.machine_id <> ''
  AND p.folder <> ''
ON CONFLICT (org_id, user_id, machine_id, folder) DO NOTHING;

-- Backfill: link each legacy Project folder binding to its approved root.
INSERT INTO project_machine_roots (project_id, root_id)
SELECT p.id, r.id
FROM projects p
JOIN machine_roots r
  ON r.org_id = p.org_id
 AND r.user_id = p.user_id
 AND r.machine_id = p.machine_id
 AND r.folder = p.folder
WHERE p.machine_id <> ''
  AND p.folder <> ''
ON CONFLICT (project_id, root_id) DO NOTHING;

DROP INDEX IF EXISTS projects_live_machine_folder_uniq;

ALTER TABLE projects DROP COLUMN IF EXISTS folder;
ALTER TABLE projects DROP COLUMN IF EXISTS machine_id;
ALTER TABLE projects DROP COLUMN IF EXISTS space_id;
