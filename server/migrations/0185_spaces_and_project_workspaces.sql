-- Unify Libraries into Spaces (standalone org/shared knowledge spaces + project-owned workspaces)
-- and allow Projects to be cloud-native (empty machine_id/folder) with a linked Space workspace.

-- 1. Rename tables (zero data loss; preserves all rows, FKs, and constraints).
ALTER TABLE libraries RENAME TO spaces;
ALTER TABLE library_access RENAME TO space_access;
ALTER TABLE library_folders RENAME TO space_folders;
ALTER TABLE library_documents RENAME TO space_documents;
ALTER TABLE library_document_versions RENAME TO space_document_versions;
ALTER TABLE library_document_drafts RENAME TO space_document_drafts;
ALTER TABLE library_chunks RENAME TO space_chunks;
ALTER TABLE library_assets RENAME TO space_assets;
ALTER TABLE library_doc_links RENAME TO space_doc_links;
ALTER TABLE org_library_settings RENAME TO org_space_settings;

-- 2. Rename library_id -> space_id across all child tables.
ALTER TABLE space_access RENAME COLUMN library_id TO space_id;
ALTER TABLE space_folders RENAME COLUMN library_id TO space_id;
ALTER TABLE space_documents RENAME COLUMN library_id TO space_id;
ALTER TABLE space_document_versions RENAME COLUMN library_id TO space_id;
ALTER TABLE space_document_drafts RENAME COLUMN library_id TO space_id;
ALTER TABLE space_chunks RENAME COLUMN library_id TO space_id;
ALTER TABLE space_assets RENAME COLUMN library_id TO space_id;
ALTER TABLE space_doc_links RENAME COLUMN library_id TO space_id;

-- 3. Rename profile default_library_ids -> default_space_ids.
ALTER TABLE profiles RENAME COLUMN default_library_ids TO default_space_ids;

-- 4. Rename indexes cleanly so names match the renamed tables and columns.
ALTER INDEX IF EXISTS libraries_org_updated_idx RENAME TO spaces_org_updated_idx;
ALTER INDEX IF EXISTS library_access_user_idx RENAME TO space_access_user_idx;
ALTER INDEX IF EXISTS library_access_team_idx RENAME TO space_access_team_idx;
ALTER INDEX IF EXISTS library_folders_library_parent_name_uniq RENAME TO space_folders_space_parent_name_uniq;
ALTER INDEX IF EXISTS library_documents_library_folder_filename_idx RENAME TO space_documents_space_folder_filename_idx;
ALTER INDEX IF EXISTS library_documents_org_status_idx RENAME TO space_documents_org_status_idx;
ALTER INDEX IF EXISTS library_chunks_search_tsv_idx RENAME TO space_chunks_search_tsv_idx;
ALTER INDEX IF EXISTS library_chunks_org_library_idx RENAME TO space_chunks_org_space_idx;
ALTER INDEX IF EXISTS library_chunks_doc_ver_chunk_idx RENAME TO space_chunks_doc_ver_chunk_idx;
ALTER INDEX IF EXISTS library_documents_title_trgm_idx RENAME TO space_documents_title_trgm_idx;
ALTER INDEX IF EXISTS library_chunks_heading_trgm_idx RENAME TO space_chunks_heading_trgm_idx;
ALTER INDEX IF EXISTS library_assets_library_idx RENAME TO space_assets_space_idx;
ALTER INDEX IF EXISTS library_doc_links_target_idx RENAME TO space_doc_links_target_idx;
ALTER INDEX IF EXISTS idx_library_document_drafts_lib_user RENAME TO idx_space_document_drafts_space_user;
ALTER INDEX IF EXISTS idx_library_folders_sort RENAME TO idx_space_folders_sort;
ALTER INDEX IF EXISTS idx_library_documents_sort RENAME TO idx_space_documents_sort;

-- Rename any dynamically created pgvector HNSW indexes on space_chunks.
DO $$
DECLARE
    idx RECORD;
BEGIN
    FOR idx IN
        SELECT indexname
        FROM pg_indexes
        WHERE schemaname = current_schema()
          AND tablename = 'space_chunks'
          AND indexname LIKE 'library_chunks_embedding_hnsw_%'
    LOOP
        EXECUTE format(
            'ALTER INDEX %I RENAME TO %I',
            idx.indexname,
            replace(idx.indexname, 'library_chunks_', 'space_chunks_')
        );
    END LOOP;
END $$;

-- 5. Distinguish standalone Spaces from Project-owned workspace Spaces.
ALTER TABLE spaces
    ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'standalone'
    CHECK (kind IN ('standalone', 'project'));

CREATE INDEX IF NOT EXISTS spaces_org_kind_updated_idx
    ON spaces (org_id, kind, updated_at DESC);

-- 6. Projects: allow cloud-only projects (empty folder/machine_id) and attach a 1:1 Space workspace.
ALTER TABLE projects ALTER COLUMN folder SET DEFAULT '';
ALTER TABLE projects ALTER COLUMN machine_id SET DEFAULT '';

ALTER TABLE projects
    ADD COLUMN IF NOT EXISTS space_id UUID REFERENCES spaces(id) ON DELETE SET NULL;

CREATE UNIQUE INDEX IF NOT EXISTS projects_space_id_uniq
    ON projects (space_id)
    WHERE space_id IS NOT NULL;

DROP INDEX IF EXISTS projects_live_machine_folder_uniq;

CREATE UNIQUE INDEX IF NOT EXISTS projects_live_machine_folder_uniq
    ON projects (machine_id, lower(rtrim(folder, '\/')))
    WHERE archived_at IS NULL AND machine_id <> '' AND folder <> '';
