-- Per-column descriptions and conditional Agent Workflow Rules on board_statuses.

ALTER TABLE board_statuses
  ADD COLUMN IF NOT EXISTS description text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS workflow_rules jsonb NOT NULL DEFAULT '[]'::jsonb;
