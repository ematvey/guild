ALTER TABLE channel_tasks ADD COLUMN review_revision bigint NOT NULL DEFAULT 0;
ALTER TABLE swarm_delegations ADD COLUMN stale_since bigint;
CREATE TABLE swarm_steers (
    task_id uuid NOT NULL REFERENCES channel_tasks(id) ON DELETE CASCADE,
    revision bigint NOT NULL,
    scope text NOT NULL CHECK(scope IN ('worker','lead','task','changes')),
    author_id uuid REFERENCES users(id) ON DELETE SET NULL,
    author_label text NOT NULL,
    message text NOT NULL,
    assignment_id uuid REFERENCES swarm_delegations(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY(task_id,revision)
);
CREATE TABLE swarm_steer_recipients (
    task_id uuid NOT NULL,
    revision bigint NOT NULL,
    member_id uuid NOT NULL REFERENCES task_swarm_members(id) ON DELETE CASCADE,
    claimed_turn int,
    PRIMARY KEY(task_id,revision,member_id),
    FOREIGN KEY(task_id,revision) REFERENCES swarm_steers(task_id,revision) ON DELETE CASCADE
);
CREATE INDEX swarm_steer_pending ON swarm_steer_recipients(member_id) WHERE claimed_turn IS NULL;

-- Bind review to the exact assignment history displayed, including new results
-- and acknowledgements. The Task lock serializes updates with human edits.
CREATE FUNCTION swarm_evidence_changed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE channel_tasks SET review_revision=review_revision+1 WHERE id=NEW.task_id;
    RETURN NEW;
END;
$$;
CREATE TRIGGER swarm_evidence_changed AFTER INSERT OR UPDATE OF outcome,acknowledged_at ON swarm_delegations
    FOR EACH ROW EXECUTE FUNCTION swarm_evidence_changed();

-- A paused Turn has been interrupted. Its replacement must receive the same
-- pending instructions, even when no new message arrived during the pause.
CREATE FUNCTION requeue_interrupted_steering() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE swarm_steer_recipients SET claimed_turn=NULL
    WHERE member_id=NEW.id AND claimed_turn=OLD.turn_count;
    RETURN NEW;
END;
$$;
CREATE TRIGGER requeue_interrupted_steering AFTER UPDATE OF status ON task_swarm_members
    FOR EACH ROW WHEN (NEW.status='paused' AND OLD.status='working')
    EXECUTE FUNCTION requeue_interrupted_steering();
