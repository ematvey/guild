-- A linked task grants no membership. An assignment owns exactly one instance.
ALTER TABLE swarm_instances ADD COLUMN assigned boolean NOT NULL DEFAULT false,
 ALTER COLUMN team_id DROP NOT NULL,
 ADD CONSTRAINT direct_team_required CHECK (assigned OR team_id IS NOT NULL);
CREATE UNIQUE INDEX swarm_assignment ON swarm_instances(task_id) WHERE assigned;
ALTER TABLE swarm_posts ADD COLUMN topic text NOT NULL DEFAULT '';
CREATE INDEX swarm_topic_posts ON swarm_posts(instance_id,topic,id);
CREATE TABLE swarm_subscriptions (
 instance_id uuid NOT NULL REFERENCES swarm_instances ON DELETE CASCADE,
 chat_id uuid NOT NULL REFERENCES chats ON DELETE CASCADE,
 topic text NOT NULL, consumed bigint NOT NULL DEFAULT 0,
 subscribed boolean NOT NULL DEFAULT false,
 PRIMARY KEY(instance_id,chat_id,topic)
);
CREATE TABLE swarm_archive_gc (object_key text PRIMARY KEY);
CREATE FUNCTION retire_swarm_archive() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.scope='swarm' AND OLD.bundle_s3_key<>'' AND
    (TG_OP='DELETE' OR OLD.bundle_s3_key IS DISTINCT FROM NEW.bundle_s3_key) THEN
    INSERT INTO swarm_archive_gc VALUES(OLD.bundle_s3_key) ON CONFLICT DO NOTHING;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER retire_swarm_archive AFTER UPDATE OR DELETE ON memory_repos
 FOR EACH ROW EXECUTE FUNCTION retire_swarm_archive();
CREATE FUNCTION retire_swarm_files() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 DELETE FROM memory_repos WHERE scope='swarm' AND owner_id=OLD.id;
 RETURN NULL;
END $$;
CREATE TRIGGER retire_swarm_files AFTER DELETE ON swarm_instances FOR EACH ROW EXECUTE FUNCTION retire_swarm_files();

INSERT INTO swarm_instances(id,swarm_id,team_id,slug,instructions,machine_pool,task_id,assigned)
 SELECT t.swarm_instance_id,s.id,s.team_id,coalesce(t.swarm_instance_slug,''),s.instructions,s.machine_pool,t.id,true
 FROM channel_tasks t JOIN agent_swarms s ON s.id=t.assignee_id AND s.org_id=t.org_id
 WHERE t.swarm_instance_id IS NOT NULL AND t.deleted_at IS NULL;

CREATE FUNCTION sync_assigned_swarm() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'INSERT' AND OLD.swarm_instance_id IS NOT NULL AND
   (TG_OP='DELETE' OR NEW.deleted_at IS NOT NULL OR OLD.swarm_instance_id IS DISTINCT FROM NEW.swarm_instance_id) THEN
   DELETE FROM swarm_instances WHERE id=OLD.swarm_instance_id AND assigned;
 END IF;
 IF TG_OP<>'DELETE' AND NEW.swarm_instance_id IS NOT NULL AND NEW.deleted_at IS NULL THEN
   INSERT INTO swarm_instances(id,swarm_id,team_id,slug,instructions,machine_pool,task_id,assigned)
    SELECT NEW.swarm_instance_id,s.id,s.team_id,coalesce(NEW.swarm_instance_slug,''),s.instructions,s.machine_pool,NEW.id,true
    FROM agent_swarms s WHERE s.id=NEW.assignee_id AND s.org_id=NEW.org_id ON CONFLICT(id) DO NOTHING;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER sync_assigned_swarm AFTER INSERT OR DELETE OR UPDATE OF assignee_type,assignee_id,swarm_instance_slug,deleted_at
 ON channel_tasks FOR EACH ROW EXECUTE FUNCTION sync_assigned_swarm();
DELETE FROM memory_repos r WHERE scope='swarm' AND NOT EXISTS(SELECT FROM swarm_instances i WHERE i.id=r.owner_id);
