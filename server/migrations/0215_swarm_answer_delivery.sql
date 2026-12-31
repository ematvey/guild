ALTER TABLE swarm_delegations ADD COLUMN answer_pending boolean NOT NULL DEFAULT false;
UPDATE swarm_delegations SET answer_pending=true WHERE answer_id IS NOT NULL AND outcome IS NULL;

ALTER TABLE swarm_delegations ADD COLUMN resume_pending boolean NOT NULL DEFAULT false;

CREATE FUNCTION remember_interrupted_assignment() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE swarm_delegations SET resume_pending=true, last_notified_at=NULL
    WHERE worker_id=NEW.id AND outcome IS NULL;
    RETURN NEW;
END;
$$;
CREATE TRIGGER remember_interrupted_assignment AFTER UPDATE OF status ON task_swarm_members
    FOR EACH ROW WHEN (NEW.status='paused' AND (OLD.status='working' OR OLD.pending_wakeup))
    EXECUTE FUNCTION remember_interrupted_assignment();
