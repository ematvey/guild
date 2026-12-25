-- Shared Projects: project descriptions, standing instructions, org visibility,
-- updated_at timestamp, and project_access sharing grants (matching space_access).

ALTER TABLE projects
    ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT '';

ALTER TABLE projects
    ADD COLUMN IF NOT EXISTS instructions TEXT NOT NULL DEFAULT '';

ALTER TABLE projects
    ADD COLUMN IF NOT EXISTS visibility TEXT NOT NULL DEFAULT 'private'
        CHECK (visibility IN ('private', 'org'));

ALTER TABLE projects
    ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();

CREATE TABLE IF NOT EXISTS project_access (
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE CASCADE,
    team_id UUID REFERENCES teams(id) ON DELETE CASCADE,
    level TEXT NOT NULL CHECK (level IN ('read', 'edit')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((user_id IS NULL) <> (team_id IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS project_access_user_idx
    ON project_access (project_id, user_id)
    WHERE user_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS project_access_team_idx
    ON project_access (project_id, team_id)
    WHERE team_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS project_access_user_lookup_idx
    ON project_access (user_id)
    WHERE user_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS project_access_team_lookup_idx
    ON project_access (team_id)
    WHERE team_id IS NOT NULL;
