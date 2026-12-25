-- Mark legacy Project-to-Machine binding columns as deprecated for future removal
-- without deleting or altering any existing data. Paired-Machine local folders
-- now live in `machine_roots`.

COMMENT ON COLUMN projects.machine_id IS 'DEPRECATED: scheduled for removal; paired-Machine roots live in machine_roots.';
COMMENT ON COLUMN projects.folder IS 'DEPRECATED: scheduled for removal; paired-Machine roots live in machine_roots.';
