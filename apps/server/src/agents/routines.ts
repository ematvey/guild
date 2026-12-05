// Agent routines: durable cron/one-shot definitions plus their occurrence
// rows. A routine is owned by one agent. Occurrences are keyed by Routine
// and scheduled instant.
// Interval sugar is normalized to a five-field cron expression so every
// schedule has one representation in the database.

import { ApiError } from "../platform/errors.js";
import { withTransaction, type PlatformPool, type PoolClient } from "../platform/db.js";
import {
  deleteRoutineRow,
  insertOccurrence,
  insertRoutine,
  selectRoutine,
  writeRoutineDetails,
} from "./store/routines.js";
import type { AgentRoutine, AgentRoutineDelivery, AgentRoutineKind, AgentRoutineOccurrence } from "./types.js";

export { listOccurrences, listRoutines } from "./store/routines.js";

export const DEFAULT_ROUTINE_TIMEZONE = "UTC";

export interface CreateRoutineInput {
  id?: string;
  created_by_user_id: string;
  name: string;
  kind: AgentRoutineKind;
  schedule?: string | null;
  timezone?: string | null;
  run_at?: string | null;
  prompt: string;
  delivery?: AgentRoutineDelivery | null;
  enabled?: boolean;
}

export interface UpdateRoutineInput {
  name?: string;
  kind?: AgentRoutineKind;
  schedule?: string | null;
  timezone?: string | null;
  run_at?: string | null;
  prompt?: string;
  delivery?: AgentRoutineDelivery | null;
  enabled?: boolean;
}

export function isValidTimeZone(timezone: string): boolean {
  try {
    new Intl.DateTimeFormat("en-US", { timeZone: timezone }).format();
    return true;
  } catch {
    return false;
  }
}

function parseIntervalMinutes(raw: string): number | null {
  const text = raw
    .trim()
    .toLowerCase()
    .replace(/^every\s+/, "");
  const match = /^(\d+)\s*(m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days)$/.exec(text);
  if (match === null) return null;
  const amount = Number(match[1]);
  if (!Number.isFinite(amount) || amount < 1) {
    throw ApiError.badRequest("interval must be at least 1 minute");
  }
  const unit = match[2]!;
  if (unit.startsWith("m")) {
    if (amount > 59) throw ApiError.badRequest("minute interval must be 1–59");
    return amount;
  }
  if (unit.startsWith("h")) {
    if (amount > 23) throw ApiError.badRequest("hour interval must be 1–23");
    return amount * 60;
  }
  if (amount > 1) throw ApiError.badRequest("day interval must be 1");
  return amount * 24 * 60;
}

function intervalCron(minutes: number): string {
  if (minutes < 60) return `*/${minutes} * * * *`;
  const hours = minutes / 60;
  if (hours === 24) return "0 0 * * *";
  return hours === 1 ? "0 * * * *" : `0 */${hours} * * *`;
}

/** Normalizes interval sugar to the five-field format accepted by kagent. */
export function normalizeRoutineSchedule(raw: string): string {
  const schedule = raw.trim();
  if (schedule === "") throw ApiError.badRequest("schedule must not be empty");
  const minutes = parseIntervalMinutes(schedule);
  if (minutes !== null) return intervalCron(minutes);
  if (schedule.split(/\s+/).length !== 5) {
    throw ApiError.badRequest("cron schedule must have five fields");
  }
  return schedule;
}

function parseRunAt(raw: string): Date {
  const date = new Date(raw);
  if (Number.isNaN(date.getTime())) throw ApiError.badRequest("run_at must be an ISO timestamp");
  return date;
}

function cleanName(raw: string): string {
  const name = raw.trim();
  if (name === "") throw ApiError.badRequest("name must not be empty");
  return name;
}

function cleanPrompt(raw: string): string {
  const prompt = raw.trim();
  if (prompt === "") throw ApiError.badRequest("prompt must not be empty");
  return prompt;
}

function cleanDelivery(raw: string | null | undefined, fallback: AgentRoutineDelivery): AgentRoutineDelivery {
  if (raw === undefined || raw === null) return fallback;
  if (raw !== "thread" && raw !== "new_chat") throw ApiError.badRequest("delivery must be thread or new_chat");
  return raw;
}

function cleanTimezone(raw: string | null | undefined): string {
  const timezone = (raw ?? DEFAULT_ROUTINE_TIMEZONE).trim() || DEFAULT_ROUTINE_TIMEZONE;
  if (!isValidTimeZone(timezone)) throw ApiError.badRequest(`invalid timezone: ${timezone}`);
  return timezone;
}

export async function getRoutine(pool: PlatformPool, agentId: string, routineId: string): Promise<AgentRoutine> {
  const routine = await selectRoutine(pool, agentId, routineId);
  if (routine === null) throw ApiError.notFound("no such routine");
  return routine;
}

export function routineFields(input: CreateRoutineInput, nativeSchedule?: string) {
  const kind = input.kind;
  if (kind !== "cron" && kind !== "once") throw ApiError.badRequest("kind must be cron or once");
  const timezone = cleanTimezone(input.timezone);
  const enabled = input.enabled ?? true;
  const name = cleanName(input.name);
  const prompt = cleanPrompt(input.prompt);
  const schedule = kind === "cron" ? nativeSchedule ?? normalizeRoutineSchedule(input.schedule ?? "") : null;
  const runAt = kind === "once" ? parseRunAt(input.run_at ?? "").toISOString() : null;
  return { name, prompt, kind, timezone, enabled, schedule, run_at: runAt,
    delivery: cleanDelivery(input.delivery, "thread") };
}

export async function createRoutine(
  pool: PlatformPool,
  agentId: string,
  input: CreateRoutineInput,
): Promise<AgentRoutine> {
  const fields = routineFields(input);
  return insertRoutine(pool, agentId, {
    ...fields,
    id: input.id,
    created_by_user_id: input.created_by_user_id,
    next_run_at: fields.enabled ? fields.run_at : null,
  });
}

export async function updateRoutine(
  pool: PlatformPool,
  agentId: string,
  routineId: string,
  patch: UpdateRoutineInput,
): Promise<AgentRoutine> {
  return withTransaction(pool, async (client) => {
    const existing = await selectRoutine(client, agentId, routineId, true);
    if (existing === null) throw ApiError.notFound("no such routine");
    const { name, prompt, delivery, ...timing } = patch;
    const editsTiming = Object.values(timing).some((value) => value !== undefined);
    if (editsTiming || (existing.schedule_managed_by && (name !== undefined || prompt !== undefined))) {
      throw ApiError.conflict("managed_schedule", existing.schedule_managed_by
        ? "Edit this schedule through kagent"
        : "This historical Routine has no active schedule");
    }
    if (name === undefined && prompt === undefined && delivery === undefined) return existing;
    return writeRoutineDetails(client, agentId, routineId,
      cleanDelivery(delivery, existing.delivery),
      name === undefined ? existing.name : cleanName(name),
      prompt === undefined ? existing.prompt : cleanPrompt(prompt),
    );
  });
}

export async function deleteRoutine(pool: PlatformPool, agentId: string, routineId: string): Promise<void> {
  await withTransaction(pool, async (db) => {
    const routine = await selectRoutine(db, agentId, routineId, true);
    if (!routine) throw ApiError.notFound("no such routine");
    if (routine.schedule_managed_by === "kagent") throw ApiError.conflict("managed_schedule", "Delete this schedule in the kagent configuration");
    await deleteRoutineRow(db, agentId, routineId);
  });
}

/** Inserts one occurrence. `(routine_id, scheduled_for)` is the idempotency
 *  key; a repeated insert returns the existing row. */
export async function createOccurrence(
  pool: PlatformPool | PoolClient,
  routineId: string,
  scheduledFor: Date | string,
): Promise<AgentRoutineOccurrence> {
  const when = typeof scheduledFor === "string" ? new Date(scheduledFor) : scheduledFor;
  if (Number.isNaN(when.getTime())) throw ApiError.badRequest("scheduled_for must be an ISO timestamp");
  return insertOccurrence(pool, routineId, when.toISOString());
}
