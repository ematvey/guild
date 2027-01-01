-- Revisions are append-only. Keep the author handle even when a member
-- leaves the roster, and bind both sides of a dispute to exact revisions.
CREATE TABLE swarm_artifact_versions (
    task_id uuid NOT NULL REFERENCES channel_tasks(id) ON DELETE CASCADE,
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    revision bigint NOT NULL CHECK (revision > 0),
    kind text NOT NULL CHECK (kind IN ('artifact','fact','decision')),
    title text NOT NULL CHECK (length(btrim(title)) > 0),
    body text NOT NULL CHECK (length(btrim(body)) > 0),
    evidence text NOT NULL,
    author text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (task_id,id,revision)
);
CREATE TABLE swarm_artifact_disputes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    task_id uuid NOT NULL,
    artifact_id uuid NOT NULL,
    revision bigint NOT NULL,
    body text NOT NULL CHECK (length(btrim(body)) > 0),
    evidence text NOT NULL,
    author text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    resolution text NOT NULL DEFAULT '',
    resolution_evidence text NOT NULL DEFAULT '',
    resolved_by text NOT NULL DEFAULT '',
    resolved_revision bigint,
    resolved_at timestamptz,
    FOREIGN KEY (task_id,artifact_id,revision)
        REFERENCES swarm_artifact_versions(task_id,id,revision) ON DELETE CASCADE,
    FOREIGN KEY (task_id,artifact_id,resolved_revision)
        REFERENCES swarm_artifact_versions(task_id,id,revision) ON DELETE CASCADE,
    CHECK ((resolved_at IS NULL AND resolved_revision IS NULL AND resolution='' AND resolved_by='')
        OR (resolved_at IS NOT NULL AND resolved_revision IS NOT NULL AND resolved_revision >= revision
            AND btrim(resolution)<>'' AND resolved_by<>''))
);
CREATE INDEX swarm_artifact_disputes_history ON swarm_artifact_disputes(task_id,artifact_id,created_at);
CREATE TRIGGER artifact_evidence_changed AFTER INSERT ON swarm_artifact_versions
    FOR EACH ROW EXECUTE FUNCTION swarm_evidence_changed();
CREATE TRIGGER dispute_evidence_changed AFTER INSERT OR UPDATE ON swarm_artifact_disputes
    FOR EACH ROW EXECUTE FUNCTION swarm_evidence_changed();
