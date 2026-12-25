-- Promote all existing project-owned workspace Spaces (kind = 'project') into
-- standalone Spaces, preserve project sharing grants on them, link each promoted
-- Space to its Project via project_spaces, and clear deprecated projects.space_id.

INSERT INTO space_access (space_id, user_id, level)
SELECT p.space_id, pa.user_id, pa.level
FROM projects p
JOIN spaces s ON s.id = p.space_id AND s.kind = 'project'
JOIN project_access pa ON pa.project_id = p.id AND pa.user_id IS NOT NULL
WHERE p.space_id IS NOT NULL
  AND pa.user_id <> s.owner_user_id
ON CONFLICT (space_id, user_id) WHERE user_id IS NOT NULL
DO UPDATE SET level = CASE
    WHEN space_access.level = 'edit' OR EXCLUDED.level = 'edit' THEN 'edit'
    ELSE 'read'
END;

INSERT INTO space_access (space_id, team_id, level)
SELECT p.space_id, pa.team_id, pa.level
FROM projects p
JOIN spaces s ON s.id = p.space_id AND s.kind = 'project'
JOIN project_access pa ON pa.project_id = p.id AND pa.team_id IS NOT NULL
WHERE p.space_id IS NOT NULL
ON CONFLICT (space_id, team_id) WHERE team_id IS NOT NULL
DO UPDATE SET level = CASE
    WHEN space_access.level = 'edit' OR EXCLUDED.level = 'edit' THEN 'edit'
    ELSE 'read'
END;

UPDATE spaces s
SET visibility = 'org',
    updated_at = now()
FROM projects p
WHERE p.space_id = s.id
  AND s.kind = 'project'
  AND p.visibility = 'org';

INSERT INTO project_spaces (project_id, space_id, added_by_user_id)
SELECT p.id, p.space_id, p.user_id
FROM projects p
JOIN spaces s ON s.id = p.space_id AND s.kind = 'project'
WHERE p.space_id IS NOT NULL
ON CONFLICT (project_id, space_id) DO NOTHING;

UPDATE spaces
SET kind = 'standalone',
    updated_at = now()
WHERE kind = 'project';

UPDATE projects
SET space_id = NULL
WHERE space_id IS NOT NULL;

COMMENT ON COLUMN projects.space_id IS 'Deprecated: projects link to standalone spaces via project_spaces.';
