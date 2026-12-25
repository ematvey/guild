-- Approved local root folders on Member-owned paired Machines.
-- Decouples paired-Machine execution from 1:1 Project bindings so any Turn owned
-- by the Member can dynamically discover online Machines and work inside their
-- approved folders under approval mode and static exec policy.

CREATE TABLE IF NOT EXISTS machine_roots (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id      UUID NOT NULL,
    user_id     UUID NOT NULL,
    machine_id  TEXT NOT NULL REFERENCES machines(machine_id) ON UPDATE CASCADE ON DELETE CASCADE,
    label       TEXT NOT NULL DEFAULT '',
    folder      TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS machine_roots_unique_path_idx
    ON machine_roots (org_id, user_id, machine_id, folder);

CREATE INDEX IF NOT EXISTS machine_roots_user_machine_idx
    ON machine_roots (org_id, user_id, machine_id);

-- Backfill existing non-archived paired-Machine Projects as approved roots on
-- their owning Member's Machine so existing local folders are immediately
-- discoverable across chats.
INSERT INTO machine_roots (org_id, user_id, machine_id, label, folder)
SELECT p.org_id, p.user_id, p.machine_id, COALESCE(NULLIF(trim(p.name), ''), p.folder), p.folder
FROM projects p
JOIN machines m
  ON m.machine_id = p.machine_id
 AND m.org_id = p.org_id
 AND m.user_id = p.user_id
WHERE p.archived_at IS NULL
  AND p.machine_id <> ''
  AND p.folder <> ''
ON CONFLICT (org_id, user_id, machine_id, folder) DO NOTHING;
