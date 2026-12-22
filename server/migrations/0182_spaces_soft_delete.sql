-- Soft-delete (Trash) columns and partial indexes for Spaces and Space documents.

ALTER TABLE spaces
    ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS deleted_by UUID REFERENCES users(id) ON DELETE SET NULL;

ALTER TABLE space_documents
    ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS deleted_by UUID REFERENCES users(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS spaces_org_deleted_idx
    ON spaces (org_id, deleted_at)
    WHERE deleted_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS space_documents_space_deleted_idx
    ON space_documents (space_id, deleted_at)
    WHERE deleted_at IS NOT NULL;
