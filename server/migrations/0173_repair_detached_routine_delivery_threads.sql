-- An interim scheduler created a new delivery Thread for a Routine when its
-- delivery_chat_id was empty, even though the Routine already had a feed
-- Thread with posted summaries. That scheduler also ran the Routine prompt
-- directly in the new Thread. Restore delivery to the existing feed Thread,
-- keep the new Thread as an internal run Thread under it, link its occurrences,
-- and post each run's summary to the feed Thread.

DO $$
DECLARE
  r RECORD;
  detached_chat UUID;
  feed_chat UUID;
BEGIN
  FOR r IN
    SELECT id, org_id, owner_user_id, name, prompt, delivery_chat_id
      FROM agent_routines
     WHERE delivery_chat_id IS NOT NULL
  LOOP
    detached_chat := r.delivery_chat_id;

    IF NOT EXISTS (
      SELECT 1
        FROM chats dc
       WHERE dc.id = detached_chat
         AND dc.org_id = r.org_id
         AND dc.user_id = r.owner_user_id
         AND dc.deleted_at IS NULL
         AND dc.type = 'user'
         AND dc.internal = false
         AND dc.parent_chat_id IS NULL
         AND EXISTS (
           SELECT 1
             FROM agent_runs ar
            WHERE ar.chat_id = dc.id
              AND ar.routine_id = r.id
              AND ar.trigger = 'routine'
         )
         AND NOT EXISTS (
           SELECT 1
             FROM thread_events e
            WHERE e.chat_id = dc.id
              AND e.type = 'user_message'
              AND coalesce(e.payload->>'content', '') IS DISTINCT FROM r.prompt
         )
    ) THEN
      CONTINUE;
    END IF;

    SELECT c.id
      INTO feed_chat
      FROM chats c
     WHERE c.org_id = r.org_id
       AND c.user_id = r.owner_user_id
       AND c.deleted_at IS NULL
       AND c.parent_chat_id IS NULL
       AND c.type = 'user'
       AND c.internal = false
       AND c.id <> detached_chat
       AND c.title = r.name
       AND EXISTS (
         SELECT 1
           FROM thread_events e
          WHERE e.chat_id = c.id
            AND e.type = 'assistant_message'
            AND e.payload->>'posted' = 'true'
       )
       AND NOT EXISTS (
         SELECT 1
           FROM agent_runs ar
          WHERE ar.chat_id = c.id
            AND ar.routine_id = r.id
            AND ar.trigger = 'routine'
       )
     ORDER BY (
       SELECT count(*)
         FROM thread_events e
        WHERE e.chat_id = c.id
          AND e.type = 'assistant_message'
          AND e.payload->>'posted' = 'true'
     ) DESC,
       c.created_at ASC
     LIMIT 1;

    IF feed_chat IS NULL THEN
      CONTINUE;
    END IF;

    UPDATE agent_routines
       SET delivery_chat_id = feed_chat,
           updated_at = now()
     WHERE id = r.id;

    UPDATE chats
       SET type = 'routine',
           internal = true,
           parent_chat_id = feed_chat
     WHERE id = detached_chat;

    UPDATE routine_occurrences ro
       SET run_chat_id = coalesce(ro.run_chat_id, detached_chat)
      FROM agent_runs ar
     WHERE ar.id = ro.run_id
       AND ro.routine_id = r.id
       AND ar.chat_id = detached_chat;

    INSERT INTO thread_events (id, chat_id, type, payload, created_at)
    SELECT gen_random_uuid(),
           feed_chat,
           'assistant_message',
           jsonb_build_object(
             'type', 'assistant_message',
             'posted', true,
             'blocks', jsonb_build_array(
               jsonb_build_object('type', 'text', 'text', ar.summary)
             )
           ),
           coalesce(ar.finished_at, ar.started_at, now())
      FROM agent_runs ar
     WHERE ar.chat_id = detached_chat
       AND ar.routine_id = r.id
       AND ar.trigger = 'routine'
       AND btrim(coalesce(ar.summary, '')) <> ''
       AND NOT EXISTS (
         SELECT 1
           FROM thread_events e
          WHERE e.chat_id = feed_chat
            AND e.type = 'assistant_message'
            AND e.payload->>'posted' = 'true'
            AND e.payload->'blocks' @> jsonb_build_array(
              jsonb_build_object('type', 'text', 'text', ar.summary)
            )
       )
     ORDER BY ar.started_at;
  END LOOP;
END $$;
