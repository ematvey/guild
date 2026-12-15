-- Lossless upgrade compatibility for Guild LLM Gateway across upgrades from
-- 0.6/0.7 (`master` / `develop`) as well as existing v0.9 dev databases:
--   1. Backfill model_routes.monthly_spend_limit_usd from quota_monthly_usd when unset.
--   2. Backfill blank provider_keys.name / provider_keys.protocol safely.
--   3. Normalize standard provider_keys.base_url origins that omitted /v1 in 0.7.x.

DO $$
BEGIN
  IF EXISTS (
    SELECT 1
    FROM information_schema.columns
    WHERE table_schema = 'public'
      AND table_name = 'model_routes'
      AND column_name = 'quota_monthly_usd'
  ) THEN
    UPDATE model_routes
    SET monthly_spend_limit_usd = quota_monthly_usd
    WHERE monthly_spend_limit_usd IS NULL
      AND quota_monthly_usd IS NOT NULL;
  END IF;
END $$;

UPDATE provider_keys
SET name = provider
WHERE COALESCE(name, '') = '';

UPDATE provider_keys
SET protocol = CASE
  WHEN lower(provider) = 'anthropic' THEN 'anthropic'
  ELSE 'openai'
END
WHERE COALESCE(protocol, '') = '';

UPDATE provider_keys
SET base_url = regexp_replace(trim(base_url), '/+$', '') || '/v1'
WHERE lower(regexp_replace(trim(base_url), '/+$', '')) IN (
  'https://api.openai.com',
  'https://api.anthropic.com',
  'https://openrouter.ai/api',
  'https://api.groq.com/openai'
);
