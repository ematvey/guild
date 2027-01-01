ALTER TABLE channel_tasks
 ADD COLUMN collaboration text NOT NULL DEFAULT 'adaptive'
 CHECK (collaboration IN ('adaptive','independent','collaborative','adversarial','pipeline','shared_workspace','independent_check')),
 ADD COLUMN collaboration_reason text NOT NULL DEFAULT '';

CREATE FUNCTION clear_peer_strategy() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.assignee_type IS DISTINCT FROM OLD.assignee_type OR NEW.assignee_id IS DISTINCT FROM OLD.assignee_id THEN
   NEW.collaboration := 'adaptive';
   NEW.collaboration_reason := '';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER clear_peer_strategy BEFORE UPDATE OF assignee_type,assignee_id ON channel_tasks
FOR EACH ROW EXECUTE FUNCTION clear_peer_strategy();
