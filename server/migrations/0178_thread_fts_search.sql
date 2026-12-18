-- Full-text search index for durable Thread messages and Thread titles.
-- Combines simple (exact identifiers, env vars, hostnames), english, and
-- russian dictionaries so multilingual and code-heavy conversations match.

CREATE OR REPLACE FUNCTION guild_fts_tsv(txt TEXT) RETURNS tsvector
LANGUAGE SQL
IMMUTABLE
PARALLEL SAFE
AS $$
  SELECT CASE
    WHEN txt IS NULL OR btrim(txt) = '' THEN NULL::tsvector
    ELSE
      to_tsvector('pg_catalog.simple'::regconfig, left(txt, 65536))
      || to_tsvector('pg_catalog.english'::regconfig, left(txt, 65536))
      || to_tsvector('pg_catalog.russian'::regconfig, left(txt, 65536))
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
