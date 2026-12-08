// Routine definition and kagent schedule projection.

import type { PlatformPool, PoolClient } from "../../platform/db.js";
import { pgTimestampToRfc3339, utcText, uuidv7 } from "../../platform/time.js";
import type {
  AgentRoutine,
  AgentRoutineDelivery,
  AgentRoutineKind,
} from "../types.js";

const ROUTINE_COLUMNS = `r.id, r.agent_id, r.created_by_user_id, r.name, r.kind, r.schedule, r.timezone,
  ${utcText("r.run_at")} AS run_at, r.prompt, r.context, r.delivery, r.kagent_schedule_id,
  CASE WHEN r.kagent_schedule_id IS NULL THEN r.enabled ELSE NOT COALESCE(r.kagent_schedule_paused, true) END AS enabled,
  ${utcText("(CASE WHEN r.kagent_schedule_id IS NULL THEN r.next_run_at ELSE r.kagent_next_execution_at END)")} AS next_run_at,
  ${utcText("r.created_at")} AS created_at, ${utcText("r.updated_at")} AS updated_at`;

export function toRoutine(row: Record<string, unknown>): AgentRoutine {
  return {
    id: row.id as string,
    agent_id: row.agent_id as string,
    created_by_user_id: (row.created_by_user_id as string | null) ?? null,
    name: row.name as string,
    kind: row.kind as AgentRoutineKind,
    schedule: (row.schedule as string | null) ?? null,
    timezone: row.timezone as string,
    run_at: row.run_at === null || row.run_at === undefined ? null : pgTimestampToRfc3339(row.run_at as string),
    prompt: row.prompt as string,
    context: "isolated",
    delivery: row.delivery === "new_chat" ? "new_chat" : "thread",
    ...(row.kagent_schedule_id ? { schedule_managed_by: "kagent" as const } : {}),
    enabled: Boolean(row.enabled),
    next_run_at:
      row.next_run_at === null || row.next_run_at === undefined
        ? null
        : pgTimestampToRfc3339(row.next_run_at as string),
    created_at: pgTimestampToRfc3339(row.created_at as string),
    updated_at: pgTimestampToRfc3339(row.updated_at as string),
  };
}

/** A routine's validated fields as written. */
export interface RoutineFields {
  name: string;
  kind: AgentRoutineKind;
  schedule: string | null;
  timezone: string;
  run_at: string | null;
  prompt: string;
  delivery: AgentRoutineDelivery;
  enabled: boolean;
  next_run_at: string | null;
}

export async function listRoutines(pool: PlatformPool, agentId: string): Promise<AgentRoutine[]> {
  const res = await pool.query<Record<string, unknown>>(
    `SELECT ${ROUTINE_COLUMNS} FROM agent_routines r
     WHERE r.agent_id = $1 AND r.kagent_schedule_deleted_at IS NULL ORDER BY r.created_at DESC, r.id DESC`,
    [agentId],
  );
  return res.rows.map(toRoutine);
}

/** One routine of an agent, or null. */
export async function selectRoutine(
  pool: PlatformPool | PoolClient,
  agentId: string,
  routineId: string,
  lock = false,
): Promise<AgentRoutine | null> {
  const res = await pool.query<Record<string, unknown>>(
    `SELECT ${ROUTINE_COLUMNS} FROM agent_routines r
     WHERE r.agent_id = $1 AND r.id = $2${lock ? " FOR UPDATE" : ""}`,
    [agentId, routineId],
  );
  const row = res.rows[0];
  return row === undefined ? null : toRoutine(row);
}

export async function insertRoutine(
  pool: PlatformPool,
  agentId: string,
  fields: RoutineFields & { created_by_user_id: string; id?: string; kagent_schedule_id?: string },
): Promise<AgentRoutine> {
  const res = await pool.query<Record<string, unknown>>(
    `WITH r AS (
       INSERT INTO agent_routines
         (id, agent_id, created_by_user_id, name, kind, schedule, timezone, run_at, prompt, context, enabled, next_run_at,
          delivery, kagent_schedule_id, kagent_schedule_paused, kagent_next_execution_at)
       VALUES ($1, $2, $3, $4, $5, $6, $7, $8::timestamptz, $9, 'isolated', $10, $11::timestamptz, $12,
               $13::uuid, CASE WHEN $13::uuid IS NOT NULL THEN NOT $10::boolean END,
               CASE WHEN $13::uuid IS NOT NULL THEN $11::timestamptz END)
       ON CONFLICT (id) DO UPDATE SET id = EXCLUDED.id
       RETURNING *)
     SELECT ${ROUTINE_COLUMNS} FROM r`,
    [
      fields.id ?? uuidv7(),
      agentId,
      fields.created_by_user_id,
      fields.name,
      fields.kind,
      fields.schedule,
      fields.timezone,
      fields.run_at,
      fields.prompt,
      fields.enabled,
      fields.next_run_at,
      fields.delivery,
      fields.kagent_schedule_id ?? null,
    ],
  );
  return toRoutine(res.rows[0]!);
}

/** Deletes one routine; false when the agent has no such routine. */
export async function deleteRoutineRow(pool: PlatformPool | PoolClient, agentId: string, routineId: string): Promise<boolean> {
  const res = await pool.query("DELETE FROM agent_routines WHERE agent_id = $1 AND id = $2", [agentId, routineId]);
  return res.rowCount !== 0;
}

export interface UnlinkedRoutineSchedule {
  id: string;
  agent_id: string;
  personal: boolean;
  org_id: string;
  user_id: string;
  name: string;
  schedule: string;
  timezone: string;
  prompt: string;
  enabled: boolean;
}

export async function unlinkedRecurringRoutines(
  pool: PlatformPool, orgId: string, userId: string, routineId?: string,
): Promise<UnlinkedRoutineSchedule[]> {
  const { rows } = await pool.query<UnlinkedRoutineSchedule>(
    `SELECT r.id, a.id AS agent_id, a.is_personal AS personal, a.org_id,
            COALESCE(r.created_by_user_id, a.owner_user_id) AS user_id,
            r.name, r.schedule, r.timezone, r.prompt, r.enabled
       FROM agent_routines r
       JOIN agents a ON a.id = r.agent_id
       WHERE r.kagent_schedule_id IS NULL
         AND r.kagent_schedule_deleted_at IS NULL
         AND r.kind = 'cron'
         AND r.schedule IS NOT NULL
         AND a.org_id = $1
         AND a.status = 'active'
         AND COALESCE(r.created_by_user_id, a.owner_user_id) = $2
         AND ($3::uuid IS NULL OR r.id = $3)
       ORDER BY r.created_at ASC, r.id ASC`,
    [orgId, userId, routineId ?? null],
  );
  return rows;
}

export async function linkRoutineSchedule(
  pool: PlatformPool,
  routineId: string,
  agentId: string,
  scheduleId: string,
  paused: boolean,
  nextRunAt: Date | null,
): Promise<AgentRoutine | null> {
  const { rows } = await pool.query<Record<string, unknown>>(
    `WITH r AS (
       UPDATE agent_routines
          SET kagent_schedule_id = $3::uuid,
              kagent_schedule_paused = $4::boolean,
              kagent_next_execution_at = $5::timestamptz,
              updated_at = now()
        WHERE id = $1 AND agent_id = $2 AND kagent_schedule_id IS NULL
        RETURNING *
     ) SELECT ${ROUTINE_COLUMNS} FROM r`,
    [routineId, agentId, scheduleId, paused, nextRunAt],
  );
  return rows[0] ? toRoutine(rows[0]) : null;
}

export interface LinkedRoutineSchedule {
  id: string;
  schedule_id: string;
  agent_id: string;
  personal: boolean;
  org_id: string;
  user_id: string;
}

export async function linkedRoutineSchedules(pool: PlatformPool, routineId?: string): Promise<LinkedRoutineSchedule[]> {
  const { rows } = await pool.query<LinkedRoutineSchedule>(
    `SELECT r.id, r.kagent_schedule_id AS schedule_id, a.id AS agent_id, a.is_personal AS personal, a.org_id,
            COALESCE(r.created_by_user_id, a.owner_user_id) AS user_id
       FROM agent_routines r
       JOIN agents a ON a.id = r.agent_id
       WHERE r.kagent_schedule_id IS NOT NULL AND ($1::uuid IS NULL OR r.id = $1)`,
    [routineId ?? null],
  );
  return rows;
}

export async function writeRoutineDetails(
  db: PoolClient, agentId: string, routineId: string, delivery: AgentRoutineDelivery, name: string, prompt: string,
): Promise<AgentRoutine> {
  const { rows } = await db.query<Record<string, unknown>>(
    `WITH r AS (
       UPDATE agent_routines SET delivery = $3, name = $4, prompt = $5, updated_at = now()
       WHERE agent_id = $1 AND id = $2 RETURNING *
     ) SELECT ${ROUTINE_COLUMNS} FROM r`,
    [agentId, routineId, delivery, name, prompt],
  );
  return toRoutine(rows[0]!);
}

/** A changed upstream snapshot enters the existing Routine NOTIFY path. */
export async function projectRoutineSchedule(
  pool: PlatformPool, link: LinkedRoutineSchedule, paused: boolean, next: Date | null,
  config?: { name: string; schedule: string; timeZone: string; prompt: string },
  deletedAt?: Date | null,
): Promise<void> {
  await pool.query(
    `UPDATE agent_routines r
       SET kagent_schedule_paused = CASE WHEN $11::timestamptz IS NOT NULL THEN true ELSE $3 END,
           kagent_next_execution_at = CASE WHEN $11::timestamptz IS NULL THEN $4::timestamptz END,
           kagent_schedule_deleted_at = $11::timestamptz,
           name = COALESCE($7, r.name), schedule = COALESCE($8, r.schedule),
           timezone = COALESCE($9, r.timezone), prompt = COALESCE($10, r.prompt)
     FROM agents a
     WHERE r.id = $1 AND r.kagent_schedule_id = $2 AND a.id = r.agent_id AND a.org_id = $5
       AND COALESCE(r.created_by_user_id, a.owner_user_id) = $6
       AND r.kagent_schedule_deleted_at IS NULL
       AND ($11::timestamptz IS NOT NULL OR
            (r.kagent_schedule_paused, r.kagent_next_execution_at, r.name, r.schedule, r.timezone, r.prompt)
           IS DISTINCT FROM ($3::boolean, $4::timestamptz, COALESCE($7, r.name), COALESCE($8, r.schedule),
                             COALESCE($9, r.timezone), COALESCE($10, r.prompt)))`,
    [link.id, link.schedule_id, paused, next, link.org_id, link.user_id,
      config?.name || null, config?.schedule || null, config?.timeZone || null, config?.prompt || null, deletedAt ?? null],
  );
}
