-- Explicit manual sort_order for Library folders and documents to support
-- drag-and-drop reordering and folder nesting in the workspace tree.

ALTER TABLE library_folders
    ADD COLUMN IF NOT EXISTS sort_order INT NOT NULL DEFAULT 0;

ALTER TABLE library_documents
    ADD COLUMN IF NOT EXISTS sort_order INT NOT NULL DEFAULT 0;

-- Backfill existing folders using their previous alphabetical order per parent.
WITH ranked_folders AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY library_id, parent_id
               ORDER BY lower(name) ASC, id ASC
           ) * 10 AS pos
    FROM library_folders
    WHERE sort_order = 0
)
UPDATE library_folders f
SET sort_order = r.pos
FROM ranked_folders r
WHERE f.id = r.id;

-- Backfill existing documents using their previous recency order per folder.
WITH ranked_docs AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY library_id, folder_id
               ORDER BY updated_at DESC, id ASC
           ) * 10 AS pos
    FROM library_documents
    WHERE sort_order = 0
)
UPDATE library_documents d
SET sort_order = r.pos
FROM ranked_docs r
WHERE d.id = r.id;

CREATE INDEX IF NOT EXISTS idx_library_folders_sort
    ON library_folders (library_id, parent_id, sort_order, id);

CREATE INDEX IF NOT EXISTS idx_library_documents_sort
    ON library_documents (library_id, folder_id, sort_order, id);
