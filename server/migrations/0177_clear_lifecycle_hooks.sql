-- 0177_clear_lifecycle_hooks.sql
-- Clear org default lifecycle hook KV entries and profile hooks_config values.
-- Keeps the nullable profiles.hooks_config column in place for zero-downtime
-- rolling deploys while older server/worker pods drain.

DELETE FROM org_kv
WHERE key = 'default_hooks_config';

DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND table_name = 'profiles'
      AND column_name = 'hooks_config'
  ) THEN
    UPDATE profiles
    SET hooks_config = NULL
    WHERE hooks_config IS NOT NULL;
  END IF;
END $$;
