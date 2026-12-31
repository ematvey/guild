ALTER TABLE agent_swarms
    ADD COLUMN coordination text NOT NULL DEFAULT 'adaptive'
    CHECK (coordination IN ('adaptive','solo','parallel','verified')),
    ALTER COLUMN max_turns SET DEFAULT 0;

ALTER TABLE channel_tasks
    ADD COLUMN coordination_policy text NOT NULL DEFAULT '',
    ADD COLUMN coordination_plan text NOT NULL DEFAULT '',
    ADD COLUMN coordination_reason text NOT NULL DEFAULT '',
    ALTER COLUMN swarm_max_turns SET DEFAULT 0;

-- A template governs new assignments. Editing it never changes work in flight.
CREATE FUNCTION set_task_coordination() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.assignee_type IS NOT DISTINCT FROM OLD.assignee_type
       AND NEW.assignee_id IS NOT DISTINCT FROM OLD.assignee_id THEN
        RETURN NEW;
    END IF;
    NEW.coordination_policy := '';
    NEW.coordination_plan := '';
    NEW.coordination_reason := '';
    IF NEW.assignee_type = 'swarm' THEN
        SELECT coordination INTO STRICT NEW.coordination_policy FROM agent_swarms
        WHERE org_id = NEW.org_id AND id = NEW.assignee_id;
        IF NEW.coordination_policy <> 'adaptive' THEN
            NEW.coordination_plan := NEW.coordination_policy;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER set_task_coordination BEFORE INSERT OR UPDATE OF assignee_id, assignee_type
ON channel_tasks FOR EACH ROW EXECUTE FUNCTION set_task_coordination();
