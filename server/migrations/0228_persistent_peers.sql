-- Only an explicit delegation establishes supervision.
UPDATE task_swarm_members AS member
SET supervisor_id = NULL
WHERE member.supervisor_id IS NOT NULL
  AND NOT EXISTS (
      SELECT 1 FROM swarm_delegations AS assignment
      WHERE assignment.worker_id = member.id
  );
