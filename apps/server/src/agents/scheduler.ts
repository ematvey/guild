import { removePurgedWorkspace } from "./workspace-config.js";
// Routine scheduler: materializes due occurrences, claims them with
// FOR UPDATE SKIP LOCKED, coalesces missed runs, launches an isolated agent
// run per claimed occurrence, and turns terminal run states into retries,
// failure notices and auto-disable. The loop lives in the server process;
// tests start it explicitly.

import type { Logger } from "pino";
import { withTransaction, type PlatformPool } from "../platform/db.js";
import type { GuildRuntime } from "../harness/runtime.js";
import type { Agent, AgentRoutine, AgentRun } from "./types.js";
import type { AgentStore } from "./store.js";
import type { ThreadStore } from "../platform/store/thread.js";
import { ApiError } from "../platform/errors.js";
import { IdentityStore, type UserRow } from "../platform/store/identity.js";
import { startThreadRun, ThreadRunRefused, ThreadRunSubmitFailed } from "./thread-run.js";
import { AgentNoticeStore } from "./store/notices.js";
import { selectRoutine } from "./store/routines.js";
import { createOccurrence, nextOccurrence, previousOccurrence } from "./routines.js";
import {
  type ClaimedOccurrence,
  claimedOccurrences,
  claimOccurrence,
  deleteOtherPending,
  disableRoutine,
  dueRoutines,
  linkOccurrenceRun,
  lockDuePending,
  recentOccurrenceStatuses,
  retireOnceRoutine,
  setNextRunAt,
  settleClaim,
  skipOlderPending,
} from "./store/occurrences.js";

export const SCHEDULER_TICK_MS = 15_000;
export const MAX_OCCURRENCE_ATTEMPTS = 3;
/** How long a claim with no linked run belongs to its claimer. */
const CLAIM_LEASE_SECONDS = 120;
export const RETRY_DELAYS_MS = [30_000, 60_000] as const;
export const MAX_CONSECUTIVE_FAILURES = 10;

type SchedulerRuntime = Pick<GuildRuntime, "submitTurn">;

export interface AgentSchedulerDeps {
  pool: PlatformPool;
  store: AgentStore;
  threads: ThreadStore;
  runtime: SchedulerRuntime;
  log: Logger;
  enabled?: boolean;
  intervalMs?: number;
  now?: () => Date;
  /** Read-write workspace root; the deletion sweep removes agent dirs. */
  workspaceRoot?: string;
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function retryReady(row: ClaimedOccurrence, now: Date): boolean {
  const retryFrom = row.run_finished_at ?? row.last_failed_at;
  if (row.last_error === null || retryFrom === null || row.attempts === 0) return true;
  const delay = RETRY_DELAYS_MS[Math.min(row.attempts - 1, RETRY_DELAYS_MS.length - 1)]!;
  return Date.parse(retryFrom) + delay <= now.getTime();
}

export class AgentScheduler {
  private timer: NodeJS.Timeout | undefined;
  private ticking = false;

  constructor(private readonly deps: AgentSchedulerDeps) {}

  get enabled(): boolean {
    return this.deps.enabled !== false;
  }

  start(): void {
    if (!this.enabled || this.timer !== undefined) return;
    this.timer = setInterval(() => {
      void this.tick();
    }, this.deps.intervalMs ?? SCHEDULER_TICK_MS);
    this.timer.unref();
    void this.tick();
  }

  stop(): void {
    if (this.timer !== undefined) clearInterval(this.timer);
    this.timer = undefined;
  }

  /** One scheduler pass: settle finished runs, materialize due schedules,
   *  then claim and launch. A tick never overlaps itself. */
  async tick(): Promise<void> {
    if (this.ticking) return;
    this.ticking = true;
    const now = this.now();
    try {
      await this.reconcileClaimed();
      await this.materializeDue(now);
      await this.claimDue(now);
      await this.purgeDue();
    } catch (error) {
      this.deps.log.warn({ err: error }, "agent scheduler tick failed");
    } finally {
      this.ticking = false;
    }
  }

  /** Phase two of agent deletion: rows past their grace period are purged
   *  and their workspace directories removed. */
  private async purgeDue(): Promise<void> {
    const due = await this.deps.store.lifecycle.dueForPurge();
    for (const row of due) {
      try {
        await this.deps.store.lifecycle.purgeById(row.org_id, row.id);
      } catch (error) {
        this.deps.log.warn({ err: error, agentId: row.id }, "agent purge failed");
      }
    }
    if (this.deps.workspaceRoot === undefined) return;
    for (const row of await this.deps.store.lifecycle.dueWorkspaceCleanups()) {
      try {
        await removePurgedWorkspace(this.deps.store.lifecycle, this.deps.workspaceRoot, row.org_id, row.agent_id);
      } catch (error) {
        this.deps.log.warn({ err: error, agentId: row.agent_id }, "agent workspace removal will retry");
      }
    }
  }

  /** Creates occurrence rows for every enabled routine whose next_run_at is
   *  due, then advances next_run_at. A long gap is bounded; if it exceeds
   *  the materialization cap only the latest missed instant is inserted. */
  async materializeDue(now: Date = this.now()): Promise<void> {
    const due = await dueRoutines(this.deps.pool, now.toISOString());
    for (const candidate of due) {
      try {
        await withTransaction(this.deps.pool, async (client) => {
          const routine = await selectRoutine(client, candidate.agent_id, candidate.id, true);
          if (!routine?.enabled || !routine.next_run_at || Date.parse(routine.next_run_at) > now.getTime()) return;
          if (routine.kind === "once") {
            await createOccurrence(client, routine.id, routine.next_run_at);
            await setNextRunAt(client, routine.id, null);
            return;
          }
          if (routine.schedule === null) return;
          let cursor = new Date(routine.next_run_at);
          const missed: Date[] = [];
          while (cursor.getTime() <= now.getTime() && missed.length < 1_000) {
            missed.push(cursor);
            cursor = nextOccurrence(routine.schedule, routine.timezone, new Date(cursor.getTime() + 1_000));
          }
          if (cursor.getTime() <= now.getTime()) {
            const latest = previousOccurrence(routine.schedule, routine.timezone, now);
            if (latest !== null) await createOccurrence(client, routine.id, latest);
            cursor = nextOccurrence(routine.schedule, routine.timezone, now);
          } else {
            for (const scheduled of missed) {
              await createOccurrence(client, routine.id, scheduled);
            }
          }
          await setNextRunAt(client, routine.id, cursor.toISOString());
        });
      } catch (error) {
        this.deps.log.warn({ err: error, routineId: candidate.id }, "routine materialization failed");
      }
    }
  }

  /** Claims one occurrence per due routine, marking older pending ones
   *  skipped. Rows are locked with SKIP LOCKED so a second process can work
   *  on other routines. */
  async claimDue(now: Date = this.now()): Promise<ClaimedOccurrence[]> {
    const claimed: ClaimedOccurrence[] = [];
    await withTransaction(this.deps.pool, async (client) => {
      const rows = await lockDuePending(client, now.toISOString());
      const groups = new Map<string, ClaimedOccurrence[]>();
      for (const row of rows) {
        const list = groups.get(row.routine_id) ?? [];
        list.push(row);
        groups.set(row.routine_id, list);
      }
      for (const group of groups.values()) {
        const retry = group.findLast((row) => row.attempts > 0 && retryReady(row, now));
        const next = retry ?? group.find((row) => row.attempts === 0);
        if (next === undefined) continue;
        if (retry === undefined && group.length > 1) {
          await skipOlderPending(client, next.routine_id, next.scheduled_for);
        }
        const claim = await claimOccurrence(client, next.id);
        if (claim !== null) claimed.push(claim);
      }
    });
    for (const occurrence of claimed) {
      try {
        await launchClaim(this.deps, occurrence, "routine");
      } catch (error) {
        this.deps.log.warn({ err: error, occurrenceId: occurrence.id }, "routine launch failed");
      }
    }
    return claimed;
  }

  async reconcileClaimed(): Promise<void> {
    for (const row of await claimedOccurrences(this.deps.pool, CLAIM_LEASE_SECONDS)) {
      if (row.run_id === null) {
        await recordFailure(this.deps.pool, row, "the routine launch lease expired");
      } else if (row.run_status === "failed") {
        await recordFailure(this.deps.pool, row, row.run_error ?? "routine run failed");
      } else if (["succeeded", "silent", "skipped", "cancelled"].includes(row.run_status ?? "")) {
        await withTransaction(this.deps.pool, async (client) => {
          if (row.kind === "once") await selectRoutine(client, row.agent_id, row.routine_id, true);
          const settled = await settleClaim(client, row, row.run_status === "cancelled" ? "skipped" : "done");
          if (settled && row.kind === "once") await retireOnceRoutine(client, row.routine_id);
        });
      }
    }
  }

  private now(): Date {
    return this.deps.now?.() ?? new Date();
  }
}

/** The failure, owner notice and possible disable commit together. */
async function recordFailure(
  pool: PlatformPool,
  row: ClaimedOccurrence,
  error: string,
  refused = false,
): Promise<void> {
  await withTransaction(pool, async (client) => {
    const terminal = refused || row.attempts >= MAX_OCCURRENCE_ATTEMPTS;
    const routine = await selectRoutine(client, row.agent_id, row.routine_id, true);
    if (routine === null) return;
    if (routine.created_by_user_id === null) {
      await settleClaim(client, row, "skipped", error);
      return;
    }
    if (!(await settleClaim(client, row, terminal ? "failed" : "pending", error)) || !terminal) return;
    const notices = new AgentNoticeStore(client);
    const owner = { org_id: row.org_id, agent_id: row.agent_id, user_id: row.owner_user_id };
    await notices.createNotice({
      ...owner,
      kind: "routine_failed",
      payload: {
        routine_id: row.routine_id,
        routine_name: row.routine_name,
        occurrence_id: row.id,
        run_id: row.run_id,
        scheduled_for: row.scheduled_for,
        error,
      },
    });
    const statuses = await recentOccurrenceStatuses(client, row.routine_id, MAX_CONSECUTIVE_FAILURES);
    if (
      statuses.length === MAX_CONSECUTIVE_FAILURES &&
      statuses.every((status) => status === "failed") &&
      (await disableRoutine(client, row.routine_id))
    ) {
      await notices.createNotice({
        ...owner,
        kind: "routine_disabled",
        payload: { routine_id: row.routine_id, routine_name: row.routine_name, consecutive_failures: statuses.length },
      });
    }
  });
}

async function launchClaim(
  deps: Pick<AgentSchedulerDeps, "pool" | "store" | "threads" | "runtime">,
  row: ClaimedOccurrence,
  trigger: "manual" | "routine",
): Promise<{ run: AgentRun; chat_id: string }> {
  try {
    const requester = await routineRequester(deps.pool, row.created_by_user_id);
    const title = `${row.routine_name} — ${row.scheduled_for}`;
    const thread = await deps.store.threads.createThread(row.agent_id, requester.id, title, "routine");
    const { run } = await startThreadRun(deps, {
      agentId: row.agent_id,
      thread,
      requester,
      content: row.prompt,
      failureCode: "routine_submit_failed",
      run: { user_id: requester.id, routine_id: row.routine_id, trigger, summary: row.routine_name },
      onRunCreated: (run) => linkOccurrenceRun(deps.pool, row, run.id),
    });
    return { run, chat_id: thread.chat_id };
  } catch (error) {
    // A linked Run settles through reconciliation, including failed submissions.
    // The guarded transition is a no-op once linked or reclaimed.
    await recordFailure(deps.pool, row, errorText(error), error instanceof ThreadRunRefused);
    throw error;
  }
}

/** A manual run creates and claims its occurrence in one transaction. */
export async function runRoutineNow(
  deps: Pick<AgentSchedulerDeps, "pool" | "store" | "threads" | "runtime">,
  agent: Agent,
  routine: AgentRoutine,
): Promise<{ run: AgentRun; chat_id: string }> {
  if (agent.status !== "active") throw new Error("agent is not active");
  const claim = await withTransaction(deps.pool, async (client) => {
    const current = await selectRoutine(client, agent.id, routine.id, true);
    if (current === null) throw ApiError.notFound("no such routine");
    if (current.created_by_user_id === null) throw ApiError.forbidden("the routine's creator no longer exists");
    const occurrence = await createOccurrence(client, routine.id, new Date());
    const claimed = await claimOccurrence(client, occurrence.id);
    if (claimed === null) throw ApiError.conflict("occurrence_claimed", "the routine occurrence was already claimed");
    if (current.kind === "once") {
      await deleteOtherPending(client, routine.id, occurrence.id);
      await setNextRunAt(client, routine.id, null);
    }
    return claimed;
  });
  try {
    return await launchClaim(deps, claim, "manual");
  } catch (error) {
    if (error instanceof ThreadRunRefused) throw refusalError(error);
    throw error instanceof ThreadRunSubmitFailed ? (error.cause ?? error) : error;
  }
}

async function routineRequester(pool: PlatformPool, creatorId: string | null): Promise<UserRow> {
  if (creatorId === null) throw new ThreadRunRefused("forbidden", "the routine's creator no longer exists");
  try {
    return await new IdentityStore(pool).getUser(creatorId);
  } catch (error) {
    if (error instanceof ApiError && error.status === 404) {
      throw new ThreadRunRefused("forbidden", "the routine's creator no longer exists");
    }
    throw error;
  }
}

function refusalError(error: ThreadRunRefused): ApiError {
  return error.code === "forbidden" ? ApiError.forbidden(error.message) : ApiError.conflict(error.code, error.message);
}
