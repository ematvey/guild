// Routine scheduler: materializing due schedules, transactional claiming,
// coalescing missed occurrences, retries and auto-disable, and manual runs.

import { randomUUID } from "node:crypto";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import pino from "pino";
import type { UserRow } from "../../platform/store/identity.js";
import { AgentStore } from "../../agents/store.js";
import { ChatStore } from "../../platform/store/chats.js";
import { ThreadStore } from "../../platform/store/thread.js";
import {
  AgentScheduler,
  MAX_CONSECUTIVE_FAILURES,
  runRoutineNow,
  type AgentSchedulerDeps,
} from "../../agents/scheduler.js";
import { createOccurrence, createRoutine, getRoutine, listOccurrences, updateRoutine } from "../../agents/routines.js";
import type { Agent, AgentRoutine } from "../../agents/types.js";
import { withTransaction } from "../../platform/db.js";
import { claimOccurrence, linkOccurrenceRun, settleClaim } from "../../agents/store/occurrences.js";
import { createAgentsTestEnv } from "./harness.js";
import type { HubTestEnv } from "../support/hub-env.js";

const env: HubTestEnv | null = await createAgentsTestEnv();
const dbDescribe = env === null ? describe.skip : describe;

dbDescribe("agent scheduler", () => {
  let store: AgentStore;
  let owner: UserRow;
  let orgId: string;
  let agent: Agent;
  let scheduler: AgentScheduler;
  let runtime: AgentSchedulerDeps["runtime"];
  let calls: { chatId: string; orgId: string; content: string; model: string | null }[];

  function makeScheduler(): AgentScheduler {
    calls = [];
    runtime = {
      submitTurn: async (chatId, org, input) => {
        calls.push({ chatId, orgId: org, content: input.content, model: input.model });
        return calls.length;
      },
    };
    return new AgentScheduler({
      pool: env!.db,
      store,
      threads: new ThreadStore(env!.db),
      runtime,
      log: pino({ level: "silent" }),
      enabled: false,
    });
  }

  async function makeRoutine(name: string): Promise<AgentRoutine> {
    return createRoutine(env!.db, agent.id, {
      created_by_user_id: owner.id,
      name,
      kind: "cron",
      schedule: "0 0 1 1 *",
      timezone: "UTC",
      prompt: "Do the routine work.",
    });
  }

  async function occurrenceStatuses(
    routineId: string,
  ): Promise<{ status: string; attempts: number; scheduled_for: string }[]> {
    const res = await env!.db.query<{ status: string; attempts: number; scheduled_for: Date }>(
      `SELECT status, attempts, scheduled_for FROM agent_routine_occurrences
       WHERE routine_id = $1 ORDER BY scheduled_for ASC`,
      [routineId],
    );
    return res.rows.map((row) => ({
      status: row.status,
      attempts: Number(row.attempts),
      scheduled_for: row.scheduled_for.toISOString(),
    }));
  }

  async function failRun(runId: string, when = new Date(Date.now() - 10 * 60_000)): Promise<void> {
    await store.runs.updateRun(runId, {
      status: "failed",
      error_code: "run_error",
      error_message: "boom",
      finished_at: when.toISOString(),
    });
  }

  beforeAll(async () => {
    if (env === null) return;
    store = new AgentStore({ pool: env.db, chats: new ChatStore(env.db) });
    orgId = randomUUID();
    await env.db.query("INSERT INTO orgs (id, name) VALUES ($1, 'agents-scheduler-org')", [orgId]);
    const id = randomUUID();
    const res = await env.db.query(
      `INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
       VALUES ($1, $2, 'agents-scheduler@example.test', '', 'member', 'managed')
       RETURNING id, org_id, email, role, identity_type`,
      [id, orgId],
    );
    owner = {
      ...(res.rows[0] as Omit<UserRow, "display_name" | "avatar_url" | "onboarded_at">),
      display_name: null,
      avatar_url: null,
      onboarded_at: null,
    };
    agent = await store.create(owner, { name: "Scheduler", model: "GLM-Test" });
    scheduler = makeScheduler();
  }, 60_000);

  afterAll(async () => {
    await env?.cleanup();
  });

  it("revalidates a due routine after a concurrent pause", async () => {
    scheduler = makeScheduler();
    const routine = await makeRoutine("Pause during materialization");
    const pool = env!.db;
    await pool.query("UPDATE agent_routines SET next_run_at = now() - interval '1 minute' WHERE id = $1", [routine.id]);

    const client = await pool.connect();
    let materialization: Promise<void> | undefined;
    try {
      await client.query("BEGIN");
      await client.query("UPDATE agent_routines SET enabled = false, next_run_at = NULL WHERE id = $1", [routine.id]);
      materialization = scheduler.materializeDue();
      await vi.waitFor(async () => {
        const waiting = await pool.query(
          "SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'",
        );
        expect(waiting.rows).not.toHaveLength(0);
      });
      await client.query("COMMIT");
    } finally {
      await client.query("ROLLBACK");
      client.release();
      await materialization;
    }

    expect(await getRoutine(pool, agent.id, routine.id)).toMatchObject({ enabled: false, next_run_at: null });
    expect(await occurrenceStatuses(routine.id)).toEqual([]);
  });

  it("materializes missed occurrences and coalesces to the latest one", async () => {
    scheduler = makeScheduler();
    const routine = await createRoutine(env!.db, agent.id, {
      created_by_user_id: owner.id,
      name: "Coalesce",
      kind: "cron",
      schedule: "* * * * *",
      timezone: "UTC",
      prompt: "Coalesced run.",
    });
    await env!.db.query("UPDATE agent_routines SET next_run_at = now() - interval '3 minutes' WHERE id = $1", [
      routine.id,
    ]);
    const now = new Date();
    await scheduler.materializeDue(now);
    const materialized = await occurrenceStatuses(routine.id);
    expect(materialized.length).toBeGreaterThanOrEqual(3);
    const advanced = await getRoutine(env!.db, agent.id, routine.id);
    expect(Date.parse(advanced.next_run_at!)).toBeGreaterThan(now.getTime());

    const claimed = await scheduler.claimDue(now);
    expect(claimed).toHaveLength(1);
    expect(calls).toHaveLength(1);
    expect(calls[0]!.content).toBe("Coalesced run.");
    const statuses = await occurrenceStatuses(routine.id);
    expect(statuses.filter((row) => row.status === "skipped").length).toBe(statuses.length - 1);
    expect(statuses.at(-1)!.status).toBe("claimed");
    expect(statuses.at(-1)!.attempts).toBe(1);

    const runs = await store.runs.listRoutineRuns(agent.id, routine.id);
    expect(runs).toHaveLength(1);
    expect(runs[0]!.trigger).toBe("routine");
    const threads = await env!.db.query<{ type: string }>("SELECT type FROM agent_threads WHERE id = $1", [
      runs[0]!.thread_id,
    ]);
    expect(threads.rows[0]!.type).toBe("routine");
    expect(
      (await store.threads.listThreads(agent.id, owner.id)).threads.some((thread) => thread.id === runs[0]!.thread_id),
    ).toBe(false);
    // The prompt is posted as an input; its row is projected once placed.
    expect(calls.map((call) => call.content)).toEqual(["Coalesced run."]);
  });

  it("retries an occurrence three times and then fails it with a notice", async () => {
    scheduler = makeScheduler();
    const routine = await makeRoutine("Retries");
    const scheduled = new Date();
    await createOccurrence(env!.db, routine.id, scheduled);

    for (let attempt = 1; attempt <= 3; attempt++) {
      const claimed = await scheduler.claimDue(new Date(Date.now() + attempt * 10 * 60_000));
      expect(claimed).toHaveLength(1);
      expect(claimed[0]!.attempts).toBe(attempt);
      const latest = (await listOccurrences(env!.db, routine.id))[0]!;
      expect(latest.status).toBe("claimed");
      expect(latest.run_id).not.toBeNull();
      await failRun(latest.run_id!);
      await scheduler.reconcileClaimed();
      const after = (await listOccurrences(env!.db, routine.id))[0]!;
      if (attempt < 3) {
        expect(after.status).toBe("pending");
        expect(after.attempts).toBe(attempt);
      } else {
        expect(after.status).toBe("failed");
        expect(after.last_error).toBe("boom");
      }
    }
    const notices = await store.notices.listNotices(owner.id, orgId);
    expect(notices.some((notice) => notice.kind === "routine_failed" && notice.agent_id === agent.id)).toBe(true);
  });

  it("preserves a pending retry when a newer scheduled occurrence runs first", async () => {
    scheduler = makeScheduler();
    const routine = await makeRoutine("Overlapping retry");
    const now = new Date();
    const failed = await createOccurrence(env!.db, routine.id, new Date(now.getTime() - 60_000));
    const fresh = await createOccurrence(env!.db, routine.id, now);
    await env!.db.query(
      "UPDATE agent_routine_occurrences SET attempts = 2, last_error = 'boom', last_failed_at = $2 WHERE id = $1",
      [failed.id, new Date(now.getTime() - 30_000)],
    );
    const first = await scheduler.claimDue(now);
    expect(first.map((row) => row.id)).toContain(fresh.id);
    const retry = await scheduler.claimDue(new Date(now.getTime() + 30_000));
    expect(retry).toEqual(expect.arrayContaining([expect.objectContaining({ id: failed.id, attempts: 3 })]));
  });

  it("leaves a fresh claim with no run to its claimer, and reclaims it after the lease", async () => {
    scheduler = makeScheduler();
    const routine = await makeRoutine("Lease");
    const occurrence = await createOccurrence(env!.db, routine.id, new Date());
    // Another process claimed it and has not linked its run yet.
    await env!.db.query(
      "UPDATE agent_routine_occurrences SET status = 'claimed', attempts = 1, claimed_at = now() WHERE id = $1",
      [occurrence.id],
    );
    await scheduler.reconcileClaimed();
    expect((await listOccurrences(env!.db, routine.id))[0]!.status).toBe("claimed");
    // The claimer died: past the lease the claim returns to pending.
    await env!.db.query("UPDATE agent_routine_occurrences SET claimed_at = now() - interval '1 hour' WHERE id = $1", [
      occurrence.id,
    ]);
    await scheduler.reconcileClaimed();
    expect((await listOccurrences(env!.db, routine.id))[0]!.status).toBe("pending");
    expect((await scheduler.claimDue(new Date())).some((row) => row.id === occurrence.id)).toBe(false);
    expect((await scheduler.claimDue(new Date(Date.now() + 31_000))).some((row) => row.id === occurrence.id)).toBe(
      true,
    );
  });

  it("auto-disables after ten consecutive failed occurrences", async () => {
    scheduler = makeScheduler();
    const routine = await makeRoutine("Auto disable");
    const base = Date.now() - MAX_CONSECUTIVE_FAILURES * 60_000;
    for (let index = 0; index < MAX_CONSECUTIVE_FAILURES - 1; index++) {
      const occurrence = await createOccurrence(env!.db, routine.id, new Date(base + index * 60_000));
      await env!.db.query("UPDATE agent_routine_occurrences SET status = 'failed', attempts = 3 WHERE id = $1", [
        occurrence.id,
      ]);
    }
    await createOccurrence(env!.db, routine.id, new Date());

    for (let attempt = 1; attempt <= 3; attempt++) {
      await scheduler.claimDue(new Date(Date.now() + attempt * 10 * 60_000));
      const latest = (await listOccurrences(env!.db, routine.id))[0]!;
      await failRun(latest.run_id!);
      await scheduler.reconcileClaimed();
    }
    const disabled = await getRoutine(env!.db, agent.id, routine.id);
    expect(disabled.enabled).toBe(false);
    expect(disabled.next_run_at).toBeNull();
    const notices = await store.notices.listNotices(owner.id, orgId);
    expect(notices.some((notice) => notice.kind === "routine_disabled")).toBe(true);
  });

  it("runs a routine manually and refuses an archived agent", async () => {
    scheduler = makeScheduler();
    const routine = await createRoutine(env!.db, agent.id, {
      created_by_user_id: owner.id,
      name: "Manual",
      kind: "once",
      run_at: new Date(Date.now() + 60 * 60_000).toISOString(),
      prompt: "Manual run.",
    });
    const { run, chat_id } = await runRoutineNow(
      { pool: env!.db, store, threads: new ThreadStore(env!.db), runtime },
      agent,
      routine,
    );
    expect(run.trigger).toBe("manual");
    const thread = await store.threads.getThread(agent.id, owner.id, run.thread_id!);
    expect(chat_id).toBe(thread.chat_id);
    expect(calls).toHaveLength(1);
    const occurrence = (await listOccurrences(env!.db, routine.id))[0]!;
    expect(occurrence.status).toBe("claimed");
    expect(occurrence.run_id).toBe(run.id);

    const archived = await store.create(owner, { name: "Archived", model: "GLM-Test" });
    const archivedRoutine = await createRoutine(env!.db, archived.id, {
      created_by_user_id: owner.id,
      name: "Archived routine",
      kind: "once",
      run_at: new Date(Date.now() + 60 * 60_000).toISOString(),
      prompt: "Never runs.",
    });
    await store.lifecycle.archive(owner, archived.id);
    await expect(
      runRoutineNow(
        { pool: env!.db, store, threads: new ThreadStore(env!.db), runtime },
        { ...archived, status: "archived" },
        archivedRoutine,
      ),
    ).rejects.toThrow(/not active/);
  });
  it("refuses a routine whose creator can no longer use the agent", async () => {
    scheduler = makeScheduler();
    const outsiderId = randomUUID();
    await env!.db.query(
      `INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
       VALUES ($1, $2, 'agents-scheduler-outsider@example.test', '', 'member', 'managed')`,
      [outsiderId, orgId],
    );
    // The creator once had access; the agent is the owner's private one.
    const routine = await createRoutine(env!.db, agent.id, {
      created_by_user_id: outsiderId,
      name: "Lost access",
      kind: "cron",
      schedule: "0 0 1 1 *",
      timezone: "UTC",
      prompt: "Never runs.",
    });
    await createOccurrence(env!.db, routine.id, new Date());
    await scheduler.claimDue(new Date(Date.now() + 10 * 60_000));
    expect(calls).toHaveLength(0);
    const occurrence = (await listOccurrences(env!.db, routine.id))[0]!;
    expect(occurrence.status).toBe("failed");
    expect(occurrence.run_id).toBeNull();

    await expect(
      runRoutineNow({ pool: env!.db, store, threads: new ThreadStore(env!.db), runtime }, agent, routine),
    ).rejects.toMatchObject({ status: 403 });
    expect(calls).toHaveLength(0);
  });
  it("disables a departed creator's routines without transferring execution to the agent owner", async () => {
    scheduler = makeScheduler();
    const creator = randomUUID();
    await env!.db.query(
      "INSERT INTO users (id, org_id, email, password_hash, role, identity_type) VALUES ($1, $2, 'departed@example.test', '', 'member', 'managed')",
      [creator, orgId],
    );
    const routine = await createRoutine(env!.db, agent.id, {
      created_by_user_id: creator,
      name: "Departed",
      kind: "cron",
      schedule: "0 0 1 1 *",
      prompt: "Departed creator",
    });
    await createOccurrence(env!.db, routine.id, new Date());
    const leased = await createOccurrence(env!.db, routine.id, new Date(Date.now() - 60000));
    await withTransaction(env!.db, (client) => claimOccurrence(client, leased.id));
    await env!.db.query("UPDATE agent_routine_occurrences SET claimed_at = now() - interval '1 hour' WHERE id = $1", [
      leased.id,
    ]);
    await env!.db.query("DELETE FROM users WHERE id = $1", [creator]);
    expect(await getRoutine(env!.db, agent.id, routine.id)).toMatchObject({
      created_by_user_id: null,
      enabled: false,
      next_run_at: null,
    });
    await expect(updateRoutine(env!.db, agent.id, routine.id, { enabled: true })).rejects.toMatchObject({
      status: 400,
    });
    await scheduler.reconcileClaimed();
    await scheduler.claimDue();
    await expect(
      runRoutineNow({ pool: env!.db, store, threads: new ThreadStore(env!.db), runtime }, agent, routine),
    ).rejects.toMatchObject({ status: 403 });
    expect(await store.runs.listRoutineRuns(agent.id, routine.id)).toHaveLength(0);
    expect((await listOccurrences(env!.db, routine.id)).map((item) => item.status)).toEqual(["skipped", "skipped"]);
  });

  it("refuses a manual launch when the same occurrence already has a claimant", async () => {
    scheduler = makeScheduler();
    const routine = await makeRoutine("Same instant");
    const when = new Date();
    const occurrence = await createOccurrence(env!.db, routine.id, when);
    await env!.db.query(
      "UPDATE agent_routine_occurrences SET status='claimed', attempts=1, claimed_at=now() WHERE id=$1",
      [occurrence.id],
    );
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(when);
      await expect(
        runRoutineNow({ pool: env!.db, store, threads: new ThreadStore(env!.db), runtime }, agent, routine),
      ).rejects.toMatchObject({ status: 409 });
    } finally {
      vi.useRealTimers();
    }
    expect(calls).toHaveLength(0);
  });

  it("rejects an expired worker's link and failure after the occurrence has been claimed again", async () => {
    scheduler = makeScheduler();
    const routine = await makeRoutine("Fence");
    const occurrence = await createOccurrence(env!.db, routine.id, new Date());
    const old = await withTransaction(env!.db, (client) => claimOccurrence(client, occurrence.id));
    expect(old).not.toBeNull();
    await env!.db.query("UPDATE agent_routine_occurrences SET claimed_at = now() - interval '1 hour' WHERE id = $1", [
      occurrence.id,
    ]);
    await scheduler.reconcileClaimed();
    const next = await withTransaction(env!.db, (client) => claimOccurrence(client, occurrence.id));
    expect(next?.attempts).toBe(2);
    await expect(linkOccurrenceRun(env!.db, old!, randomUUID())).rejects.toThrow(/no longer claimed/);
    expect(await settleClaim(env!.db, old!, "failed", "late failure")).toBe(false);
    expect((await listOccurrences(env!.db, routine.id))[0]).toMatchObject({ status: "claimed", attempts: 2 });
  });

  it("settles a cancelled one-shot as skipped and retires the routine", async () => {
    scheduler = makeScheduler();
    const routine = await createRoutine(env!.db, agent.id, {
      created_by_user_id: owner.id,
      name: "Cancelled",
      kind: "once",
      run_at: new Date(Date.now() + 3600000).toISOString(),
      prompt: "Cancelled run",
    });
    const { run } = await runRoutineNow(
      { pool: env!.db, store, threads: new ThreadStore(env!.db), runtime },
      agent,
      routine,
    );
    await store.runs.updateRun(run.id, { status: "cancelled", finished_at: new Date().toISOString() });
    await scheduler.reconcileClaimed();
    expect((await listOccurrences(env!.db, routine.id))[0]?.status).toBe("skipped");
    expect((await getRoutine(env!.db, agent.id, routine.id)).enabled).toBe(false);
  });

  it("bounds launch failures before a run exists and writes the failure notice", async () => {
    scheduler = makeScheduler();
    const routine = await makeRoutine("Unavailable launches");
    await createOccurrence(env!.db, routine.id, new Date());
    const failure = vi
      .spyOn(store.threads, "createThread")
      .mockRejectedValue(new Error("thread admission unavailable"));
    try {
      for (let i = 1; i <= 3; i++) await scheduler.claimDue(new Date(Date.now() + i * 600000));
    } finally {
      failure.mockRestore();
    }
    expect((await listOccurrences(env!.db, routine.id))[0]).toMatchObject({
      status: "failed",
      attempts: 3,
      run_id: null,
    });
    expect(await store.notices.listNotices(owner.id, orgId)).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          kind: "routine_failed",
          payload: expect.objectContaining({ routine_id: routine.id }),
        }),
      ]),
    );
  });
});
