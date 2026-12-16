-- Routine run chats created by the agent runtime were hidden `routine` Threads.
-- Decoupling removed their agent_threads rows while keeping their chats, so
-- they surfaced as ordinary Member chats. Give chats an explicit relation
-- type, record each current routine occurrence's run chat, hide the old run
-- chats again, and hang them under their Routine's delivery Thread. Adopt an
-- existing feed chat as the delivery Thread when the Routine has none.

ALTER TABLE chats
  ADD COLUMN IF NOT EXISTS type TEXT NOT NULL DEFAULT 'user';

DO $$
BEGIN
  ALTER TABLE chats
    ADD CONSTRAINT chats_type_check CHECK (type IN ('user', 'subagent', 'routine'));
EXCEPTION
  WHEN duplicate_object THEN NULL;
END $$;

ALTER TABLE routine_occurrences
  ADD COLUMN IF NOT EXISTS run_chat_id UUID REFERENCES chats(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS chats_routine_parent_idx
  ON chats (parent_chat_id, created_at DESC)
  WHERE type = 'routine';

-- Existing child chats are subagent chats. Routine run chats get their type
-- from agent_threads or from a routine-owned internal chat below.
UPDATE chats c
   SET type = 'subagent'
 WHERE c.type = 'user'
   AND (
     c.parent_chat_id IS NOT NULL
     OR c.subagent_run_id IS NOT NULL
     OR EXISTS (SELECT 1 FROM subagent_runs sr WHERE sr.child_chat_id = c.id)
     OR EXISTS (SELECT 1 FROM agent_threads at WHERE at.chat_id = c.id AND at.type = 'subagent')
   );

UPDATE chats c
   SET type = 'routine',
       internal = true
 WHERE c.type = 'user'
   AND (
     EXISTS (SELECT 1 FROM agent_threads at WHERE at.chat_id = c.id AND at.type = 'routine')
     OR (
       c.internal
       AND EXISTS (SELECT 1 FROM agent_runs ar WHERE ar.chat_id = c.id AND ar.routine_id IS NOT NULL)
     )
   );

DO $$
DECLARE
  r RECORD;
  feed_chat UUID;
BEGIN
  FOR r IN
    SELECT id, org_id, owner_user_id, name, delivery_chat_id
      FROM agent_routines
     WHERE org_id IS NOT NULL AND owner_user_id IS NOT NULL
  LOOP
    SELECT c.id
      INTO feed_chat
      FROM chats c
     WHERE c.org_id = r.org_id
       AND c.user_id = r.owner_user_id
       AND c.deleted_at IS NULL
       AND c.parent_chat_id IS NULL
       AND c.type = 'user'
       AND (
         c.title = r.name
         OR c.title IN (
           SELECT substring(ec.title from '^(.*) — [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?Z$')
             FROM chats ec
             JOIN agent_runs ar ON ar.chat_id = ec.id
            WHERE ar.routine_id = r.id
              AND ec.org_id = r.org_id
              AND ec.user_id = r.owner_user_id
         )
       )
     ORDER BY EXISTS (
                SELECT 1 FROM thread_events e
                 WHERE e.chat_id = c.id
                   AND e.type = 'assistant_message'
                   AND e.payload->>'posted' = 'true'
              ) DESC,
              (c.archived_at IS NULL) DESC,
              c.created_at ASC
     LIMIT 1;

    IF feed_chat IS NOT NULL THEN
      UPDATE chats c
         SET type = 'routine',
             internal = true,
             parent_chat_id = feed_chat
       WHERE c.org_id = r.org_id
         AND c.user_id = r.owner_user_id
         AND c.parent_chat_id IS NULL
         AND c.id <> feed_chat
         AND (c.type = 'routine' OR c.internal = false)
         AND (
           EXISTS (
             SELECT 1 FROM agent_runs ar
              WHERE ar.routine_id = r.id AND ar.chat_id = c.id
           )
           OR EXISTS (
             SELECT 1 FROM agent_threads at
              WHERE at.routine_id = r.id AND at.chat_id = c.id
           )
         )
         AND (
           c.title ~ ' — [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?Z$'
           OR c.type = 'routine'
           OR EXISTS (
             SELECT 1 FROM agent_threads at
              WHERE at.routine_id = r.id AND at.chat_id = c.id AND at.type = 'routine'
           )
         );

      IF r.delivery_chat_id IS NULL THEN
        UPDATE agent_routines
           SET delivery_chat_id = feed_chat,
               updated_at = now()
         WHERE id = r.id;
      END IF;
    ELSE
      UPDATE chats c
         SET type = 'routine',
             internal = true
       WHERE c.org_id = r.org_id
         AND c.user_id = r.owner_user_id
         AND (c.type = 'routine' OR c.internal = false)
         AND c.title ~ ' — [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?Z$'
         AND (
           c.type = 'routine'
           OR EXISTS (
             SELECT 1 FROM agent_runs ar
              WHERE ar.routine_id = r.id AND ar.chat_id = c.id
           )
           OR EXISTS (
             SELECT 1 FROM agent_threads at
              WHERE at.routine_id = r.id AND at.chat_id = c.id
           )
         );
    END IF;
  END LOOP;
END $$;

-- Hide remaining agent-runtime run chats whose Routine was already deleted or
-- whose run row lost routine_id. The generated title suffix alone is not
-- enough: the chat must carry a routine run or a routine thread.
UPDATE chats c
   SET type = 'routine',
       internal = true
 WHERE c.type = 'user'
   AND c.internal = false
   AND c.deleted_at IS NULL
   AND c.title ~ ' — [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?Z$'
   AND (
     EXISTS (
       SELECT 1 FROM agent_runs ar
        WHERE ar.chat_id = c.id
          AND (ar.trigger = 'routine' OR ar.routine_id IS NOT NULL)
     )
     OR EXISTS (
       SELECT 1 FROM agent_threads at
        WHERE at.chat_id = c.id AND at.type = 'routine'
     )
   );
