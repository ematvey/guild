CREATE TABLE swarm_files (
 instance_id uuid NOT NULL REFERENCES swarm_instances ON DELETE CASCADE,
 path text NOT NULL, revision text NOT NULL, author text NOT NULL,
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(instance_id,path)
);
CREATE VIEW swarm_workspace AS SELECT i.id,i.task_id,i.assigned,
 json_build_object('id',i.id,
 'files',coalesce((SELECT json_agg(json_build_object('path',f.path,'revision',f.revision,'author',f.author,'time',f.updated_at) ORDER BY f.updated_at DESC)
 FROM swarm_files f WHERE f.instance_id=i.id),'[]'),
 'topics',coalesce((SELECT json_agg(json_build_object('topic',p.topic,'author',p.author,'body',p.body,'time',p.created_at) ORDER BY p.id DESC)
 FROM swarm_posts p WHERE p.instance_id=i.id AND p.topic<>''),'[]')) AS workspace
 FROM swarm_instances i;
