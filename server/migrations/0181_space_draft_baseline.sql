-- Persist the document updated_at timestamp baseline alongside each unpublished draft
-- so concurrent coalesced edits (which keep current_version_num unchanged) are detected
-- as conflicts when a stale draft is reopened and published.
ALTER TABLE space_document_drafts
  ADD COLUMN IF NOT EXISTS base_updated_at TEXT NOT NULL DEFAULT '';
