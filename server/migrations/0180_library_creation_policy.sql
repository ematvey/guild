-- Org-level Library creation policy: admins-only by default, optionally open to all members.

ALTER TABLE org_library_settings
    ADD COLUMN IF NOT EXISTS creation_policy TEXT NOT NULL DEFAULT 'admins'
    CHECK (creation_policy IN ('admins', 'members'));
