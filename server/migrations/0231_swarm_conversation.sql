-- The destination is independent of who authored the message. Participants
-- can deliberately post a card comment while retaining their sender identity.
ALTER TABLE channel_task_comments ADD COLUMN swarm_message boolean NOT NULL DEFAULT false;

-- Individual executors also have one roster entry. Their updates and explicit
-- decision requests belong on the card.
UPDATE channel_task_comments c
SET swarm_message = true
FROM channel_tasks t
WHERE c.task_id = t.id AND c.kind = 'comment'
  AND (c.recipient_member_id IS NOT NULL OR COALESCE(c.recipient_handle, '') <> ''
       OR ((c.sender_member_id IS NOT NULL OR COALESCE(c.sender_handle, '') <> '')
           AND (t.assignee_type = 'swarm' OR COALESCE(t.swarm_instance_slug, '') <> ''
                OR EXISTS (SELECT 1 FROM task_swarm_members m WHERE m.task_id = t.id OFFSET 1))))
  AND NOT EXISTS (SELECT 1 FROM swarm_delegations d WHERE d.question_id = c.id);
