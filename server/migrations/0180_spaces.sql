-- Spaces, hierarchical folders, versioned documents, per-author unpublished drafts,
-- inline assets, cross-page link graph, hybrid RAG chunks (FTS + optional pgvector + pg_trgm),
-- org-level Space settings, Access grants, Profile default Spaces, and Project cloud workspaces.

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector')
       AND EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'vector') THEN
        BEGIN
            CREATE EXTENSION IF NOT EXISTS vector;
        EXCEPTION
            WHEN insufficient_privilege THEN
                NULL;
        END;
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS spaces (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    owner_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    visibility TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'org')),
    kind TEXT NOT NULL DEFAULT 'standalone' CHECK (kind IN ('standalone', 'project')),
    auto_search BOOLEAN NOT NULL DEFAULT true,
    agent_writable BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS spaces_org_updated_idx
    ON spaces (org_id, updated_at DESC);

CREATE INDEX IF NOT EXISTS spaces_org_kind_updated_idx
    ON spaces (org_id, kind, updated_at DESC);

CREATE TABLE IF NOT EXISTS space_access (
    space_id UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE CASCADE,
    team_id UUID REFERENCES teams(id) ON DELETE CASCADE,
    level TEXT NOT NULL CHECK (level IN ('read', 'edit')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((user_id IS NULL) <> (team_id IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS space_access_user_idx
    ON space_access (space_id, user_id)
    WHERE user_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS space_access_team_idx
    ON space_access (space_id, team_id)
    WHERE team_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS space_folders (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    space_id UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    parent_id UUID REFERENCES space_folders(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    sort_order INT NOT NULL DEFAULT 0,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS space_folders_space_parent_name_uniq
    ON space_folders (space_id, COALESCE(parent_id, '00000000-0000-0000-0000-000000000000'::uuid), lower(name));

CREATE INDEX IF NOT EXISTS idx_space_folders_sort
    ON space_folders (space_id, parent_id, sort_order, id);

CREATE TABLE IF NOT EXISTS space_documents (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    space_id UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    folder_id UUID REFERENCES space_folders(id) ON DELETE SET NULL,
    title TEXT NOT NULL,
    filename TEXT NOT NULL,
    content_type TEXT NOT NULL,
    file_ext TEXT NOT NULL DEFAULT '',
    is_markdown BOOLEAN NOT NULL DEFAULT false,
    current_version_id UUID,
    current_version_num INTEGER NOT NULL DEFAULT 1,
    size_bytes BIGINT NOT NULL DEFAULT 0,
    sha256 TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'converting', 'embedding', 'ready', 'failed')),
    status_message TEXT NOT NULL DEFAULT '',
    chunk_count INTEGER NOT NULL DEFAULT 0,
    page_count INTEGER NOT NULL DEFAULT 0,
    embedding_model TEXT NOT NULL DEFAULT '',
    embedding_dims INTEGER NOT NULL DEFAULT 0,
    sort_order INT NOT NULL DEFAULT 0,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    updated_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS space_documents_space_folder_filename_idx
    ON space_documents (space_id, folder_id, lower(filename));

CREATE INDEX IF NOT EXISTS space_documents_org_status_idx
    ON space_documents (org_id, status);

CREATE INDEX IF NOT EXISTS idx_space_documents_sort
    ON space_documents (space_id, folder_id, sort_order, id);

CREATE TABLE IF NOT EXISTS space_document_versions (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    space_id UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    document_id UUID NOT NULL REFERENCES space_documents(id) ON DELETE CASCADE,
    version_num INTEGER NOT NULL,
    filename TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size_bytes BIGINT NOT NULL,
    sha256 TEXT NOT NULL,
    original_s3_key TEXT NOT NULL,
    markdown_s3_key TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (document_id, version_num)
);

CREATE TABLE IF NOT EXISTS space_document_drafts (
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    space_id UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    document_id UUID NOT NULL REFERENCES space_documents(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL DEFAULT '',
    base_version_num INT NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (document_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_space_document_drafts_space_user
    ON space_document_drafts (org_id, space_id, user_id);

CREATE TABLE IF NOT EXISTS space_chunks (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    space_id UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    document_id UUID NOT NULL REFERENCES space_documents(id) ON DELETE CASCADE,
    version_id UUID NOT NULL REFERENCES space_document_versions(id) ON DELETE CASCADE,
    chunk_index INTEGER NOT NULL,
    parent_index INTEGER NOT NULL DEFAULT -1,
    parent_content TEXT NOT NULL DEFAULT '',
    context_prefix TEXT NOT NULL DEFAULT '',
    bboxes JSONB NOT NULL DEFAULT '[]'::jsonb,
    heading_path TEXT NOT NULL DEFAULT '',
    page_number INTEGER NOT NULL DEFAULT 0,
    char_start INTEGER NOT NULL DEFAULT 0,
    char_end INTEGER NOT NULL DEFAULT 0,
    token_count INTEGER NOT NULL DEFAULT 0,
    content TEXT NOT NULL,
    search_tsv TSVECTOR,
    embedding_model TEXT NOT NULL DEFAULT '',
    embedding_dims INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (version_id, chunk_index)
);

CREATE INDEX IF NOT EXISTS space_chunks_search_tsv_idx
    ON space_chunks USING GIN (search_tsv);

CREATE INDEX IF NOT EXISTS space_chunks_org_space_idx
    ON space_chunks (org_id, space_id);

CREATE INDEX IF NOT EXISTS space_chunks_doc_ver_chunk_idx
    ON space_chunks (document_id, version_id, chunk_index);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector') THEN
        ALTER TABLE space_chunks ADD COLUMN IF NOT EXISTS embedding vector;
    END IF;
END $$;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'pg_trgm') THEN
        BEGIN
            CREATE EXTENSION IF NOT EXISTS pg_trgm;
        EXCEPTION WHEN insufficient_privilege THEN
            NULL;
        END;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm') THEN
        CREATE INDEX IF NOT EXISTS space_documents_title_trgm_idx
            ON space_documents USING GIN (title gin_trgm_ops);
        CREATE INDEX IF NOT EXISTS space_chunks_heading_trgm_idx
            ON space_chunks USING GIN (heading_path gin_trgm_ops);
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS space_assets (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    space_id UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    document_id UUID REFERENCES space_documents(id) ON DELETE SET NULL,
    filename TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size_bytes BIGINT NOT NULL,
    sha256 TEXT NOT NULL,
    s3_key TEXT NOT NULL,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS space_assets_space_idx
    ON space_assets (space_id, created_at DESC);

CREATE TABLE IF NOT EXISTS space_doc_links (
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    space_id UUID NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
    source_doc_id UUID NOT NULL REFERENCES space_documents(id) ON DELETE CASCADE,
    target_doc_id UUID NOT NULL REFERENCES space_documents(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (source_doc_id, target_doc_id)
);

CREATE INDEX IF NOT EXISTS space_doc_links_target_idx
    ON space_doc_links (target_doc_id);

CREATE TABLE IF NOT EXISTS org_space_settings (
    org_id UUID PRIMARY KEY REFERENCES orgs(id) ON DELETE CASCADE,
    creation_policy TEXT NOT NULL DEFAULT 'admins' CHECK (creation_policy IN ('admins', 'members')),
    embedding_model_route TEXT NOT NULL DEFAULT '',
    embedding_dimensions INTEGER NOT NULL DEFAULT 0,
    vision_model_route TEXT NOT NULL DEFAULT '',
    rerank_model_route TEXT NOT NULL DEFAULT '',
    context_model_route TEXT NOT NULL DEFAULT '',
    min_relevance_score DOUBLE PRECISION NOT NULL DEFAULT 0,
    ocr_mode TEXT NOT NULL DEFAULT 'auto' CHECK (ocr_mode IN ('auto', 'always', 'off')),
    caption_embedded_images BOOLEAN NOT NULL DEFAULT false,
    max_file_size_bytes BIGINT NOT NULL DEFAULT 52428800,
    storage_quota_bytes BIGINT NOT NULL DEFAULT 0,
    reindex_status TEXT NOT NULL DEFAULT 'idle' CHECK (reindex_status IN ('idle', 'running', 'failed')),
    reindex_total INTEGER NOT NULL DEFAULT 0,
    reindex_completed INTEGER NOT NULL DEFAULT 0,
    reindex_error TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS default_space_ids UUID[] NOT NULL DEFAULT '{}';

-- Projects: support cloud-only projects (empty folder/machine_id) and attach a 1:1 Space workspace.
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
