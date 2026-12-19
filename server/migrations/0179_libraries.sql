-- Libraries, hierarchical folders, versioned documents, chunks (FTS + optional pgvector),
-- org-level library settings, sharing access grants, and profile default libraries.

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

CREATE TABLE IF NOT EXISTS libraries (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    owner_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    visibility TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'org')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS libraries_org_updated_idx
    ON libraries (org_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS library_access (
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE CASCADE,
    team_id UUID REFERENCES teams(id) ON DELETE CASCADE,
    level TEXT NOT NULL CHECK (level IN ('read', 'edit')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((user_id IS NULL) <> (team_id IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS library_access_user_idx
    ON library_access (library_id, user_id)
    WHERE user_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS library_access_team_idx
    ON library_access (library_id, team_id)
    WHERE team_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS library_folders (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    parent_id UUID REFERENCES library_folders(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS library_folders_library_parent_name_uniq
    ON library_folders (library_id, COALESCE(parent_id, '00000000-0000-0000-0000-000000000000'::uuid), lower(name));

CREATE TABLE IF NOT EXISTS library_documents (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    folder_id UUID REFERENCES library_folders(id) ON DELETE SET NULL,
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
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    updated_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS library_documents_library_folder_filename_idx
    ON library_documents (library_id, folder_id, lower(filename));

CREATE INDEX IF NOT EXISTS library_documents_org_status_idx
    ON library_documents (org_id, status);

CREATE TABLE IF NOT EXISTS library_document_versions (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    document_id UUID NOT NULL REFERENCES library_documents(id) ON DELETE CASCADE,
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

CREATE TABLE IF NOT EXISTS library_chunks (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    document_id UUID NOT NULL REFERENCES library_documents(id) ON DELETE CASCADE,
    version_id UUID NOT NULL REFERENCES library_document_versions(id) ON DELETE CASCADE,
    chunk_index INTEGER NOT NULL,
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

CREATE INDEX IF NOT EXISTS library_chunks_search_tsv_idx
    ON library_chunks USING GIN (search_tsv);

CREATE INDEX IF NOT EXISTS library_chunks_org_library_idx
    ON library_chunks (org_id, library_id);

CREATE INDEX IF NOT EXISTS library_chunks_doc_ver_chunk_idx
    ON library_chunks (document_id, version_id, chunk_index);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector') THEN
        ALTER TABLE library_chunks ADD COLUMN IF NOT EXISTS embedding vector;
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS org_library_settings (
    org_id UUID PRIMARY KEY REFERENCES orgs(id) ON DELETE CASCADE,
    embedding_model_route TEXT NOT NULL DEFAULT '',
    embedding_dimensions INTEGER NOT NULL DEFAULT 0,
    vision_model_route TEXT NOT NULL DEFAULT '',
    max_file_size_bytes BIGINT NOT NULL DEFAULT 52428800,
    storage_quota_bytes BIGINT NOT NULL DEFAULT 0,
    reindex_status TEXT NOT NULL DEFAULT 'idle' CHECK (reindex_status IN ('idle', 'running', 'failed')),
    reindex_total INTEGER NOT NULL DEFAULT 0,
    reindex_completed INTEGER NOT NULL DEFAULT 0,
    reindex_error TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE profiles ADD COLUMN IF NOT EXISTS default_library_ids UUID[] NOT NULL DEFAULT '{}';
