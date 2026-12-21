-- Libraries Workspace v2: auto_search opt-out, agent_writable gate, inline image assets, and guild-doc:// backlink graph.

ALTER TABLE libraries
    ADD COLUMN IF NOT EXISTS auto_search BOOLEAN NOT NULL DEFAULT true;

ALTER TABLE libraries
    ADD COLUMN IF NOT EXISTS agent_writable BOOLEAN NOT NULL DEFAULT false;

CREATE TABLE IF NOT EXISTS library_assets (
    id UUID PRIMARY KEY,
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    document_id UUID REFERENCES library_documents(id) ON DELETE SET NULL,
    filename TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size_bytes BIGINT NOT NULL,
    sha256 TEXT NOT NULL,
    s3_key TEXT NOT NULL,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS library_assets_library_idx ON library_assets (library_id, created_at DESC);

CREATE TABLE IF NOT EXISTS library_doc_links (
    org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    source_doc_id UUID NOT NULL REFERENCES library_documents(id) ON DELETE CASCADE,
    target_doc_id UUID NOT NULL REFERENCES library_documents(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (source_doc_id, target_doc_id)
);
CREATE INDEX IF NOT EXISTS library_doc_links_target_idx ON library_doc_links (target_doc_id);
