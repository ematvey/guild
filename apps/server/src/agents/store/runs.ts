import type { AgentRunStep as WireAgentRunStep } from "@guild/wire/rest";
// Agent runs: create and update (mirrored into the trace store, with the
// subagent-tree NOTIFY on a status move), the run lookups a turn resolves
// itself by, the run's derived steps, the org activity log, and the
// routine list with each routine's last run.

import { ApiError } from "../../platform/errors.js";
import { withTransaction, type PlatformPool } from "../../platform/db.js";
import type { ChatStore } from "../../platform/store/chats.js";
import { insertEvent, type ThreadStore } from "../../platform/store/thread.js";
import { assistantMessageEvent, postedMessageEvent, userMessageEvent } from "../../platform/domain/thread-events.js";
import { uuidv7 } from "../../platform/time.js";
import type { TraceStore } from "../../platform/trace.js";
import type { UserRow } from "../../platform/store/identity.js";
import type {
  AgentActivityEntry,
  AgentRoutine,
  AgentRun,
  AgentRunStatus,
  AgentRunStep,
  AgentTrigger,
} from "../types.js";
import { listRoutines, type LinkedRoutineSchedule } from "./routines.js";
import { notifySubagentTree } from "./tree.js";
import { visiblePredicate } from "./access.js";
import { RUN_COLUMNS, toRun } from "./rows.js";

type HostedRunOutcome = {
  status: "succeeded" | "failed" | "cancelled";
  detail: string;
  tokens?: number;
  taskId?: string;
  sessionId?: string;
  approvals?: { approved: number; denied: number };
};

export interface RunFilters {
  userId?: string;
  status?: AgentRunStatus;
  trigger?: AgentTrigger;
  limit?: number;
  before?: string;
}

export interface ActivityFilters {
  agent_id?: string;
  status?: AgentRunStatus;
  trigger?: AgentTrigger;
  since?: string;
  limit?: number;
  offset?: number;
}

export interface CreateRunInput {
  /** Stable identity for a replay-safe coordination action. */
  id?: string;
  agent_id: string;
  user_id?: string | null;
  thread_id?: string | null;
  routine_id?: string | null;
  parent_run_id?: string | null;
  delegate_agent_id?: string | null;
  depth?: number;
  trigger: AgentTrigger;
  status?: AgentRunStatus;
  summary?: string | null;
  started_at?: string | null;
}

export interface UpdateRunInput {
  thread_id?: string | null;
  status?: AgentRunStatus;
  summary?: string | null;
  error_code?: string | null;
  error_message?: string | null;
  error_step?: string | null;
  tokens?: number;
  started_at?: string | null;
  finished_at?: string | null;
}

/** The trace context of the chat's open run (the tool hook's spans). */
export interface RunTraceContext {
  run_id: string;
  org_id: string;
  user_id: string | null;
  session_id: string;
  agent_id: string;
  agent_name: string;
}

const UPDATE_COLUMNS: readonly (keyof UpdateRunInput)[] = [
  "thread_id",
  "status",
  "summary",
  "error_code",
  "error_message",
  "error_step",
  "tokens",
  "started_at",
  "finished_at",
];

/** Clamps a page size to 1..200 (default 50). */
function pageLimit(limit: number | undefined): number {
  return Math.max(1, Math.min(200, limit ?? 50));
}

export class AgentRunStore {
  constructor(
    private readonly pool: PlatformPool,
    /** Exports terminal Run spans over OTLP. */
    private readonly trace?: TraceStore,
  ) {}

  async listRuns(agentId: string, filters: RunFilters = {}): Promise<AgentRun[]> {
    const params: unknown[] = [agentId];
    let where = "r.agent_id = $1 AND NOT r.internal";
    if ("userId" in filters && filters.userId !== undefined) {
      params.push(filters.userId);
      where += ` AND r.user_id=$${params.length}`;
    }
    if (filters.status !== undefined) {
      params.push(filters.status);
      where += ` AND r.status = $${params.length}`;
    }
    if (filters.trigger !== undefined) {
      params.push(filters.trigger);
      where += ` AND r.trigger = $${params.length}`;
    }
    if (filters.before !== undefined) {
      params.push(filters.before);
      where += ` AND r.created_at < $${params.length}::timestamptz`;
    }
    params.push(pageLimit(filters.limit));
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT ${RUN_COLUMNS} FROM agent_runs r WHERE ${where}
       ORDER BY r.created_at DESC, r.id DESC LIMIT $${params.length}`,
      params,
    );
    return res.rows.map(toRun);
  }

  async getRun(runId: string): Promise<AgentRun> {
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT ${RUN_COLUMNS} FROM agent_runs r WHERE r.id = $1`,
      [runId],
    );
    const row = res.rows[0];
    if (row === undefined) throw ApiError.notFound("no such run");
    return toRun(row);
  }

  /** Derived run-detail steps: transcript tool calls and assistant text in
   *  the run window, plus files recorded by an agent workspace turn. */
  async runSteps(run: AgentRun): Promise<AgentRunStep[]> {
    const steps: AgentRunStep[] = [];
    if (run.thread_id !== null) {
      const res = await this.pool.query<{
        seq: string;
        type: string;
        payload: Record<string, unknown>;
        created_at: Date;
      }>(
        `SELECT e.seq, e.type, e.payload, e.created_at
         FROM agent_threads t JOIN thread_events e ON e.chat_id = t.chat_id
         WHERE t.id = $1 AND e.created_at >= $2::timestamptz
           AND ($3::timestamptz IS NULL OR e.created_at <= $3::timestamptz)
         ORDER BY e.seq ASC LIMIT 200`,
        [run.thread_id, run.started_at ?? run.created_at, run.finished_at],
      );
      for (const row of res.rows) {
        const ts = row.created_at.toISOString();
        if (row.type === "user_message") {
          const text = typeof row.payload.content === "string" ? row.payload.content : "";
          if (text.trim() !== "") {
            steps.push({ type: "user_message", seq: Number(row.seq), ts, text: text.slice(0, 4_000) });
          }
        } else if (row.type === "assistant_message") {
          const blocks = Array.isArray(row.payload.blocks)
            ? (row.payload.blocks as { type?: string; text?: string }[])
            : [];
          for (const block of blocks) {
            if (block.type === "text" && typeof block.text === "string" && block.text.trim() !== "") {
              steps.push({ type: "assistant_text", seq: Number(row.seq), ts, text: block.text.slice(0, 2_000) });
            }
          }
        } else if (row.type === "tool_result") {
          steps.push({
            type: "tool_call",
            seq: Number(row.seq),
            ts,
            name: typeof row.payload.name === "string" ? row.payload.name : "tool",
            call_id: typeof row.payload.call_id === "string" ? row.payload.call_id : undefined,
            is_error: row.payload.is_error === true,
            text: typeof row.payload.content === "string" ? row.payload.content.slice(0, 500) : "",
          });
        }
      }
      // The user message that started the run lands just before its start,
      // so the window above does not hold it. Read the trigger separately
      // and put it first: the run detail opens with what the run answered.
      if (!steps.some((step) => step.type === "user_message")) {
        const trigger = await this.pool.query<{
          seq: string;
          payload: Record<string, unknown>;
          created_at: Date;
        }>(
          `SELECT e.seq, e.payload, e.created_at
           FROM agent_threads t JOIN thread_events e ON e.chat_id = t.chat_id
           WHERE t.id = $1 AND e.type = 'user_message' AND e.created_at < $2::timestamptz
           ORDER BY e.seq DESC LIMIT 1`,
          [run.thread_id, run.started_at ?? run.created_at],
        );
        const row = trigger.rows[0];
        if (row !== undefined) {
          const text = typeof row.payload.content === "string" ? row.payload.content : "";
          if (text.trim() !== "") {
            steps.unshift({
              type: "user_message",
              seq: Number(row.seq),
              ts: row.created_at.toISOString(),
              text: text.slice(0, 4_000),
            });
          }
        }
      }
    }
    const files = await this.pool.query<{ paths: string[]; finished_at: Date | null }>(
      `SELECT paths, finished_at FROM agent_workspace_turns WHERE run_id = $1 ORDER BY started_at ASC`,
      [run.id],
    );
    for (const row of files.rows) {
      if (row.paths.length === 0) continue;
      steps.push({ type: "file", ts: (row.finished_at ?? new Date()).toISOString(), paths: row.paths });
    }
    return steps;
  }

  /** The chat's running run: the row of its current pi-durable run. Tools
   *  and model calls inside a run use it to resolve the run they belong to. */
  async runningRunForChat(chatId: string): Promise<AgentRun | null> {
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT ${RUN_COLUMNS} FROM agent_runs r
       JOIN agent_threads t ON t.id = r.thread_id
       WHERE t.chat_id = $1 AND r.status = 'running'
       ORDER BY r.created_at ASC, r.id ASC LIMIT 1`,
      [chatId],
    );
    return res.rows[0] === undefined ? null : toRun(res.rows[0]);
  }

  /** Settled Runs no longer need their caches. A missing Run is reclaimable
   *  only if its directory is stale. */
  async removableAttachmentRunIds(ids: readonly string[], staleIds: readonly string[]): Promise<string[]> {
    const { rows } = await this.pool.query<{ id: string }>(
      `SELECT candidate.id
       FROM unnest($1::uuid[]) AS candidate(id) LEFT JOIN agent_runs r ON r.id=candidate.id
       WHERE r.status NOT IN ('queued', 'running')
          OR (r.id IS NULL AND candidate.id=ANY($2::uuid[]))`,
      [ids, staleIds],
    );
    return rows.map((row) => row.id);
  }

  /** Direct children of one run, oldest first. */
  async childRuns(parentRunId: string): Promise<AgentRun[]> {
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT ${RUN_COLUMNS} FROM agent_runs r
       WHERE r.parent_run_id = $1 ORDER BY r.created_at ASC, r.id ASC`,
      [parentRunId],
    );
    return res.rows.map(toRun);
  }

  async createRun(input: CreateRunInput): Promise<AgentRun> {
    const res = await this.pool.query<Record<string, unknown>>(
      `WITH r AS (
         INSERT INTO agent_runs
           (id, agent_id, user_id, thread_id, routine_id, parent_run_id, delegate_agent_id, depth, trigger, status, summary, started_at)
         VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
         ON CONFLICT (id) DO UPDATE SET id=EXCLUDED.id
         RETURNING *)
       SELECT ${RUN_COLUMNS} FROM r`,
      [
        input.id ?? uuidv7(),
        input.agent_id,
        input.user_id ?? null,
        input.thread_id ?? null,
        input.routine_id ?? null,
        input.parent_run_id ?? null,
        input.delegate_agent_id ?? null,
        input.depth ?? 0,
        input.trigger,
        input.status ?? "queued",
        input.summary ?? null,
        input.started_at ?? null,
      ],
    );
    const run = toRun(res.rows[0]!);
    this.mirrorRun(run, false);
    if (run.thread_id !== null) await notifySubagentTree(this.pool, run.thread_id);
    return run;
  }

  hostedTraceparent(runId: string): Promise<string | undefined> {
    return this.trace?.runTraceparent(runId) ?? Promise.resolve(undefined);
  }

  async projectHostedRun(
    identity: { id: string; agent_id: string; user_id: string; thread_id: string; started_at: Date },
    outcome?: HostedRunOutcome,
  ): Promise<void> {
    const { rows } = await this.pool.query<Record<string, unknown>>(
      `WITH r AS (
         INSERT INTO agent_runs
           (id, agent_id, user_id, thread_id, trigger, status, started_at, finished_at, summary, error_message, tokens)
         VALUES ($1, $2, $3, $4, 'message', $5, $6, CASE WHEN $5 <> 'running' THEN now() END,
                 CASE WHEN $5 = 'succeeded' THEN $7::text END, CASE WHEN $5 = 'failed' THEN $7::text END, COALESCE($8::bigint, 0))
         ON CONFLICT (id) DO UPDATE SET
           status = EXCLUDED.status,
           started_at = COALESCE(agent_runs.started_at, EXCLUDED.started_at),
           finished_at = EXCLUDED.finished_at,
           summary = COALESCE(EXCLUDED.summary, agent_runs.summary),
           error_message = EXCLUDED.error_message,
           tokens = COALESCE($8::bigint, agent_runs.tokens)
         WHERE agent_runs.agent_id = EXCLUDED.agent_id AND agent_runs.thread_id = EXCLUDED.thread_id
           AND agent_runs.status IN ('queued', 'running') AND agent_runs.status <> EXCLUDED.status
         RETURNING *
       ), settled AS (
         UPDATE agent_routine_occurrences o
         SET status = CASE WHEN r.status = 'succeeded' THEN 'done' ELSE 'failed' END,
             last_error = CASE WHEN r.status <> 'succeeded' THEN $7::text END
         FROM r WHERE o.run_id = r.id AND o.status = 'claimed' AND r.status <> 'running'
           AND r.trigger = 'manual'
         RETURNING o.routine_id, o.status
       ), retired AS (
         UPDATE agent_routines routine SET enabled = false, next_run_at = NULL, updated_at = now()
         FROM settled WHERE routine.id = settled.routine_id AND settled.status = 'done' AND routine.kind = 'once'
         RETURNING routine.id
       )
       SELECT ${RUN_COLUMNS} FROM r`,
      [identity.id, identity.agent_id, identity.user_id, identity.thread_id,
        outcome?.status ?? "running", identity.started_at, outcome?.detail ?? null, outcome?.tokens ?? null],
    );
    const row = rows[0];
    if (row === undefined) return;
    const run = toRun(row);
    this.mirrorRun(run, outcome !== undefined, outcome);
    await notifySubagentTree(this.pool, identity.thread_id);
  }

  async projectedScheduledRunIds(ids: string[]): Promise<Set<string>> {
    if (ids.length === 0) return new Set();
    const { rows } = await this.pool.query<{ id: string }>("SELECT id FROM agent_runs WHERE id = ANY($1::uuid[]) AND finished_at IS NOT NULL", [ids]);
    return new Set(rows.map(({ id }) => id));
  }

  async projectTriggeredRun(link: LinkedRoutineSchedule, id: string, created: Date): Promise<AgentRun> {
    await this.pool.query(
      `INSERT INTO agent_runs (id, agent_id, user_id, routine_id, trigger, status, summary, created_at)
       SELECT $1, r.agent_id, $2, r.id, 'manual', 'queued', r.name, $3
         FROM agent_routines r JOIN agents a ON a.id = r.agent_id
        WHERE r.id = $4 AND r.kagent_schedule_id = $5 AND a.org_id = $6 AND a.id = $7
          AND COALESCE(r.created_by_user_id, a.owner_user_id) = $2
       ON CONFLICT (id) DO NOTHING`,
      [id, link.user_id, created, link.id, link.schedule_id, link.org_id, link.agent_id],
    );
    const run = await this.getRun(id);
    if (run.routine_id !== link.id || run.agent_id !== link.agent_id || run.user_id !== link.user_id) {
      throw ApiError.notFound("no such Routine Run");
    }
    return run;
  }

  /** Publish a terminal upstream execution and its delivery in one commit.
   * The upstream execution ID identifies the Run across repeated reads. */
  async projectScheduledRun(
    chats: Pick<ChatStore, "createChatOn">,
    threads: Pick<ThreadStore, "latestTurn">,
    link: LinkedRoutineSchedule,
    outcome: {
      id: string; created: Date; completed: Date; scheduled: Date; trigger: "routine" | "manual";
      succeeded: boolean; prompt: string; result: string; error: string;
      usage: { tokensIn: number; tokensOut: number; total: number } | undefined;
    },
  ): Promise<void> {
    const run = await withTransaction(this.pool, async (db) => {
      const { rows: routines } = await db.query<{ name: string; delivery: "thread" | "new_chat"; model: string }>(
        `SELECT r.name, r.delivery, a.model FROM agent_routines r JOIN agents a ON a.id = r.agent_id
          WHERE r.id = $1 AND r.kagent_schedule_id = $2 AND a.id = $3 AND a.org_id = $4
            AND a.status = 'active' AND COALESCE(r.created_by_user_id,a.owner_user_id) = $5
          FOR UPDATE OF r`,
        [link.id, link.schedule_id, link.agent_id, link.org_id, link.user_id],
      );
      const routine = routines[0];
      if (!routine) return undefined;
      const { rows: [existing] } = await db.query<{ finished_at: string | null; routine_id: string | null }>(
        "SELECT finished_at, routine_id FROM agent_runs WHERE id = $1", [outcome.id],
      );
      if (existing && (existing.finished_at !== null || existing.routine_id !== link.id)) return undefined;

      const title = `${routine.name} — ${outcome.created.toISOString()}`;
      const execution = await chats.createChatOn(db, link.org_id, link.user_id, title, null);
      await db.query(
        `INSERT INTO agent_threads (id, agent_id, user_id, chat_id, title, type, routine_id)
         VALUES ($1, $2, $3, $4, $5, 'routine', $6)`,
        [outcome.id, link.agent_id, link.user_id, execution.id, title, link.id],
      );
      await insertEvent(db, execution.id, uuidv7(), userMessageEvent(outcome.prompt));
      const usage = { tokens_in: outcome.usage?.tokensIn ?? 0, tokens_out: outcome.usage?.tokensOut ?? 0, cost_usd: 0 };
      if (outcome.succeeded && outcome.result.trim()) {
        await insertEvent(db, execution.id, uuidv7(),
          assistantMessageEvent(1, 1, [{ type: "text", text: outcome.result }], usage, routine.model));
        const { rows: feeds } = await db.query<{ id: string; chat_id: string; live: boolean; generating: boolean }>(
          `SELECT t.id, t.chat_id, c.generating,
                  (c.deleted_at IS NULL AND c.archived_at IS NULL AND t.closed_at IS NULL) AS live
             FROM agent_threads t JOIN chats c ON c.id = t.chat_id
            WHERE t.routine_id = $1 AND t.agent_id = $2 AND t.user_id = $3 AND t.routine_feed
              AND $4::boolean FOR UPDATE OF t, c`,
          [link.id, link.agent_id, link.user_id, routine.delivery === "thread"],
        );
        const feed = feeds[0];
        if (feed && !feed.live) await db.query("UPDATE agent_threads SET routine_feed = false WHERE id = $1", [feed.id]);
        let destination: string;
        if (feed?.live && !feed.generating) {
          destination = feed.chat_id;
          await db.query("UPDATE agent_threads SET origin_thread_id = $2 WHERE id = $1", [feed.id, outcome.id]);
        } else {
          const output = await chats.createChatOn(db, link.org_id, link.user_id, routine.name, null);
          destination = output.id;
          await db.query(
            `INSERT INTO agent_threads (id, agent_id, user_id, chat_id, title, type, routine_id, routine_feed, origin_thread_id)
             VALUES ($1, $2, $3, $4, $5, 'user', $6, $7, $8)`,
            [uuidv7(), link.agent_id, link.user_id, destination, routine.name, link.id,
              routine.delivery === "thread" && !feed?.live, outcome.id],
          );
        }
        const turn = (await threads.latestTurn(destination, db)) + 1;
        await insertEvent(db, destination, outcome.id, postedMessageEvent(turn, outcome.result, routine.model));
      }

      const { rows } = await db.query<Record<string, unknown>>(
        `WITH r AS (
           INSERT INTO agent_runs (id, agent_id, user_id, thread_id, routine_id, trigger, status, summary,
                                   error_message, tokens, started_at, finished_at, created_at)
           VALUES ($1, $2, $3, $1, $4, $5, $6, $7, $8, $9, $10, $11, $10)
           ON CONFLICT (id) DO UPDATE SET thread_id = EXCLUDED.thread_id, status = EXCLUDED.status,
             summary = EXCLUDED.summary, error_message = EXCLUDED.error_message, tokens = EXCLUDED.tokens,
             started_at = EXCLUDED.started_at, finished_at = EXCLUDED.finished_at
           WHERE agent_runs.finished_at IS NULL AND agent_runs.routine_id = EXCLUDED.routine_id
             AND agent_runs.user_id = EXCLUDED.user_id
           RETURNING *)
         SELECT ${RUN_COLUMNS} FROM r`,
        [outcome.id, link.agent_id, link.user_id, link.id, outcome.trigger,
          outcome.succeeded ? outcome.result.trim() ? "succeeded" : "silent" : "failed",
          outcome.result.slice(0, 1_000) || routine.name, outcome.error || null,
          outcome.usage?.total ?? 0, outcome.created, outcome.completed],
      );
      await db.query(
        `INSERT INTO agent_routine_occurrences (id, routine_id, run_id, scheduled_for, status, attempts, last_error)
         VALUES ($1, $2, $1, $3, $4, 1, $5)
         ON CONFLICT (routine_id, scheduled_for) DO NOTHING`,
        [outcome.id, link.id, outcome.scheduled, outcome.succeeded ? "done" : "failed", outcome.error || null],
      );
      if (!rows[0]) throw ApiError.conflict("schedule_conflict", "Scheduled Run identity changed");
      return toRun(rows[0]);
    });
    if (run) this.mirrorRun(run, true);
  }

  async updateRun(runId: string, patch: UpdateRunInput): Promise<AgentRun> {
    const sets: string[] = [];
    const params: unknown[] = [runId];
    for (const key of UPDATE_COLUMNS) {
      if (!Object.hasOwn(patch, key)) continue;
      params.push(patch[key]);
      sets.push(`${key} = $${params.length}`);
    }
    if (sets.length === 0) return this.getRun(runId);
    const res = await this.pool.query<Record<string, unknown>>(
      `WITH r AS (
         UPDATE agent_runs SET ${sets.join(", ")} WHERE id = $1 RETURNING *)
       SELECT ${RUN_COLUMNS} FROM r`,
      params,
    );
    const row = res.rows[0];
    if (row === undefined) throw ApiError.notFound("no such run");
    const run = toRun(row);
    this.mirrorRun(run, patch.finished_at != null);
    // A status change moves the running tree of every ancestor chat.
    if (patch.status !== undefined && run.thread_id !== null) {
      await notifySubagentTree(this.pool, run.thread_id);
    }
    return run;
  }

  /** Mirrors one run row into ClickHouse; best-effort and never blocking. */
  private mirrorRun(run: AgentRun, exportTerminal: boolean, hosted?: HostedRunOutcome): void {
    const trace = this.trace;
    if (trace === undefined) return;
    void trace.trackWrite(this.mirrorContext(run.agent_id, run.thread_id)
      .then((ctx) => {
        if (ctx === null) return;
        return trace.recordTrace({
          trace_id: run.id,
          org_id: ctx.org_id,
          user_id: run.internal ? null : run.user_id,
          agent_id: run.agent_id,
          agent_name: ctx.agent_name,
          session_id: ctx.chat_id,
          thread_id: run.thread_id,
          parent_trace_id: run.parent_run_id,
          routine_id: run.routine_id,
          kagent_task_id: hosted?.taskId,
          kagent_session_id: hosted?.sessionId,
          approvals: hosted?.approvals,
          trigger: run.trigger,
          status: run.status,
          name: ctx.agent_name,
          summary: run.summary ?? "",
          error: run.error_message ?? "",
          started_at: new Date(run.started_at ?? run.created_at),
          finished_at: run.finished_at === null ? null : new Date(run.finished_at),
        }, exportTerminal);
      })
      .catch(() => {}));
  }

  private async mirrorContext(
    agentId: string,
    threadId: string | null,
  ): Promise<{ org_id: string; agent_name: string; chat_id: string | null } | null> {
    const res = await this.pool.query<{ org_id: string; agent_name: string; chat_id: string | null }>(
      `SELECT a.org_id, a.name AS agent_name, t.chat_id
       FROM agents a LEFT JOIN agent_threads t ON t.id = $2
       WHERE a.id = $1`,
      [agentId, threadId],
    );
    return res.rows[0] ?? null;
  }

  /** The chat's running run with the trace context the tool hook needs. */
  async runningRunTraceForChat(chatId: string): Promise<RunTraceContext | null> {
    const res = await this.pool.query<RunTraceContext>(
      `SELECT r.id AS run_id, a.org_id, CASE WHEN r.internal THEN NULL ELSE r.user_id END AS user_id,
              t.chat_id AS session_id, r.agent_id, a.name AS agent_name
       FROM agent_runs r
       JOIN agent_threads t ON t.id = r.thread_id
       JOIN agents a ON a.id = r.agent_id
       WHERE t.chat_id = $1 AND r.status IN ('queued', 'running')
       ORDER BY r.created_at ASC, r.id ASC LIMIT 1`,
      [chatId],
    );
    return res.rows[0] ?? null;
  }

  /** Org activity log with the agent name. When a viewer is supplied the
   *  same visibility predicate as the agent list applies. */
  async listActivity(orgId: string, filters: ActivityFilters = {}, viewer?: UserRow): Promise<AgentActivityEntry[]> {
    const params: unknown[] = [orgId];
    let where = "a.org_id = $1 AND NOT r.internal";
    if (viewer !== undefined) {
      params.push(viewer.role === "admin", viewer.id);
      where += ` AND ${visiblePredicate("a")} AND ($2 OR r.user_id=$3)`;
    }
    if (filters.agent_id !== undefined) {
      params.push(filters.agent_id);
      where += ` AND r.agent_id = $${params.length}`;
    }
    if (filters.status !== undefined) {
      params.push(filters.status);
      where += ` AND r.status = $${params.length}`;
    }
    if (filters.trigger !== undefined) {
      params.push(filters.trigger);
      where += ` AND r.trigger = $${params.length}`;
    }
    if (filters.since !== undefined) {
      params.push(filters.since);
      where += ` AND r.created_at >= $${params.length}::timestamptz`;
    }
    params.push(pageLimit(filters.limit), Math.max(0, filters.offset ?? 0));
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT ${RUN_COLUMNS}, a.name AS agent_name
       FROM agent_runs r JOIN agents a ON a.id = r.agent_id
       WHERE ${where}
       ORDER BY r.created_at DESC, r.id DESC
       LIMIT $${params.length - 1} OFFSET $${params.length}`,
      params,
    );
    return res.rows.map((row) => ({ ...toRun(row), agent_name: row.agent_name as string }));
  }

  async listRoutineRuns(
    agentId: string,
    routineId: string,
    filters: { limit?: number; before?: string } = {},
  ): Promise<AgentRun[]> {
    const params: unknown[] = [agentId, routineId];
    let where = "r.agent_id = $1 AND r.routine_id = $2";
    if (filters.before !== undefined) {
      params.push(filters.before);
      where += ` AND r.created_at < $${params.length}::timestamptz`;
    }
    params.push(pageLimit(filters.limit));
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT ${RUN_COLUMNS} FROM agent_runs r WHERE ${where}
       ORDER BY r.created_at DESC, r.id DESC LIMIT $${params.length}`,
      params,
    );
    return res.rows.map(toRun);
  }

  /** The agent's routines, each with its newest run. */
  async listRoutines(agentId: string): Promise<AgentRoutine[]> {
    const routines = await listRoutines(this.pool, agentId);
    if (routines.length === 0) return routines;
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT DISTINCT ON (r.routine_id) ${RUN_COLUMNS}
       FROM agent_runs r
       WHERE r.routine_id = ANY($1::uuid[])
       ORDER BY r.routine_id, r.created_at DESC, r.id DESC`,
      [routines.map((routine) => routine.id)],
    );
    const lastByRoutine = new Map(res.rows.map((row) => [row.routine_id as string, toRun(row)]));
    return routines.map((routine) => ({ ...routine, last_run: lastByRoutine.get(routine.id) ?? null }));
  }
}

/** Durable steps as read in Activity over HTTP or the member socket. */
export function runStepsWire(steps: AgentRunStep[]): WireAgentRunStep[] {
  return steps.map((step) => ({
    kind:
      step.type === "user_message"
        ? "user"
        : step.type === "assistant_text"
          ? "assistant"
          : step.type === "tool_call"
            ? "tool"
            : "file",
    name: step.name ?? null,
    status: step.is_error === true ? "error" : "ok",
    detail: step.text ?? (step.type === "file" ? (step.paths ?? []).join("\n") : null),
    at: step.ts,
    call_id: step.call_id ?? null,
    is_error: step.is_error ?? null,
  }));
}
