-- Per-author unpublished drafts for Library documents.
-- Autosave writes to library_document_drafts without mutating the published
-- document version or triggering RAG re-indexing; publishing on Done commits
-- the live version and removes the author's draft row.

CREATE TABLE IF NOT EXISTS library_document_drafts (
    org_id           UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    library_id       UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    document_id      UUID NOT NULL REFERENCES library_documents(id) ON DELETE CASCADE,
    user_id          UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title            TEXT NOT NULL DEFAULT '',
    content          TEXT NOT NULL DEFAULT '',
    base_version_num INT  NOT NULL DEFAULT 1,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (document_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_library_document_drafts_lib_user
    ON library_document_drafts (org_id, library_id, user_id);
