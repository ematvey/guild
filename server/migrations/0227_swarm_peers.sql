UPDATE agent_swarms SET participant_profile_ids =
    array_prepend(lead_profile_id, array_remove(participant_profile_ids, lead_profile_id))
WHERE lead_profile_id IS NOT NULL;
ALTER TABLE agent_swarms DROP COLUMN lead_profile_id;
UPDATE task_swarm_members SET role='worker' WHERE role='lead';
ALTER TABLE task_swarm_members DROP CONSTRAINT task_swarm_members_role_check;
ALTER TABLE task_swarm_members ADD CHECK (role='worker');
