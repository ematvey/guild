-- SOTA RAG Library schema extensions: parent-child contextual chunking,
-- bounding-box citations, org-level rerank/context/OCR/caption settings,
-- and optional pg_trgm trigram indexes on document titles and chunk headings.

ALTER TABLE library_chunks
    ADD COLUMN IF NOT EXISTS parent_index INTEGER NOT NULL DEFAULT -1,
    ADD COLUMN IF NOT EXISTS parent_content TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS context_prefix TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS bboxes JSONB NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE org_library_settings
    ADD COLUMN IF NOT EXISTS rerank_model_route TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS context_model_route TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS min_relevance_score DOUBLE PRECISION NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS ocr_mode TEXT NOT NULL DEFAULT 'auto'
        CHECK (ocr_mode IN ('auto', 'always', 'off')),
    ADD COLUMN IF NOT EXISTS caption_embedded_images BOOLEAN NOT NULL DEFAULT false;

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
        CREATE INDEX IF NOT EXISTS library_documents_title_trgm_idx
            ON library_documents USING GIN (title gin_trgm_ops);
        CREATE INDEX IF NOT EXISTS library_chunks_heading_trgm_idx
            ON library_chunks USING GIN (heading_path gin_trgm_ops);
    END IF;
END $$;
