-- Each instance has one current activity cycle. A fresh claim supersedes
-- undelivered feedback from an older cycle. Card edits never arm a cycle.
CREATE TABLE swarm_activity (
    instance_id uuid PRIMARY KEY REFERENCES swarm_instances ON DELETE CASCADE,
    event_id uuid NOT NULL DEFAULT gen_random_uuid(),
    quiet_since timestamptz,
    idle_at timestamptz,
    retry_at timestamptz,
    delivered_at timestamptz
);
CREATE INDEX swarm_activity_pending ON swarm_activity(instance_id) WHERE delivered_at IS NULL;

CREATE FUNCTION note_swarm_activity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE instance uuid;
BEGIN
    IF TG_TABLE_NAME='swarm_peers' THEN
        instance := NEW.instance_id;
    ELSE
        SELECT id INTO instance FROM swarm_instances WHERE assigned AND task_id=NEW.task_id;
    END IF;
    IF instance IS NOT NULL THEN
        INSERT INTO swarm_activity AS a(instance_id) VALUES(instance)
        ON CONFLICT(instance_id) DO UPDATE SET
          event_id=CASE WHEN a.idle_at IS NULL THEN a.event_id ELSE excluded.event_id END,
          quiet_since=NULL, idle_at=NULL, retry_at=NULL, delivered_at=NULL;
    END IF;
    RETURN NULL;
END $$;

CREATE TRIGGER task_peer_activity AFTER UPDATE OF status,turn_count,pending_wakeup ON task_swarm_members
 FOR EACH ROW WHEN (NEW.turn_count<>OLD.turn_count OR
    (OLD.status='working' AND NEW.status<>'working') OR
    NEW.pending_wakeup IS DISTINCT FROM OLD.pending_wakeup)
 EXECUTE FUNCTION note_swarm_activity();
CREATE TRIGGER direct_peer_activity AFTER UPDATE OF running,pending_by ON swarm_peers
 FOR EACH ROW WHEN (OLD.running<>NEW.running OR NEW.pending_by IS DISTINCT FROM OLD.pending_by)
 EXECUTE FUNCTION note_swarm_activity();

-- Membership is the only source of liveness. A linked direct conversation
-- never borrows a card's roster or grants its coordinator access.
CREATE VIEW swarm_busy AS
 SELECT i.id AS instance_id FROM swarm_instances i JOIN task_swarm_members m ON i.assigned AND m.task_id=i.task_id
 WHERE m.status='working' OR m.pending_wakeup OR m.admission_pending
    OR EXISTS (SELECT FROM swarm_steer_recipients r WHERE r.member_id=m.id AND r.claimed_turn IS NULL AND m.status NOT IN ('done','failed'))
    OR EXISTS (SELECT FROM swarm_delegations d WHERE d.worker_id=m.id AND (d.answer_pending OR d.resume_pending))
 UNION ALL
 SELECT instance_id FROM swarm_peers WHERE running OR pending_by IS NOT NULL;
INSERT INTO swarm_activity(instance_id) SELECT DISTINCT instance_id FROM swarm_busy;
