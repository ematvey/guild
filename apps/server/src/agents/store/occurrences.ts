// Occurrence records for Member-triggered Routine runs and historical reads.
import type { PlatformPool, PoolClient } from "../../platform/db.js";

type Db = PlatformPool | PoolClient;

export async function claimOccurrence(db: Db, occurrenceId: string): Promise<boolean> {
  const updated = await db.query(
    `UPDATE agent_routine_occurrences
     SET status = 'claimed', attempts = attempts + 1, claimed_at = now()
     WHERE id = $1 AND status = 'pending'`,
    [occurrenceId],
  );
  return (updated.rowCount ?? 0) > 0;
}

export async function linkOccurrenceRun(pool: PlatformPool, occurrenceId: string, runId: string): Promise<void> {
  await pool.query("UPDATE agent_routine_occurrences SET run_id = $2 WHERE id = $1", [occurrenceId, runId]);
}

export async function failClaim(pool: PlatformPool, occurrenceId: string, error: string): Promise<boolean> {
  const updated = await pool.query(
    `UPDATE agent_routine_occurrences SET status = 'failed', last_error = $2
     WHERE id = $1 AND status = 'claimed'`,
    [occurrenceId, error],
  );
  return (updated.rowCount ?? 0) > 0;
}

export async function deleteOtherPending(pool: PlatformPool, routineId: string, keepId: string): Promise<void> {
  await pool.query(
    `DELETE FROM agent_routine_occurrences
     WHERE routine_id = $1 AND id <> $2 AND status = 'pending'`,
    [routineId, keepId],
  );
}
