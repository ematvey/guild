-- 0170_routine_occurrence_deadline.sql
-- Persist per-occurrence execution deadlines so crash recovery restores timeout
-- supervision for already-dispatched Routine turns without re-submitting them.

ALTER TABLE routine_occurrences
  ADD COLUMN IF NOT EXISTS execution_deadline_at TIMESTAMPTZ;
