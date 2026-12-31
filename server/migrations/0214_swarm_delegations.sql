ALTER TABLE task_swarm_members
    ADD UNIQUE (org_id, task_id, id),
    ADD COLUMN supervisor_id uuid,
    ADD COLUMN worktree_base text NOT NULL DEFAULT '' CHECK (worktree_base='' OR worktree_base ~ '^[0-9a-f]{40}$'),
    ADD FOREIGN KEY (org_id, task_id, supervisor_id)
        REFERENCES task_swarm_members(org_id, task_id, id) ON DELETE CASCADE,
    ADD CHECK (supervisor_id <> id AND (role = 'worker' OR supervisor_id IS NULL));

UPDATE task_swarm_members w SET supervisor_id = (
    SELECT id FROM task_swarm_members l WHERE l.task_id=w.task_id AND l.role='lead'
    ORDER BY created_at,id LIMIT 1
) WHERE w.role='worker';

CREATE TABLE swarm_delegations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL,
    task_id uuid NOT NULL,
    supervisor_id uuid NOT NULL,
    worker_id uuid NOT NULL,
    brief text NOT NULL,
    output_schema jsonb,
    destination_machine text NOT NULL DEFAULT '',
    source_assignment uuid REFERENCES swarm_delegations(id) ON DELETE SET NULL,
    result jsonb,
    outcome text CHECK (outcome IN ('completed','failed','cancelled')),
    created_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    last_notified_at timestamptz,
    question_id uuid REFERENCES channel_task_comments(id) ON DELETE SET NULL,
    answer_id uuid REFERENCES channel_task_comments(id) ON DELETE SET NULL,
    settled_at timestamptz,
    acknowledged_at timestamptz,
    FOREIGN KEY (org_id,task_id,worker_id) REFERENCES task_swarm_members(org_id,task_id,id) ON DELETE CASCADE,
    FOREIGN KEY (org_id,task_id,supervisor_id) REFERENCES task_swarm_members(org_id,task_id,id) ON DELETE CASCADE,
    CHECK ((outcome IS NULL) = (settled_at IS NULL)),
    CHECK (acknowledged_at IS NULL OR settled_at IS NOT NULL)
);
CREATE UNIQUE INDEX swarm_one_assignment ON swarm_delegations(worker_id) WHERE outcome IS NULL;
CREATE INDEX swarm_delivery ON swarm_delegations(supervisor_id,created_at) WHERE acknowledged_at IS NULL;

-- Failure and administrative retirement share one settlement path, including
-- liveness probes and whole-task cancellation.
CREATE FUNCTION settle_worker_assignment() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE swarm_delegations SET outcome=CASE WHEN NEW.status='failed' THEN 'failed' ELSE 'cancelled' END,
        settled_at=now() WHERE worker_id=NEW.id AND outcome IS NULL;
    RETURN NEW;
END;
$$;
CREATE TRIGGER settle_worker_assignment AFTER UPDATE OF status ON task_swarm_members
    FOR EACH ROW WHEN (NEW.status IN ('failed','done'))
    EXECUTE FUNCTION settle_worker_assignment();

-- One ownership projection for sidebar eligibility and supervisor traversal.
CREATE VIEW thread_supervision AS
SELECT c.id AS chat_id,c.org_id,
 CASE WHEN sm.id IS NOT NULL THEN 'task_swarm'
      WHEN c.type='routine' THEN 'routine'
      WHEN c.type='subagent' OR c.subagent_run_id IS NOT NULL OR c.parent_chat_id IS NOT NULL OR sr.id IS NOT NULL THEN 'subagent'
      WHEN c.internal THEN 'profile' ELSE 'user' END AS owner_kind,
 COALESCE(parent.chat_id,sr.parent_chat_id,c.parent_chat_id) AS supervisor_chat_id,
 sm.task_id,sm.id AS member_id
FROM chats c
LEFT JOIN LATERAL (
 SELECT id,task_id,supervisor_id FROM task_swarm_members
 WHERE chat_id=c.id AND org_id=c.org_id ORDER BY created_at DESC,id DESC LIMIT 1
) sm ON true
LEFT JOIN task_swarm_members parent ON parent.id=sm.supervisor_id
LEFT JOIN LATERAL (
 SELECT id,parent_chat_id FROM subagent_runs WHERE child_chat_id=c.id AND org_id=c.org_id
 ORDER BY created_at DESC,id DESC LIMIT 1
) sr ON true;

CREATE INDEX swarm_questions ON swarm_delegations(question_id) WHERE question_id IS NOT NULL;

-- Native children can themselves have live descendants after a parent turn ends.
CREATE VIEW active_swarm_children AS
WITH RECURSIVE children(member_id,task_id,org_id,id,child_chat_id,status) AS (
    SELECT m.id,m.task_id,m.org_id,r.id,r.child_chat_id,r.status
    FROM task_swarm_members m JOIN subagent_runs r ON r.parent_chat_id=m.chat_id AND r.org_id=m.org_id
    UNION
    SELECT c.member_id,c.task_id,c.org_id,r.id,r.child_chat_id,r.status
    FROM children c JOIN subagent_runs r ON r.parent_chat_id=c.child_chat_id AND r.org_id=c.org_id
)
SELECT member_id,task_id,org_id,id,child_chat_id,status FROM children
WHERE status IN ('spawning','running','waiting_approval');
