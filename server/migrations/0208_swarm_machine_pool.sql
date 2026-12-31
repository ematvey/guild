ALTER TABLE agent_swarms
    ADD COLUMN IF NOT EXISTS machine_pool text NOT NULL DEFAULT '';
