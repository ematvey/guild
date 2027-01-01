-- Work belongs to the Task, including when its roster is replaced.
CREATE TABLE swarm_work (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    task_id uuid NOT NULL REFERENCES channel_tasks(id) ON DELETE CASCADE,
    title text NOT NULL CHECK (btrim(title) <> ''),
    body text NOT NULL DEFAULT '',
    creator text NOT NULL,
    owner_id uuid REFERENCES task_swarm_members(id) ON DELETE SET NULL,
    owner_handle text,
    depends_on uuid[] NOT NULL DEFAULT '{}',
    result text CHECK (btrim(result) <> ''),
    revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX swarm_work_by_task ON swarm_work(task_id, created_at, id);
CREATE INDEX swarm_work_by_owner ON swarm_work(owner_id) WHERE owner_id IS NOT NULL;

-- Dependencies point only to items that already exist in this Task. An edge
-- cannot be edited, so a newly discovered item cannot introduce a cycle.
CREATE VIEW swarm_work_snapshot AS
SELECT w.task_id, w.id, w.title, w.body, w.creator,
       CASE WHEN w.owner_id IS NOT NULL OR w.result IS NOT NULL THEN w.owner_handle END AS owner,
       CASE WHEN w.result IS NOT NULL THEN 'done'
            WHEN w.owner_id IS NOT NULL THEN 'claimed'
            WHEN EXISTS (SELECT 1 FROM swarm_work p
                          WHERE p.task_id=w.task_id AND p.id=ANY(w.depends_on) AND p.result IS NULL)
            THEN 'blocked' ELSE 'open' END AS state,
       w.depends_on, w.result, w.revision, w.created_at, w.updated_at
FROM swarm_work w;

CREATE TRIGGER swarm_work_changed AFTER INSERT OR UPDATE ON swarm_work
    FOR EACH ROW EXECUTE FUNCTION swarm_evidence_changed();

CREATE FUNCTION release_swarm_work() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE swarm_work SET owner_id=NULL, owner_handle=NULL, updated_at=now(), revision=revision+1
      WHERE owner_id=OLD.id AND result IS NULL;
    RETURN OLD;
END;
$$;
CREATE TRIGGER release_swarm_work_after_settlement AFTER UPDATE OF status ON task_swarm_members
    FOR EACH ROW WHEN (NEW.status IN ('done','failed'))
    EXECUTE FUNCTION release_swarm_work();
