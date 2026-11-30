// The scheduler's occurrence rows: due routines, the SKIP LOCKED claim,
// the settle transitions of a claimed occurrence, and the routine updates a
// settle or a manual run makes. Every transition is guarded by status so a
// second process racing the same row writes nothing.

import type { PlatformPool, PoolClient } from "../../platform/db.js";
import { utcText } from "../../platform/time.js";
import type { AgentRoutineKind } from "../types.js";

type Db = PlatformPool | PoolClient;

export interface DueRoutine {
  id: string;
  agent_id: string;
}

/** An occurrence with its routine, agent and linked run. */
export interface ClaimedOccurrence {
  id: string;
  routine_id: string;
  agent_id: string;
  org_id: string;
  owner_user_id: string;
  created_by_user_id: string | null;
  model: string;
  routine_name: string;
  prompt: string;
  kind: AgentRoutineKind;
  scheduled_for: string;
  attempts: number;
  run_id: string | null;
  last_failed_at: string | null;
  last_error: string | null;
  run_status: string | null;
  run_error: string | null;
  run_finished_at: string | null;
}

const OCCURRENCE_SELECT = `SELECT o.id, o.routine_id, r.agent_id, a.org_id, a.owner_user_id, r.created_by_user_id, a.model,
                r.name AS routine_name, r.prompt, r.kind,
                ${utcText("o.scheduled_for")} AS scheduled_for, o.attempts, o.run_id, o.last_error,
                ${utcText("o.last_failed_at")} AS last_failed_at,
                run.status AS run_status, run.error_message AS run_error,
                ${utcText("run.finished_at")} AS run_finished_at
         FROM agent_routine_occurrences o
         JOIN agent_routines r ON r.id = o.routine_id
         JOIN agents a ON a.id = r.agent_id
         LEFT JOIN agent_runs run ON run.id = o.run_id`;

/** Enabled routines of active agents whose next_run_at is due. */
export async function dueRoutines(pool: PlatformPool, now: string): Promise<DueRoutine[]> {
  const res = await pool.query<DueRoutine>(
    `SELECT r.id, r.agent_id
     FROM agent_routines r
     JOIN agents a ON a.id = r.agent_id
     WHERE r.enabled AND r.next_run_at IS NOT NULL AND r.next_run_at <= $1::timestamptz
       AND a.status = 'active'`,
    [now],
  );
  return res.rows;
}

/** Sets the routine's next_run_at (null: nothing scheduled). */
export async function setNextRunAt(pool: PoolClient, routineId: string, nextRunAt: string | null): Promise<void> {
  if (nextRunAt === null) {
    await pool.query("UPDATE agent_routines SET next_run_at = NULL, updated_at = now() WHERE id = $1", [routineId]);
    return;
  }
  await pool.query("UPDATE agent_routines SET next_run_at = $2::timestamptz, updated_at = now() WHERE id = $1", [
    routineId,
    nextRunAt,
  ]);
}

/** Locks every due pending occurrence of an enabled routine on an active
 *  agent (SKIP LOCKED), grouped by routine with the latest first. Runs
 *  inside the caller's transaction. */
export async function lockDuePending(client: PoolClient, now: string): Promise<ClaimedOccurrence[]> {
  const res = await client.query<ClaimedOccurrence>(
    `${OCCURRENCE_SELECT}
         WHERE o.status = 'pending' AND o.scheduled_for <= $1::timestamptz
           AND r.enabled AND a.status = 'active'
         ORDER BY o.routine_id, o.scheduled_for DESC, o.id DESC
         FOR UPDATE OF o SKIP LOCKED`,
    [now],
  );
  return res.rows;
}

/** Marks the routine's unattempted pending occurrences before `scheduledFor` skipped. */
export async function skipOlderPending(db: Db, routineId: string, scheduledFor: string): Promise<void> {
  await db.query(
    `UPDATE agent_routine_occurrences SET status = 'skipped'
     WHERE routine_id = $1 AND status = 'pending' AND attempts = 0 AND scheduled_for < $2::timestamptz`,
    [routineId, scheduledFor],
  );
}

/** Returns the claim won by this transaction. A new attempt owns no earlier Run. */
export async function claimOccurrence(db: PoolClient, occurrenceId: string): Promise<ClaimedOccurrence | null> {
  const updated = await db.query(
    `UPDATE agent_routine_occurrences
     SET status = 'claimed', attempts = attempts + 1, claimed_at = now(), run_id = NULL
     WHERE id = $1 AND status = 'pending'`,
    [occurrenceId],
  );
  if (updated.rowCount !== 1) return null;
  const result = await db.query<ClaimedOccurrence>(`${OCCURRENCE_SELECT} WHERE o.id = $1`, [occurrenceId]);
  return result.rows[0]!;
}

/** Linked claims and expired launches, with their current attempt and Run state. */
export async function claimedOccurrences(pool: PlatformPool, leaseSeconds: number): Promise<ClaimedOccurrence[]> {
  const res = await pool.query<ClaimedOccurrence>(
    `${OCCURRENCE_SELECT} WHERE o.status = 'claimed'
       AND (o.run_id IS NOT NULL OR o.claimed_at IS NULL OR o.claimed_at <= now() - make_interval(secs => $1))`,
    [leaseSeconds],
  );
  return res.rows;
}

/** Settle only the attempt and Run observed by the caller. A reclaimed attempt
 *  cannot be completed by its former worker, even before the new Run is linked. */
export async function settleClaim(
  db: Db,
  row: ClaimedOccurrence,
  status: "pending" | "done" | "skipped" | "failed",
  error: string | null = null,
): Promise<boolean> {
  const changed = await db.query(
    `UPDATE agent_routine_occurrences SET status = $2, last_error = $3,
         last_failed_at = CASE WHEN $3::text IS NULL THEN NULL ELSE now() END
     WHERE id = $1 AND status = 'claimed' AND attempts = $4 AND run_id IS NOT DISTINCT FROM $5::uuid`,
    [row.id, status, error, row.attempts, row.run_id],
  );
  return changed.rowCount === 1;
}

/** A finished one-shot routine is disabled and its pending occurrences dropped. */
export async function retireOnceRoutine(client: PoolClient, routineId: string): Promise<void> {
  await client.query(
    `UPDATE agent_routines SET enabled = false, next_run_at = NULL, updated_at = now() WHERE id = $1`,
    [routineId],
  );
  await client.query(`DELETE FROM agent_routine_occurrences WHERE routine_id = $1 AND status = 'pending'`, [routineId]);
}

/** Only the current attempt can attach a Run and proceed to submit its Turn. */
export async function linkOccurrenceRun(pool: PlatformPool, row: ClaimedOccurrence, runId: string): Promise<void> {
  const changed = await pool.query(
    `UPDATE agent_routine_occurrences SET run_id = $3
     WHERE id = $1 AND status = 'claimed' AND attempts = $2 AND run_id IS NULL`,
    [row.id, row.attempts, runId],
  );
  if (changed.rowCount !== 1) throw new Error("the routine occurrence is no longer claimed by this attempt");
}

/** The routine's latest `limit` occurrence statuses, newest first. */
export async function recentOccurrenceStatuses(pool: Db, routineId: string, limit: number): Promise<string[]> {
  const res = await pool.query<{ status: string }>(
    `SELECT status FROM agent_routine_occurrences
     WHERE routine_id = $1 ORDER BY scheduled_for DESC, id DESC LIMIT $2`,
    [routineId, limit],
  );
  return res.rows.map((row) => row.status);
}

/** Disables an enabled routine; false when it was already disabled. */
export async function disableRoutine(pool: Db, routineId: string): Promise<boolean> {
  const disabled = await pool.query(
    `UPDATE agent_routines SET enabled = false, next_run_at = NULL, updated_at = now()
     WHERE id = $1 AND enabled
     RETURNING id`,
    [routineId],
  );
  return (disabled.rowCount ?? 0) > 0;
}

/** Drops the routine's pending occurrences other than `keepId`. */
export async function deleteOtherPending(pool: Db, routineId: string, keepId: string): Promise<void> {
  await pool.query(
    `DELETE FROM agent_routine_occurrences
     WHERE routine_id = $1 AND id <> $2 AND status = 'pending'`,
    [routineId, keepId],
  );
}
