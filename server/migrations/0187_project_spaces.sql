-- Link Projects to 0..N standalone Spaces while preserving strict Space ACLs.
CREATE TABLE IF NOT EXISTS project_spaces (
    project_id       UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    space_id         UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    added_by_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (project_id, space_id)
);

CREATE INDEX IF NOT EXISTS project_spaces_space_idx
    ON project_spaces (space_id);
