-- Optional tool ceilings: NULL means no ceiling policy.
-- Existing explicit read/write/admin values are preserved.

ALTER TABLE integrations
  ALTER COLUMN member_ceiling DROP NOT NULL,
  ALTER COLUMN member_ceiling SET DEFAULT NULL;

ALTER TABLE integration_connections
  ALTER COLUMN ceiling DROP NOT NULL,
  ALTER COLUMN ceiling SET DEFAULT NULL;

DO $$
DECLARE
  con RECORD;
BEGIN
  FOR con IN
    SELECT c.conname
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    WHERE t.relname = 'integrations'
      AND c.contype = 'c'
      AND pg_get_constraintdef(c.oid) ILIKE '%member_ceiling%'
  LOOP
    EXECUTE format('ALTER TABLE integrations DROP CONSTRAINT %I', con.conname);
  END LOOP;

  FOR con IN
    SELECT c.conname
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    WHERE t.relname = 'integration_connections'
      AND c.contype = 'c'
      AND pg_get_constraintdef(c.oid) ILIKE '%ceiling%'
  LOOP
    EXECUTE format('ALTER TABLE integration_connections DROP CONSTRAINT %I', con.conname);
  END LOOP;
END $$;

ALTER TABLE integrations
  ADD CONSTRAINT integrations_member_ceiling_check
    CHECK (member_ceiling IS NULL OR member_ceiling IN ('read', 'write', 'admin'));

ALTER TABLE integration_connections
  ADD CONSTRAINT integration_connections_ceiling_check
    CHECK (ceiling IS NULL OR ceiling IN ('read', 'write', 'admin'));
