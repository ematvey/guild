ALTER TABLE agent_swarms ADD COLUMN team_id uuid REFERENCES teams(id) ON DELETE SET NULL;
CREATE INDEX agent_swarms_team ON agent_swarms(team_id);
CREATE TABLE swarm_instances (
 id uuid PRIMARY KEY, swarm_id uuid NOT NULL REFERENCES agent_swarms(id) ON DELETE CASCADE,
 team_id uuid NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
 slug text NOT NULL, instructions text NOT NULL, machine_pool text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), ended_at timestamptz
);
CREATE INDEX swarm_instances_active ON swarm_instances(swarm_id) WHERE ended_at IS NULL;
CREATE TABLE swarm_peers (
 instance_id uuid NOT NULL REFERENCES swarm_instances(id) ON DELETE CASCADE,
 handle text NOT NULL, profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
 chat_id uuid REFERENCES chats(id) ON DELETE SET NULL,
 PRIMARY KEY (instance_id, handle)
);
CREATE TABLE swarm_posts (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 instance_id uuid NOT NULL REFERENCES swarm_instances(id) ON DELETE CASCADE,
 author text NOT NULL, body text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX swarm_posts_instance ON swarm_posts(instance_id,id);
ALTER TABLE swarm_instances ADD COLUMN task_id uuid REFERENCES channel_tasks(id) ON DELETE SET NULL;
ALTER TABLE swarm_peers ADD COLUMN pending_by uuid REFERENCES users(id) ON DELETE SET NULL,
 ADD COLUMN running boolean NOT NULL DEFAULT false, ADD COLUMN consumed bigint NOT NULL DEFAULT 0;
