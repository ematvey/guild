-- A run settled before its run_end keeps its terminal span back: recovery
-- exports it with the outcome the row carries and the text it produced.
ALTER TABLE agent_runs ADD COLUMN trace_pending boolean NOT NULL DEFAULT false;
ALTER TABLE agent_runs ADD COLUMN trace_pending_inputs bigint[];
ALTER TABLE agent_runs ADD COLUMN trace_pending_text text;
