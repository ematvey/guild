-- NULL denotes a historical post without a recorded audience.
-- An empty array denotes a shared post visible to all participants.
ALTER TABLE swarm_posts ADD COLUMN addressed_handles text[];
