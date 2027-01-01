DROP TRIGGER set_task_coordination ON channel_tasks;
DROP TRIGGER clear_peer_strategy ON channel_tasks;
DROP FUNCTION set_task_coordination();
DROP FUNCTION clear_peer_strategy();

-- Preserve recorded explanations as task history without attributing them
-- to a particular agent or claiming a decision timestamp we don't know.
INSERT INTO channel_task_comments (id, org_id, task_id, kind, author_label, body, created_at)
SELECT gen_random_uuid(), org_id, id, 'event', 'Task instructions',
       concat_ws(E'\n', nullif(coordination_reason,''), nullif(collaboration_reason,'')), updated_at
FROM channel_tasks WHERE coordination_reason <> '' OR collaboration_reason <> '';

ALTER TABLE channel_tasks DROP COLUMN coordination_policy, DROP COLUMN coordination_plan,
 DROP COLUMN coordination_reason, DROP COLUMN collaboration, DROP COLUMN collaboration_reason;
ALTER TABLE agent_swarms DROP COLUMN coordination;
