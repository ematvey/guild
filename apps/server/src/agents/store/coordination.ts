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

export function captureCoordinationSource<T extends QueryResultRow>(db: Database, values: unknown[]) {
  return db.query<T>(
    `INSERT INTO agent_coordination_inputs(
       agent_id,user_id,source_thread_id,kind,content,source_name,source_key,source_policy,wake,delivered_at,
       decision,decision_reason)
     VALUES($1,$2,$3,'candidate',$4,$5,$6,$7,$8,
       CASE WHEN NOT $8::boolean THEN now() END,
       CASE WHEN NOT $8::boolean THEN 'ignored' END,
       CASE WHEN NOT $8::boolean THEN $9 END)
     ON CONFLICT (agent_id,source_name,source_key) WHERE source_name IS NOT NULL
       DO UPDATE SET source_key=EXCLUDED.source_key
     RETURNING id,decision`,
    values,
  );
}

export function setCoordinationPaused(db: Database, values: unknown[]) {
  return db.query(
    `INSERT INTO agent_coordination_state(agent_id,paused_at,reflection_started_at)
     VALUES($1,CASE WHEN $2::boolean THEN now() END,now())
     ON CONFLICT (agent_id) DO UPDATE SET
       paused_at=CASE WHEN $2::boolean THEN COALESCE(agent_coordination_state.paused_at,now()) END`,
    values,
  );
}

export function coordinationPaused<T extends QueryResultRow>(db: Database, values: unknown[]) {
  return db.query<T>(`SELECT paused_at FROM agent_coordination_state WHERE agent_id=$1`, values);
}

export function reevaluateSourceCandidate(db: Database, values: unknown[]) {
  return db.query(
    `UPDATE agent_coordination_inputs i SET decision=NULL,decision_reason=NULL,matched_rule=NULL,
       source_policy=$4,evaluation_request_id=gen_random_uuid(),source_thread_id=COALESCE(i.source_thread_id,$5),
       wake=true,delivered_at=NULL,due_at=now(),lease_until=NULL,reflected_at=NULL
     FROM agents a WHERE i.id=$1 AND i.agent_id=$2 AND i.user_id=$3 AND a.id=i.agent_id
       AND i.kind='candidate' AND i.decision IN ('ignored','would_accept','unavailable')
       AND i.content<>'' AND ($4::jsonb->'sources') ? i.source_name
       AND $4::jsonb=a.resources #> '{assistant,admission}'`,
    values,
  );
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
            (i.user_id=$2 AND (i.accepted_scope IS NOT NULL OR i.attached_thread_id IS NOT NULL)
             AND (i.launch_error IS NOT NULL OR COALESCE(r.finished_at IS NOT NULL
               AND (r.status='failed' OR r.work_report_state IN ('blocked','failed')),false))
             AND NOT EXISTS (
               SELECT 1 FROM agent_threads t JOIN agent_runs active ON active.thread_id=t.id
               WHERE (t.source_input_id=i.id OR t.id=i.attached_thread_id) AND (t.closed_at IS NOT NULL OR active.status IN ('queued','running'))
             )) AS retryable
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

export function retryCoordinationWork(db: Database, values: unknown[]) {
  return db.query(
    `UPDATE agent_coordination_inputs i
     SET launch_attempt=i.launch_attempt+1, launch_due_at=now(), launched_run_id=NULL, launch_error=NULL,
         attached_request_id=CASE WHEN i.attached_thread_id IS NOT NULL THEN gen_random_uuid() END
     WHERE i.id=$1 AND i.agent_id=$2 AND i.user_id=$3
       AND (i.accepted_scope IS NOT NULL OR i.attached_thread_id IS NOT NULL)
       AND (i.launch_error IS NOT NULL OR EXISTS (
         SELECT 1 FROM agent_runs r WHERE r.id=i.launched_run_id AND r.finished_at IS NOT NULL
           AND (r.status='failed' OR r.work_report_state IN ('blocked','failed'))
       ))
       AND NOT EXISTS (
         SELECT 1 FROM agent_threads t JOIN agent_runs r ON r.thread_id=t.id
         WHERE (t.source_input_id=i.id OR t.id=i.attached_thread_id) AND (t.closed_at IS NOT NULL OR r.status IN ('queued','running'))
       )
     RETURNING launch_attempt`,
    values,
  );
}
