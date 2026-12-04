-- A run settled before its run_end keeps its terminal span back: recovery
-- exports it with the status the row carries.
ALTER TABLE agent_runs ADD COLUMN trace_pending boolean NOT NULL DEFAULT false;
