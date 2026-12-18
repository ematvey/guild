-- Full-text search index for durable Thread messages and Thread titles.
-- Defines a single position-preserving multilingual configuration (`guild_fts`):
--   - ASCII words use English Snowball stemming (without dropping stop words so
--     exact phrases and negations preserve original word positions).
--   - Non-ASCII words (e.g. Cyrillic) use Russian Snowball stemming.
--   - Identifiers, emails, URLs, numbers, and hosts inherit `pg_catalog.simple`.

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_ts_dict
    WHERE dictname = 'guild_english_stem' AND dictnamespace = 'public'::regnamespace
  ) THEN
    CREATE TEXT SEARCH DICTIONARY public.guild_english_stem (
      TEMPLATE = pg_catalog.snowball,
      Language = english
    );
  END IF;

  IF NOT EXISTS (
    SELECT 1 FROM pg_ts_dict
    WHERE dictname = 'guild_russian_stem' AND dictnamespace = 'public'::regnamespace
  ) THEN
    CREATE TEXT SEARCH DICTIONARY public.guild_russian_stem (
      TEMPLATE = pg_catalog.snowball,
      Language = russian
    );
  END IF;

  IF NOT EXISTS (
    SELECT 1 FROM pg_ts_config
    WHERE cfgname = 'guild_fts' AND cfgnamespace = 'public'::regnamespace
  ) THEN
    CREATE TEXT SEARCH CONFIGURATION public.guild_fts (COPY = pg_catalog.simple);
    ALTER TEXT SEARCH CONFIGURATION public.guild_fts
      ALTER MAPPING FOR asciiword, asciihword, hword_asciipart WITH public.guild_english_stem;
    ALTER TEXT SEARCH CONFIGURATION public.guild_fts
      ALTER MAPPING FOR word, hword, hword_part WITH public.guild_russian_stem;
  END IF;
END
$$;

CREATE OR REPLACE FUNCTION guild_fts_tsv(txt TEXT) RETURNS tsvector
LANGUAGE SQL
IMMUTABLE
PARALLEL SAFE
AS $$
  SELECT CASE
    WHEN txt IS NULL OR btrim(txt) = '' THEN NULL::tsvector
    ELSE to_tsvector('public.guild_fts'::regconfig, left(txt, 65536))
  END
$$;

CREATE OR REPLACE FUNCTION guild_thread_event_text(event_type TEXT, payload JSONB) RETURNS TEXT
LANGUAGE SQL
IMMUTABLE
PARALLEL SAFE
AS $$
  SELECT CASE
    WHEN payload IS NULL OR jsonb_typeof(payload) <> 'object' THEN ''
    WHEN event_type = 'user_message' THEN
      CASE WHEN jsonb_typeof(payload->'content') = 'string' THEN payload->>'content' ELSE '' END
    WHEN event_type = 'assistant_message' THEN
      CASE
        WHEN jsonb_typeof(payload->'blocks') = 'array' THEN
          COALESCE((
            SELECT string_agg(b->>'text', E'\n' ORDER BY ord)
            FROM jsonb_array_elements(payload->'blocks') WITH ORDINALITY AS t(b, ord)
            WHERE jsonb_typeof(b) = 'object'
              AND b->>'type' = 'text'
              AND jsonb_typeof(b->'text') = 'string'
              AND b->>'text' <> ''
          ), '')
        WHEN jsonb_typeof(payload->'content') = 'string' THEN payload->>'content'
        ELSE ''
      END
    ELSE ''
  END
$$;

ALTER TABLE thread_events
  ADD COLUMN IF NOT EXISTS search_tsv tsvector;

UPDATE thread_events
SET search_tsv = guild_fts_tsv(guild_thread_event_text(type, payload))
WHERE type IN ('user_message', 'assistant_message')
  AND search_tsv IS NULL;

CREATE INDEX IF NOT EXISTS thread_events_search_tsv_idx
  ON thread_events USING GIN (search_tsv)
  WHERE search_tsv IS NOT NULL;

CREATE INDEX IF NOT EXISTS chats_title_fts_idx
  ON chats USING GIN (guild_fts_tsv(title))
  WHERE deleted_at IS NULL AND internal = FALSE AND title IS NOT NULL;
