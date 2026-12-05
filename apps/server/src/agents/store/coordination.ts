// Durable coordination, provenance and maintenance records. SQL stays in the Agent data-access lane.
import type { CoordinationOutcome, CoordinationSnapshot } from "@guild/wire/rest";
import type { QueryResultRow } from "pg";
import type { PlatformPool, PoolClient } from "../../platform/db.js";
type Database = PlatformPool | PoolClient;

export function findCoordinationThread<T extends QueryResultRow = QueryResultRow>(db: Database, values: unknown[]) {
  return db.query<T>(
    `SELECT id FROM agent_threads WHERE agent_id = $1 AND execution_role = $2 AND ($2 = 'coordinator' OR user_id = $3)`,
    values,
  );
}

export function coordinationPaused<T extends QueryResultRow>(db: Database, values: unknown[]) {
  return db.query<T>(`SELECT paused_at FROM agent_coordination_state WHERE agent_id=$1`, values);
}

export async function coordinationSnapshot(db: Database, agentId: string, viewerId: string, admin: boolean): Promise<CoordinationSnapshot> {
  const [outcomes, paused] = await Promise.all([
    listCoordinationOutcomes(db, [agentId, viewerId, admin]),
    coordinationPaused<{ paused_at: Date | null }>(db, [agentId]),
  ]);
  return { paused: paused.rows[0]?.paused_at != null, outcomes: outcomes.rows };
}

function listCoordinationOutcomes(db: Database, values: unknown[]) {
  return db.query<CoordinationOutcome>(
    `SELECT i.id,i.kind,i.source_name,i.source_key,i.created_at::text,i.delivered_at::text,i.reply_due_at IS NOT NULL AS reply_queued,
            i.reply_missing,i.reply_delivered_at::text,i.reply_failed_at::text,i.decision,i.decision_reason,i.matched_rule,
            i.accepted_scope,r.id AS launched_run_id,i.launch_error,r.status AS run_status,r.work_report_state,
            r.work_report_summary,r.work_report_question, CASE WHEN i.user_id=$2 THEN origin.chat_id END AS source_chat_id,
            CASE WHEN i.user_id=$2 THEN worker.chat_id END AS worker_chat_id,
            i.user_id=$2 AS owned,
            false AS retryable
     FROM agent_coordination_inputs i
     LEFT JOIN agent_runs r ON r.id=COALESCE(i.launched_run_id,i.followup_run_id)
     LEFT JOIN agent_threads origin ON origin.id=i.source_thread_id AND origin.user_id=i.user_id
     LEFT JOIN agent_threads worker ON worker.id=r.thread_id AND worker.user_id=i.user_id
     WHERE i.agent_id=$1 AND ($3::boolean OR i.user_id=$2)
       AND i.kind IN ('request','candidate','work_followup')
     ORDER BY i.seq DESC LIMIT 100`,
    values,
  );
}
