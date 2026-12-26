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
