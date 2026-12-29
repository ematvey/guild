-- Monotonic per-agent thread sequence counter so agent/subagent threads get
-- strictly incrementing names (<slug>-1, <slug>-2, ...) without collisions.

ALTER TABLE profiles
    ADD COLUMN IF NOT EXISTS next_thread_seq BIGINT NOT NULL DEFAULT 1;

UPDATE profiles p
SET next_thread_seq = COALESCE(sub.cnt, 0) + 1
FROM (
    SELECT profile_id, count(*) AS cnt
    FROM chats
    WHERE profile_id IS NOT NULL
    GROUP BY profile_id
) sub
WHERE p.id = sub.profile_id
  AND p.next_thread_seq <= sub.cnt;
