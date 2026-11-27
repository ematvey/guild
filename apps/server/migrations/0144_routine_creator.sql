-- A Routine keeps its history when its creator leaves the Org. The creator
-- foreign key becomes NULL and the Routine no longer schedules work.
CREATE FUNCTION guild_retire_unowned_routine() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.enabled := false;
  NEW.next_run_at := NULL;
  UPDATE agent_routine_occurrences SET status = 'skipped'
   WHERE routine_id = NEW.id AND status = 'pending';
  RETURN NEW;
END;
$$;
CREATE TRIGGER guild_retire_unowned_routine
BEFORE INSERT OR UPDATE ON agent_routines FOR EACH ROW
WHEN (NEW.created_by_user_id IS NULL)
EXECUTE FUNCTION guild_retire_unowned_routine();

UPDATE agent_routines SET enabled = false, next_run_at = NULL
 WHERE created_by_user_id IS NULL;

-- Unlinked launch failures have no Run finish time for their retry delay.
ALTER TABLE agent_routine_occurrences ADD COLUMN last_failed_at TIMESTAMPTZ;
