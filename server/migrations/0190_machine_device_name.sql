-- Preserve the hostname reported at connect separately from the Member's
-- editable display label so a renamed Machine still shows its device name.
ALTER TABLE machines ADD COLUMN IF NOT EXISTS device_name TEXT;

UPDATE machines
SET device_name = label
WHERE device_name IS NULL AND label IS NOT NULL AND btrim(label) <> '';
