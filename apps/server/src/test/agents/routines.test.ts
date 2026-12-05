// Routine definitions and occurrences: interval normalization, five-field
// cron validation, DST-aware next occurrences, CRUD next_run_at maintenance,
// idempotent occurrence identity and the pending-reminder cap.

import { randomUUID } from "node:crypto";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import type { UserRow } from "../../platform/store/identity.js";
import { linkedRoutineSchedules, projectRoutineSchedule } from "../../agents/store/routines.js";
import { AgentStore } from "../../agents/store.js";
import { ChatStore } from "../../platform/store/chats.js";
import {
  createOccurrence,
  createRoutine,
  deleteRoutine,
  getRoutine,
  normalizeRoutineSchedule,
  updateRoutine,
} from "../../agents/routines.js";
import { createAgentsTestEnv } from "./harness.js";
import type { HubTestEnv } from "../support/hub-env.js";

describe("routine schedule parsing", () => {
  it("normalizes interval sugar to five-field cron", () => {
    expect(normalizeRoutineSchedule("15m")).toBe("*/15 * * * *");
    expect(normalizeRoutineSchedule("every 15m")).toBe("*/15 * * * *");
    expect(normalizeRoutineSchedule("1h")).toBe("0 * * * *");
    expect(normalizeRoutineSchedule("2h")).toBe("0 */2 * * *");
    expect(normalizeRoutineSchedule("1d")).toBe("0 0 * * *");
  });

  it("rejects schedules outside the five-field format and sub-minute intervals", () => {
    expect(() => normalizeRoutineSchedule("every 30s")).toThrow(/five fields/);
    expect(() => normalizeRoutineSchedule("* * * * * *")).toThrow(/five fields/);
  });
});

const env: HubTestEnv | null = await createAgentsTestEnv();
const dbDescribe = env === null ? describe.skip : describe;

dbDescribe("routine store", () => {
  let store: AgentStore;
  let owner: UserRow;
  let orgId: string;
  let agentId: string;

  beforeAll(async () => {
    if (env === null) return;
    store = new AgentStore({ pool: env.db, chats: new ChatStore(env.db) });
    orgId = randomUUID();
    await env.db.query("INSERT INTO orgs (id, name) VALUES ($1, 'agents-routines-org')", [orgId]);
    const id = randomUUID();
    const res = await env.db.query(
      `INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
       VALUES ($1, $2, 'agents-routines@example.test', '', 'member', 'managed')
       RETURNING id, org_id, email, role, identity_type`,
      [id, orgId],
    );
    owner = {
      ...(res.rows[0] as Omit<UserRow, "display_name" | "avatar_url" | "onboarded_at">),
      display_name: null,
      avatar_url: null,
      onboarded_at: null,
    };
    agentId = (await store.create(owner, { name: "Scheduler", model: "GLM-Test" })).id;
  }, 60_000);

  afterAll(async () => {
    await env?.cleanup();
  });

  it("retains historical Routine data and allows changing delivery", async () => {
    const routine = await createRoutine(env!.db, agentId, {
      created_by_user_id: owner.id,
      name: "Quarter hour",
      kind: "cron",
      schedule: "every 15m",
      timezone: "Europe/Berlin",
      prompt: "Check the inbox.",
    });
    expect(routine.schedule).toBe("*/15 * * * *");
    expect(routine.next_run_at).toBeNull();
    expect(routine.enabled).toBe(true);

    await expect(updateRoutine(env!.db, agentId, routine.id, { schedule: "1h" }))
      .rejects.toMatchObject({ status: 409 });
    const updated = await updateRoutine(env!.db, agentId, routine.id, { delivery: "new_chat", name: "Renamed" });
    expect(updated).toMatchObject({ name: "Renamed", schedule: routine.schedule, delivery: "new_chat", next_run_at: null });

    expect((await store.runs.listRoutines(agentId)).map((item) => item.id)).toContain(routine.id);
    const run = await store.runs.createRun({
      agent_id: agentId,
      user_id: owner.id,
      routine_id: routine.id,
      trigger: "routine",
      status: "succeeded",
      summary: "Ran the check",
    });
    const listed = (await store.runs.listRoutines(agentId)).find((item) => item.id === routine.id);
    expect(listed?.last_run?.id).toBe(run.id);
    expect((await getRoutine(env!.db, agentId, routine.id)).id).toBe(routine.id);
    await deleteRoutine(env!.db, agentId, routine.id);
    await expect(getRoutine(env!.db, agentId, routine.id)).rejects.toMatchObject({ status: 404 });
  });

  it("creates a once routine whose next run is its run_at", async () => {
    const runAt = new Date(Date.now() + 60 * 60 * 1000).toISOString();
    const routine = await createRoutine(env!.db, agentId, {
      created_by_user_id: owner.id,
      name: "One shot",
      kind: "once",
      run_at: runAt,
      prompt: "Send the digest.",
    });
    expect(routine.kind).toBe("once");
    expect(routine.schedule).toBeNull();
    expect(routine.run_at).toBe(runAt);
    expect(routine.next_run_at).toBe(runAt);
  });

  it("creates occurrences idempotently on (routine_id, scheduled_for)", async () => {
    const routine = await createRoutine(env!.db, agentId, {
      created_by_user_id: owner.id,
      name: "Occurrence",
      kind: "cron",
      schedule: "0 * * * *",
      prompt: "Tick.",
    });
    const when = new Date("2026-01-01T00:00:00.000Z");
    const first = await createOccurrence(env!.db, routine.id, when);
    const second = await createOccurrence(env!.db, routine.id, when);
    expect(second.id).toBe(first.id);
    const count = await env!.db.query<{ count: number }>(
      "SELECT count(*)::int AS count FROM agent_routine_occurrences WHERE routine_id = $1",
      [routine.id],
    );
    expect(count.rows[0]!.count).toBe(1);
  });

  it("projects linked kagent state while preserving the original Routine settings", async () => {
    const db = env!.db;
    const routine = await createRoutine(db, agentId, {
      name: "Linked schedule", kind: "cron", schedule: "0 9 * * *", timezone: "UTC",
      prompt: "Prepare the fixture report.", enabled: true, created_by_user_id: owner.id,
    });
    const scheduleId = randomUUID();
    await db.query("UPDATE agent_routines SET kagent_schedule_id=$2 WHERE id=$1", [routine.id, scheduleId]);
    const link = (await linkedRoutineSchedules(db)).find(({ id }) => id === routine.id)!;
    expect(link).toMatchObject({ org_id: orgId, user_id: owner.id, schedule_id: scheduleId });

    await projectRoutineSchedule(db, link, true, null);
    expect(await getRoutine(db, agentId, routine.id)).toMatchObject({
      schedule_managed_by: "kagent", enabled: false, next_run_at: null,
    });
    await expect(updateRoutine(db, agentId, routine.id, { enabled: true })).rejects.toThrow("through kagent");
    await expect(deleteRoutine(db, agentId, routine.id)).rejects.toThrow("kagent configuration");

    const next = new Date("2031-02-03T09:00:00Z");
    await projectRoutineSchedule(db, { ...link, user_id: randomUUID() }, false, next);
    expect((await getRoutine(db, agentId, routine.id)).enabled).toBe(false);
    await projectRoutineSchedule(db, link, false, next);
    expect(await getRoutine(db, agentId, routine.id)).toMatchObject({
      schedule_managed_by: "kagent", enabled: true, next_run_at: "2031-02-03T09:00:00Z",
    });
    const { rows } = await db.query("SELECT enabled, prompt FROM agent_routines WHERE id=$1", [routine.id]);
    expect(rows[0]).toEqual({ enabled: true, prompt: "Prepare the fixture report." });
  });

  it("delivers each terminal kagent result once and preserves failed executions", async () => {
    const db = env!.db;
    const chats = new ChatStore(db);
    const threads = env!.app.platform.threads;
    const routine = await createRoutine(db, agentId, {
      name: "kagent reports", kind: "cron", schedule: "0 9 * * *", timezone: "UTC",
      prompt: "Prepare a fixture report.", enabled: true, created_by_user_id: owner.id,
    });
    await db.query("UPDATE agent_routines SET kagent_schedule_id=$2 WHERE id=$1", [routine.id, randomUUID()]);
    const link = (await linkedRoutineSchedules(db)).find(({ id }) => id === routine.id)!;
    const make = (day: number, result: string, succeeded = true) => ({
      id: randomUUID(), created: new Date(`2031-02-0${day}T09:00:00Z`),
      completed: new Date(`2031-02-0${day}T09:00:01Z`), scheduled: new Date(`2031-02-0${day}T09:00:00Z`),
      trigger: "routine" as const, prompt: routine.prompt, result, succeeded, error: succeeded ? "" : "fixture failure",
      usage: { tokensIn: 40, tokensOut: 10, total: 50 },
    });
    const first = { ...make(1, "First result"), trigger: "manual" as const };
    expect(await store.runs.projectTriggeredRun(link, first.id, first.created)).toMatchObject({
      id: first.id, status: "queued", thread_id: null,
    });
    expect(await store.runs.projectedScheduledRunIds([first.id])).toEqual(new Set());
    const second = make(2, "Second result");
    const failed = make(3, "", false);
    await Promise.all([
      store.runs.projectScheduledRun(chats, threads, link, first),
      store.runs.projectScheduledRun(chats, threads, link, first),
    ]);
    await store.runs.projectScheduledRun(chats, threads, link, second);
    await store.runs.projectScheduledRun(chats, threads, { ...link, user_id: randomUUID() }, failed);
    expect(await store.runs.projectedScheduledRunIds([failed.id])).toEqual(new Set());
    await store.runs.projectScheduledRun(chats, threads, link, failed);

    const feed = await store.threads.scheduledTaskDeliveryChat(agentId, owner.id, routine.id, "thread");
    expect(feed).not.toBeNull();
    const result = await threads.listEvents(orgId, feed!);
    expect(result.map(({ event }) => event)).toMatchObject([
      { type: "assistant_message", turn: 1, blocks: [{ text: "First result" }] },
      { type: "assistant_message", turn: 2, blocks: [{ text: "Second result" }] },
    ]);
    expect((await store.runs.listRoutineRuns(agentId, routine.id)).map(({ status, tokens }) => ({ status, tokens })))
      .toEqual([{ status: "failed", tokens: 50 }, { status: "succeeded", tokens: 50 }, { status: "succeeded", tokens: 50 }]);
    expect((await db.query("SELECT status FROM agent_routine_occurrences WHERE routine_id=$1 ORDER BY scheduled_for", [routine.id])).rows)
      .toEqual([{ status: "done" }, { status: "done" }, { status: "failed" }]);
    expect(await store.runs.projectTriggeredRun(link, first.id, first.created)).toMatchObject({ status: "succeeded" });
    await projectRoutineSchedule(db, link, true, null, undefined, new Date());
    await projectRoutineSchedule(db, link, false, new Date());
    expect((await store.runs.listRoutines(agentId)).map(({ id }) => id)).not.toContain(routine.id);
    expect(await getRoutine(db, agentId, routine.id)).toMatchObject({ enabled: false, next_run_at: null });
    expect(await store.runs.listRoutineRuns(agentId, routine.id)).toHaveLength(3);
  });

});
