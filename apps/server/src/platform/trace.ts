// Agent observability store — ClickHouse. One trace is one agent run (or a
// plain chat turn when no run exists); spans are the LLM calls, tool calls
// and delegated runs inside it. Sessions group traces by chat. The run
// lifecycle mirrors agent_runs into agent_traces; the gateway and the tool
// hook append spans. Payload bodies land in llm_payloads unless payload
// tracing is disabled (GUILD_TRACE_PAYLOADS=0); a request stores only the
// messages its predecessor in the trace did not carry, and the read path
// rebuilds the full body from that chain. Same degradation rules as
// the usage sink: an unreachable ClickHouse never breaks a model call, a
// tool call or the approval gate — failures are logged and dropped. The
// tables are TS-owned (idempotent DDL on first use).

import { createHash } from "node:crypto";
import { clickhouseDateTime, clickhouseDateTime64, type ClickhouseClient } from "./clickhouse.js";
import type { PlatformPool } from "./db.js";
import { errorText, primaryTeamId } from "./usage.js";

/** The zero uuid: "no parent" on a payload row and "no chain row yet". */
const NO_PARENT = "00000000-0000-0000-0000-000000000000";

/** The stored body cap; a longer request is cut like before. */
const MAX_PAYLOAD_CHARS = 2_000_000;

/** Guard for a corrupt or cyclic parent chain on the read path. */
const MAX_CHAIN_DEPTH = 128;

/** sha256 hex of one JSON value — a chat message, used to prove that the
 *  parent's history is a prefix of the new request. */
function hashJson(value: unknown): string {
  return createHash("sha256").update(JSON.stringify(value)).digest("hex");
}

/** The `messages` array of a raw OpenAI request body, or null when the body
 *  is not JSON or carries no array. */
function requestMessages(body: string): unknown[] | null {
  try {
    const parsed = JSON.parse(body) as Record<string, unknown>;
    const messages = parsed["messages"];
    return Array.isArray(messages) ? messages : null;
  } catch {
    return null;
  }
}

/** Rebuilds one request body from its delta chain (leaf first, root last).
 *  The root carries the whole history; each descendant carries only the
 *  messages appended since its parent. Every other field comes from the
 *  leaf, because the leaf is the request that ran. */
function rebuildRequest(chain: Record<string, unknown>[]): string {
  const ordered = [...chain].reverse();
  const root = ordered[0];
  const leaf = chain[0];
  if (root === undefined || leaf === undefined) return "";
  try {
    const base = JSON.parse(String(leaf["body"])) as Record<string, unknown>;
    const rootBody = JSON.parse(String(root["body"])) as Record<string, unknown>;
    const messages = Array.isArray(rootBody["messages"]) ? [...(rootBody["messages"] as unknown[])] : [];
    for (const row of ordered.slice(1)) {
      const delta = JSON.parse(String(row["body"])) as Record<string, unknown>;
      if (Array.isArray(delta["messages"])) messages.push(...(delta["messages"] as unknown[]));
    }
    base["messages"] = messages;
    return JSON.stringify(base);
  } catch {
    return String(leaf["body"] ?? "");
  }
}

export type SpanType = "llm" | "tool" | "run";
export type SpanStatus = "ok" | "error" | "running";

export interface TraceSpanInput {
  span_id: string;
  trace_id: string;
  /** The agent run id; null for a plain chat turn. */
  run_id?: string | null;
  parent_span_id?: string | null;
  org_id: string;
  user_id?: string | null;
  /** The chat id: the session that groups traces. */
  session_id?: string | null;
  chat_id?: string | null;
  name: string;
  span_type: SpanType;
  status?: SpanStatus;
  start_time: Date;
  end_time?: Date | null;
  duration_ms?: number;
  model?: string;
  provider?: string;
  tokens_in?: number;
  tokens_out?: number;
  reasoning_tokens?: number;
  cost_usd?: number;
  error?: string;
  input?: string;
  output?: string;
  attributes?: Record<string, unknown>;
  /** The gateway request id (LLM spans); also the payload join key. */
  request_id?: string | null;
  systemInstructions?: string;
  /** 'model' or 'judge' for LLM spans; empty otherwise. */
  caller?: string;
}

export interface TraceRecordInput {
  trace_id: string;
  org_id: string;
  user_id?: string | null;
  agent_id?: string | null;
  agent_name?: string;
  session_id?: string | null;
  thread_id?: string | null;
  parent_trace_id?: string | null;
  routine_id?: string | null;
  trigger?: string;
  status?: string;
  name?: string;
  summary?: string;
  error?: string;
  started_at: Date;
  finished_at?: Date | null;
  input?: string;
  output?: string;
}

export interface LlmTraceCall {
  ts: Date;
  request_id: string;
  org_id: string;
  user_id: string | null;
  session_id: string;
  /** The agent run this call belongs to; null outside an agent run. */
  run_id?: string | null;
  /** Caller-supplied chat context (the in-app lanes; null elsewhere). */
  chat_id: string | null;
  conversation_id: number | null;
  turn: number | null;
  /** 'model' (gateway) or 'judge' (self-reported by the approval gate). */
  caller: string;
  /** Why the call happened: 'turn-step', 'approval-gate:<tool>:<call_id>'… */
  cause: string;
  model: string;
  provider: string;
  tokens_in: number;
  tokens_out: number;
  reasoning_tokens: number;
  cost_usd: number;
  duration_ms: number;
  finish_reason: string;
  stream: boolean;
  error: string;
  /** Judge rows only; null for model calls. */
  verdict: boolean | null;
  verdict_reason: string;
  input?: string;
  output?: string;
  systemInstructions?: string;
  prompt_chars: number;
  completion_chars: number;
}

export interface TraceFilters {
  orgId: string;
  excludeSessions?: readonly string[];
  /** Member scoping: when set, only this user's traces. */
  userId?: string;
  from?: Date;
  to?: Date;
  agentId?: string;
  status?: string;
  trigger?: string;
  /** Free-text over the agent name and the run summary. */
  query?: string;
  parentTraceId?: string;
  /** One chat's traces (the session detail). */
  sessionId?: string;
  limit: number;
  offset: number;
}

export interface SpanFilters {
  orgId: string;
  excludeSessions?: readonly string[];
  userId?: string;
  from?: Date;
  to?: Date;
  spanType?: SpanType;
  traceId?: string;
  sessionId?: string;
  caller?: string;
  model?: string;
  status?: string;
  /** Free-text over the span name and the model. */
  query?: string;
  limit: number;
  offset: number;
}

export interface SessionFilters {
  orgId: string;
  excludeSessions?: readonly string[];
  userId?: string;
  from?: Date;
  to?: Date;
  query?: string;
  limit: number;
  offset: number;
}

function applyTraceVisibility(
  where: string[],
  binds: (string | number)[],
  visibility: Pick<TraceFilters, "userId" | "excludeSessions">,
): void {
  excludeInternalSessions(where, binds, visibility.excludeSessions);
  if (visibility.userId !== undefined) {
    where.push("user_id = toUUID(?)");
    binds.push(visibility.userId);
  }
}

function excludeInternalSessions(where: string[], binds: (string | number)[], ids: readonly string[] = []): void {
  if (ids.length === 0) return;
  where.push(`(session_id IS NULL OR session_id NOT IN (${ids.map(() => "toUUID(?)").join(", ")}))`);
  binds.push(...ids);
}

const SPAN_COLUMNS =
  "span_id, trace_id, run_id, parent_span_id, org_id, user_id, session_id, chat_id, " +
  "name, span_type, status, start_time, end_time, duration_ms, model, provider, " +
  "tokens_in, tokens_out, reasoning_tokens, cost_usd, error, input, output, attributes, request_id, caller";

const TRACE_COLUMNS =
  "trace_id, org_id, user_id, agent_id, agent_name, session_id, thread_id, parent_trace_id, " +
  "routine_id, trigger, status, name, summary, error, started_at, finished_at, updated_at";

export class TraceStore {
  private ready: Promise<void> | null = null;
  /** Writes started and not yet settled (they never reject). */
  private readonly writes = new Set<Promise<void>>();

  private activeExports = 0;
  private readonly exportQueue: (() => void)[] = [];

  constructor(
    readonly client: ClickhouseClient,
    /** Request/response payload capture (GUILD_TRACE_PAYLOADS, default on;
     *  "0" turns the bodies off). */
    private readonly tracePayloads: boolean,
    private readonly otlpEndpoint?: string,
    private readonly pool?: PlatformPool,
    private readonly includeUserEmail = true,
  ) {}

  get capturesOtlpContent(): boolean {
    return Boolean(this.otlpEndpoint && this.tracePayloads);
  }

  /** Idempotent DDL for the trace tables; runs once per sink. */
  ensureOnce(): Promise<void> {
    if (this.ready === null) {
      this.ready = this.client
        .execute(
          "CREATE TABLE IF NOT EXISTS agent_traces (" +
            "trace_id UUID, org_id UUID, user_id Nullable(UUID), agent_id Nullable(UUID), " +
            "agent_name String DEFAULT '', session_id Nullable(UUID), thread_id Nullable(UUID), " +
            "parent_trace_id Nullable(UUID), routine_id Nullable(UUID), " +
            "trigger LowCardinality(String) DEFAULT '', status LowCardinality(String) DEFAULT '', " +
            "name String DEFAULT '', summary String DEFAULT '', error String DEFAULT '', " +
            "started_at DateTime64(3), finished_at Nullable(DateTime64(3)), updated_at DateTime64(3)" +
            ") ENGINE = ReplacingMergeTree(updated_at) PARTITION BY toYYYYMM(started_at) " +
            "ORDER BY (org_id, trace_id) TTL toDateTime(started_at) + INTERVAL 180 DAY",
        )
        .then(() =>
          this.client.execute(
            "CREATE TABLE IF NOT EXISTS agent_spans (" +
              "span_id UUID, trace_id UUID, run_id Nullable(UUID), parent_span_id Nullable(UUID), " +
              "org_id UUID, user_id Nullable(UUID), session_id Nullable(UUID), chat_id Nullable(UUID), " +
              "name String, span_type LowCardinality(String), status LowCardinality(String) DEFAULT 'ok', " +
              "start_time DateTime64(3), end_time Nullable(DateTime64(3)), duration_ms UInt32 DEFAULT 0, " +
              "model String DEFAULT '', provider String DEFAULT '', " +
              "tokens_in UInt32 DEFAULT 0, tokens_out UInt32 DEFAULT 0, reasoning_tokens UInt32 DEFAULT 0, " +
              "cost_usd Float64 DEFAULT 0, error String DEFAULT '', " +
              "input String DEFAULT '' CODEC(ZSTD(3)), output String DEFAULT '' CODEC(ZSTD(3)), " +
              "attributes String DEFAULT '{}' CODEC(ZSTD(3)), request_id Nullable(UUID), " +
              "caller LowCardinality(String) DEFAULT ''" +
              ") ENGINE = MergeTree PARTITION BY toYYYYMM(start_time) ORDER BY (org_id, trace_id, start_time) " +
              "TTL toDateTime(start_time) + INTERVAL 90 DAY",
          ),
        )
        .then(() =>
          this.client.execute(
            "CREATE TABLE IF NOT EXISTS llm_payloads (" +
              "ts DateTime, request_id UUID, org_id UUID, " +
              "kind LowCardinality(String), body String CODEC(ZSTD(3)), " +
              `parent_request_id UUID DEFAULT '${NO_PARENT}', prefix_count UInt32 DEFAULT 0` +
              ") ENGINE = MergeTree PARTITION BY toYYYYMM(ts) ORDER BY (request_id, kind) " +
              "TTL toDateTime(ts) + INTERVAL 14 DAY",
          ),
        )
        // Columns added after the table shipped: an existing table keeps its
        // rows and gets them with defaults (prefix_count 0 = a full body).
        .then(() =>
          this.client.execute(
            "ALTER TABLE llm_payloads " +
              `ADD COLUMN IF NOT EXISTS parent_request_id UUID DEFAULT '${NO_PARENT}', ` +
              "ADD COLUMN IF NOT EXISTS prefix_count UInt32 DEFAULT 0",
          ),
        )
        // The write-path index: the newest request of one trace, by trace.
        // The payload table is ordered by request id, so a parent lookup
        // there would scan the whole table on every model call.
        .then(() =>
          this.client.execute(
            "CREATE TABLE IF NOT EXISTS llm_payload_chains (" +
              "ts DateTime64(3), org_id UUID, trace_id UUID, request_id UUID, " +
              "message_count UInt32 DEFAULT 0, last_hash String DEFAULT ''" +
              ") ENGINE = MergeTree PARTITION BY toYYYYMM(ts) ORDER BY (org_id, trace_id, ts, request_id) " +
              "TTL toDateTime(ts) + INTERVAL 14 DAY",
          ),
        )
        .catch((error: unknown) => {
          // Reset so a later call retries the DDL (ClickHouse may have been
          // down at first use).
          this.ready = null;
          throw error;
        });
    }
    return this.ready;
  }

  /** Resolves once every write started before (or while) it waits has
   *  landed or been dropped: a fire-and-forget row is readable after it.
   *  Tests read ClickHouse after it instead of sleeping. */
  async idle(): Promise<void> {
    while (this.writes.size > 0) await Promise.all([...this.writes]);
  }

  /** Give completed telemetry a chance to leave before the process exits. */
  async drain(timeoutMs: number): Promise<void> {
    let timer: ReturnType<typeof setTimeout> | undefined;
    try {
      await Promise.race([
        this.idle(),
        new Promise<void>((resolve) => { timer = setTimeout(resolve, timeoutMs); }),
      ]);
    } finally {
      if (timer !== undefined) clearTimeout(timer);
    }
  }

  trackWrite(write: Promise<void>): Promise<void> {
    this.writes.add(write);
    void write.then(() => this.writes.delete(write));
    return write;
  }

  /** Records one run (or updates it: ReplacingMergeTree keeps the newest
   *  `updated_at` row). Every failure is logged and dropped. */
  recordTrace(trace: TraceRecordInput, exportTerminal = true): Promise<void> {
    if (exportTerminal && trace.finished_at) {
      this.exportSpan(trace.trace_id, trace.trace_id, trace.parent_trace_id, "invoke_agent",
        trace.started_at, trace.finished_at, trace.status === "failed", {
          "gen_ai.operation.name": "invoke_agent",
          "gen_ai.agent.id": trace.agent_id,
          "gen_ai.agent.name": trace.agent_name,
          "gen_ai.input.messages": this.capturesOtlpContent ? trace.input : undefined,
          "gen_ai.output.messages": this.capturesOtlpContent ? trace.output : undefined,
          "gen_ai.conversation.id": trace.session_id,
          "guild.run.id": trace.trace_id,
          "guild.parent_run.id": trace.parent_trace_id,
          "guild.run.trigger": trace.trigger,
          "guild.routine.id": trace.routine_id,
          "guild.run.status": trace.status,
        });
    }
    return this.trackWrite(this.writeTrace(trace));
  }

  private async writeTrace(trace: TraceRecordInput): Promise<void> {
    try {
      await this.ensureOnce();
      await this.client.insert("agent_traces", [
        {
          trace_id: trace.trace_id,
          org_id: trace.org_id,
          user_id: trace.user_id ?? null,
          agent_id: trace.agent_id ?? null,
          agent_name: trace.agent_name ?? "",
          session_id: trace.session_id ?? null,
          thread_id: trace.thread_id ?? null,
          parent_trace_id: trace.parent_trace_id ?? null,
          routine_id: trace.routine_id ?? null,
          trigger: trace.trigger ?? "",
          status: trace.status ?? "queued",
          name: trace.name ?? "",
          summary: (trace.summary ?? "").slice(0, 4000),
          error: (trace.error ?? "").slice(0, 4000),
          started_at: clickhouseDateTime64(trace.started_at),
          finished_at:
            trace.finished_at === null || trace.finished_at === undefined
              ? null
              : clickhouseDateTime64(trace.finished_at),
          updated_at: clickhouseDateTime64(new Date()),
        },
      ]);
    } catch (error) {
      console.warn(`agent trace row dropped: ${errorText(error)}`);
    }
  }

  /** Records one span (LLM call, tool call, or synthetic step). */
  recordSpan(span: TraceSpanInput): Promise<void> {
    if (span.run_id && span.end_time && (span.span_type === "llm" || span.span_type === "tool")) {
      const modelCall = span.span_type === "llm";
      const operation = modelCall ? "chat" : "execute_tool";
      const target = modelCall ? span.model : span.name;
      const callId = modelCall ? undefined : span.attributes?.call_id;
      const parentCallId = modelCall ? undefined : span.attributes?.parent_call_id;
      // Nested calls can finish before their parent. Derive both IDs from the
      // recorded call identity so export order does not affect the tree.
      const spanId = typeof callId === "string" && callId ? `${span.run_id}:tool:${callId}` : span.span_id;
      const parentId = typeof parentCallId === "string" && parentCallId
        ? `${span.run_id}:tool:${parentCallId}`
        : span.run_id;
      this.exportSpan(span.trace_id, spanId, parentId, target ? `${operation} ${target}` : operation,
        span.start_time, span.end_time, span.status === "error", {
          "gen_ai.operation.name": operation,
          "gen_ai.conversation.id": span.session_id,
          "gen_ai.provider.name": span.provider,
          "gen_ai.request.model": span.model,
          "gen_ai.response.finish_reasons": typeof span.attributes?.finish_reason === "string" && span.attributes.finish_reason
            ? [span.attributes.finish_reason] : undefined,
          "guild.model.cost_usd": modelCall ? span.cost_usd : undefined,
          "gen_ai.system_instructions": modelCall && this.capturesOtlpContent ? span.systemInstructions : undefined,
          "gen_ai.usage.input_tokens": span.tokens_in,
          "gen_ai.usage.output_tokens": span.tokens_out,
          "gen_ai.usage.reasoning.output_tokens": span.reasoning_tokens || undefined,
          "gen_ai.tool.name": modelCall ? undefined : span.name,
          "gen_ai.tool.call.id": typeof callId === "string" ? callId : undefined,
          "guild.run.id": span.run_id,
          [modelCall ? "gen_ai.input.messages" : "gen_ai.tool.call.arguments"]:
            this.capturesOtlpContent ? span.input : undefined,
          [modelCall ? "gen_ai.output.messages" : "gen_ai.tool.call.result"]:
            this.capturesOtlpContent ? span.output : undefined,
        }, modelCall ? 3 : 1);
    }
    return this.trackWrite(this.writeSpan(span));
  }

  private exportSpan(
    traceId: string,
    spanId: string,
    parentId: string | null | undefined,
    name: string,
    start: Date,
    end: Date,
    failed: boolean,
    attributes: Record<string, string | number | string[] | null | undefined>,
    kind = 1,
  ): void {
    if (!this.otlpEndpoint) return;
    if (this.exportQueue.length >= 256) {
      console.warn("OTLP trace export queue full");
      return;
    }
    const endpoint = this.otlpEndpoint;
    const id = (value: string, length: number) => createHash("sha256").update(value).digest("hex").slice(0, length);
    const timestamp = (value: Date) => String(BigInt(value.getTime()) * 1_000_000n);
    const send = async () => {
      const headers = new Headers({ "content-type": "application/json" });
      const identity = await this.pool?.query<{
        root_id: string;
        user_id: string | null;
        user_email: string | null;
        org_id: string;
        chat_id: string | null;
        thread_id: string;
        thread_type: string | null;
        execution_role: string | null;
        root_execution_role: string | null;
        trigger: string;
        root_trigger: string;
        agent_id: string;
        agent_name: string;
      }>(`WITH RECURSIVE ancestors AS (
           SELECT id, parent_run_id, user_id, internal, thread_id, agent_id, trigger, 0 AS depth
           FROM agent_runs WHERE id = $1
           UNION ALL
           SELECT r.id, r.parent_run_id, r.user_id, r.internal, r.thread_id, r.agent_id, r.trigger, a.depth + 1
           FROM ancestors a JOIN agent_runs r ON r.id = a.parent_run_id
           WHERE a.depth < 32
         )
         SELECT root.id AS root_id, CASE WHEN root.internal THEN NULL ELSE root.user_id END AS user_id,
                member.email AS user_email, a.org_id, t.chat_id, current_run.thread_id, current_run.trigger, root.trigger AS root_trigger,
                current_thread.type AS thread_type, current_thread.execution_role,
                t.execution_role AS root_execution_role, a.id AS agent_id, a.name AS agent_name
         FROM (SELECT * FROM ancestors ORDER BY depth DESC LIMIT 1) root
         JOIN ancestors current_run ON current_run.depth = 0
         JOIN agents a ON a.id = current_run.agent_id
         LEFT JOIN users member ON $2::boolean AND NOT root.internal
           AND member.id = root.user_id AND member.org_id = a.org_id
         LEFT JOIN agent_threads t ON t.id = root.thread_id
         LEFT JOIN agent_threads current_thread ON current_thread.id = current_run.thread_id`, [traceId, this.includeUserEmail])
        .then((result) => result.rows[0]).catch(() => undefined);
      const teamId = identity?.user_id
        ? await primaryTeamId(this.pool ?? null, identity.user_id, identity.org_id).catch(() => null)
        : null;
      const otlpAttributes = Object.entries({
        ...attributes,
        "gen_ai.conversation.id": identity?.chat_id ?? attributes["gen_ai.conversation.id"],
        "gen_ai.agent.id": identity?.agent_id ?? attributes["gen_ai.agent.id"],
        "gen_ai.agent.name": identity?.agent_name ?? attributes["gen_ai.agent.name"],
        "user.id": identity?.user_id,
        "user.email": identity?.user_email,
        "guild.org.id": identity?.org_id,
        "guild.team.id": teamId,
        "guild.thread.id": identity?.thread_id,
        "guild.thread.type": identity?.thread_type,
        "guild.run.trigger": identity?.trigger ?? attributes["guild.run.trigger"],
        "guild.run.execution_role": identity?.execution_role,
        "guild.root_run.trigger": identity?.root_trigger,
        "guild.root_run.execution_role": identity?.root_execution_role,
      }).flatMap<{ key: string; value: {
        stringValue?: string;
        intValue?: string;
        doubleValue?: number;
        arrayValue?: { values: { stringValue: string }[] };
      } }>(([key, value]) => {
        if (value == null || value === "") return [];
        if (Array.isArray(value)) {
          return [{ key, value: { arrayValue: { values: value.map((item) => ({ stringValue: item })) } } }];
        }
        if (typeof value === "string") return [{ key, value: { stringValue: value } }];
        if (key === "guild.model.cost_usd") return [{ key, value: { doubleValue: value } }];
        return [{ key, value: { intValue: String(value) } }];
      });
      if (failed) otlpAttributes.push({ key: "error.type", value: { stringValue: "operation_failed" } });
      const response = await fetch(endpoint, {
        method: "POST",
        headers,
        redirect: "error",
        signal: AbortSignal.timeout(5_000),
        body: JSON.stringify({
          resourceSpans: [{
            resource: { attributes: [{ key: "service.name", value: { stringValue: "guild" } }] },
            scopeSpans: [{
              scope: { name: "guild.genai" },
              spans: [{
                traceId: id(identity?.root_id ?? traceId, 32),
                spanId: id(spanId, 16),
                parentSpanId: parentId ? id(parentId, 16) : undefined,
                name,
                kind,
                startTimeUnixNano: timestamp(start),
                endTimeUnixNano: timestamp(end),
                attributes: otlpAttributes,
                status: { code: failed ? 2 : 0 },
              }],
            }],
          }],
        }),
      });
      await response.body?.cancel();
      if (!response.ok) console.warn(`OTLP trace export failed (HTTP ${response.status})`);
    };
    void this.trackWrite(new Promise<void>((resolve) => {
      this.exportQueue.push(() => {
        this.activeExports++;
        void send().catch(() => console.warn("OTLP trace export failed")).finally(() => {
          this.activeExports--;
          resolve();
          this.exportQueue.shift()?.();
        });
      });
      if (this.activeExports < 8) this.exportQueue.shift()?.();
    }));
  }

  private async writeSpan(span: TraceSpanInput): Promise<void> {
    try {
      await this.ensureOnce();
      const start = span.start_time;
      const end = span.end_time ?? null;
      const duration = span.duration_ms ?? (end === null ? 0 : Math.max(0, end.getTime() - start.getTime()));
      await this.client.insert("agent_spans", [
        {
          span_id: span.span_id,
          trace_id: span.trace_id,
          run_id: span.run_id ?? null,
          parent_span_id: span.parent_span_id ?? null,
          org_id: span.org_id,
          user_id: span.user_id ?? null,
          session_id: span.session_id ?? null,
          chat_id: span.chat_id ?? null,
          name: span.name,
          span_type: span.span_type,
          status: span.status ?? "ok",
          start_time: clickhouseDateTime64(start),
          end_time: end === null ? null : clickhouseDateTime64(end),
          duration_ms: Math.min(4_294_967_295, Math.round(duration)),
          model: span.model ?? "",
          provider: span.provider ?? "",
          tokens_in: span.tokens_in ?? 0,
          tokens_out: span.tokens_out ?? 0,
          reasoning_tokens: span.reasoning_tokens ?? 0,
          cost_usd: span.cost_usd ?? 0,
          error: (span.error ?? "").slice(0, 2000),
          input: span.span_type === "llm" ? "" : (span.input ?? "").slice(0, 200_000),
          output: span.span_type === "llm" ? "" : (span.output ?? "").slice(0, 200_000),
          attributes: JSON.stringify(span.attributes ?? {}).slice(0, 20_000),
          request_id: span.request_id ?? null,
          caller: span.caller ?? "",
        },
      ]);
    } catch (error) {
      console.warn(`agent span row dropped: ${errorText(error)}`);
    }
  }

  /** Records one LLM call as an `llm` span. The span id is the request id,
   *  which is also the payload join key. */
  async record(call: LlmTraceCall): Promise<void> {
    const traceId = call.run_id ?? call.chat_id ?? call.request_id;
    await this.recordSpan({
      span_id: call.request_id,
      trace_id: traceId,
      run_id: call.run_id ?? null,
      org_id: call.org_id,
      user_id: call.user_id,
      session_id: call.chat_id,
      chat_id: call.chat_id,
      name: call.caller === "judge" ? "approval judge" : "model call",
      span_type: "llm",
      status: call.error === "" ? "ok" : "error",
      start_time: new Date(call.ts.getTime() - call.duration_ms),
      end_time: call.ts,
      duration_ms: call.duration_ms,
      input: call.input,
      systemInstructions: call.systemInstructions,
      output: call.output,
      model: call.model,
      provider: call.provider,
      tokens_in: call.tokens_in,
      tokens_out: call.tokens_out,
      reasoning_tokens: call.reasoning_tokens,
      cost_usd: call.cost_usd,
      error: call.error,
      attributes: {
        caller: call.caller,
        cause: call.cause,
        conversation_id: call.conversation_id,
        turn: call.turn,
        finish_reason: call.finish_reason,
        stream: call.stream,
        verdict: call.verdict,
        verdict_reason: call.verdict_reason,
        prompt_chars: call.prompt_chars,
        completion_chars: call.completion_chars,
        session_id: call.session_id,
      },
      request_id: call.request_id,
      caller: call.caller,
    });
  }

  /** Records one payload row; a no-op (not an error) when payload tracing
   *  is disabled. A request stores the whole body only when no earlier
   *  request of the same trace is its prefix; otherwise it stores the new
   *  messages and points at its parent (`traceId` is the run id, else the
   *  chat id, else the request id). Failures are logged and dropped. */
  recordPayload(
    requestId: string,
    orgId: string,
    kind: "request" | "response",
    body: string,
    traceId: string = requestId,
  ): Promise<void> {
    if (!this.tracePayloads) return Promise.resolve();
    return this.trackWrite(this.writePayload(requestId, orgId, kind, body, traceId));
  }

  private async writePayload(
    requestId: string,
    orgId: string,
    kind: "request" | "response",
    body: string,
    traceId: string,
  ): Promise<void> {
    try {
      await this.ensureOnce();
      const now = new Date();
      const ts = clickhouseDateTime64(now);
      const row: Record<string, unknown> = {
        ts: clickhouseDateTime(now),
        request_id: requestId,
        org_id: orgId,
        kind,
        body: body.slice(0, MAX_PAYLOAD_CHARS),
        parent_request_id: NO_PARENT,
        prefix_count: 0,
      };
      const messages = kind === "request" ? requestMessages(body) : null;
      if (messages === null || messages.length === 0) {
        await this.client.insert("llm_payloads", [row]);
        return;
      }
      const parent = await this.chainParent(orgId, traceId);
      const last = messages[messages.length - 1];
      const prefix =
        parent !== null &&
        parent.messageCount > 0 &&
        parent.messageCount <= messages.length &&
        hashJson(messages[parent.messageCount - 1]) === parent.lastHash
          ? parent.messageCount
          : 0;
      if (prefix > 0 && parent !== null) {
        const parsed = JSON.parse(body) as Record<string, unknown>;
        parsed["messages"] = messages.slice(prefix);
        const delta = JSON.stringify(parsed);
        // A delta longer than the cap would cut JSON mid-value and break the
        // chain. Fall back to the capped full body, which reads as before.
        if (delta.length <= MAX_PAYLOAD_CHARS) {
          row["body"] = delta;
          row["parent_request_id"] = parent.requestId;
          row["prefix_count"] = prefix;
        }
      }
      await this.client.insert("llm_payloads", [row]);
      await this.client.insert("llm_payload_chains", [
        {
          ts,
          org_id: orgId,
          trace_id: traceId,
          request_id: requestId,
          message_count: messages.length,
          last_hash: hashJson(last),
        },
      ]);
    } catch (error) {
      console.warn(`llm trace payload dropped: ${errorText(error)}`);
    }
  }

  /** The newest request of one trace, as the write path needs it: the row to
   *  point at and the proof that a new request extends it. */
  private async chainParent(
    orgId: string,
    traceId: string,
  ): Promise<{ requestId: string; messageCount: number; lastHash: string } | null> {
    const rows = await this.client.query(
      "SELECT request_id, message_count, last_hash FROM llm_payload_chains " +
        "WHERE org_id = toUUID(?) AND trace_id = toUUID(?) ORDER BY ts DESC, request_id DESC LIMIT 1",
      [orgId, traceId],
    );
    const row = rows[0];
    if (row === undefined) return null;
    return {
      requestId: String(row["request_id"]),
      messageCount: Number(row["message_count"]),
      lastHash: String(row["last_hash"]),
    };
  }

  /** Trace rows (newest first) with their span aggregates. */
  async traces(filter: TraceFilters): Promise<{ rows: Record<string, unknown>[]; total: number }> {
    const where: string[] = ["org_id = toUUID(?)"];
    const binds: (string | number)[] = [filter.orgId];
    applyTraceVisibility(where, binds, filter);
    if (filter.from !== undefined) {
      where.push("started_at >= toDateTime64(?, 3)");
      binds.push(clickhouseDateTime64(filter.from));
    }
    if (filter.to !== undefined) {
      where.push("started_at <= toDateTime64(?, 3)");
      binds.push(clickhouseDateTime64(filter.to));
    }
    if (filter.agentId !== undefined) {
      where.push("agent_id = toUUID(?)");
      binds.push(filter.agentId);
    }
    if (filter.status !== undefined) {
      where.push("status = ?");
      binds.push(filter.status);
    }
    if (filter.trigger !== undefined) {
      where.push("trigger = ?");
      binds.push(filter.trigger);
    }
    if (filter.parentTraceId !== undefined) {
      where.push("parent_trace_id = toUUID(?)");
      binds.push(filter.parentTraceId);
    }
    if (filter.sessionId !== undefined) {
      where.push("session_id = toUUID(?)");
      binds.push(filter.sessionId);
    }
    if (filter.query !== undefined && filter.query !== "") {
      where.push(
        "(positionCaseInsensitive(summary, ?) > 0 OR positionCaseInsensitive(agent_name, ?) > 0 OR positionCaseInsensitive(name, ?) > 0)",
      );
      binds.push(filter.query, filter.query, filter.query);
    }
    const predicate = where.join(" AND ");
    await this.ensureOnce();
    const totalRes = await this.client.query(
      `SELECT count() AS total FROM agent_traces FINAL WHERE ${predicate}`,
      binds,
    );
    const rows = await this.client.query(
      `SELECT ${TRACE_COLUMNS} FROM agent_traces FINAL WHERE ${predicate} ` +
        "ORDER BY started_at DESC, trace_id DESC LIMIT ? OFFSET ?",
      [...binds, filter.limit, filter.offset],
    );
    const aggregates = await this.spanAggregates(
      filter.orgId,
      rows.map((row) => String(row["trace_id"])),
      filter,
    );
    return {
      rows: rows.map((row) => ({ ...row, ...(aggregates.get(String(row["trace_id"])) ?? {}) })),
      total: countOf(totalRes),
    };
  }

  /** One trace row with its spans and direct child traces. */
  async trace(
    orgId: string,
    traceId: string,
    visibility: Pick<TraceFilters, "userId" | "excludeSessions"> = {},
  ): Promise<{
    trace: Record<string, unknown> | null;
    spans: Record<string, unknown>[];
    children: Record<string, unknown>[];
  }> {
    await this.ensureOnce();
    const where = ["org_id = toUUID(?)"];
    const binds: (string | number)[] = [orgId];
    applyTraceVisibility(where, binds, visibility);
    const predicate = where.join(" AND ");
    const traces = await this.client.query(
      `SELECT ${TRACE_COLUMNS} FROM agent_traces FINAL WHERE ${predicate} AND trace_id = toUUID(?) LIMIT 1`,
      [...binds, traceId],
    );
    if (traces.length === 0) return { trace: null, spans: [], children: [] };
    const spans = await this.client.query(
      `SELECT ${SPAN_COLUMNS} FROM agent_spans WHERE ${predicate} AND trace_id = toUUID(?) ` +
        "ORDER BY start_time ASC, span_id ASC",
      [...binds, traceId],
    );
    const children = await this.client.query(
      `SELECT ${TRACE_COLUMNS} FROM agent_traces FINAL WHERE ${predicate} AND parent_trace_id = toUUID(?) ` +
        "ORDER BY started_at ASC, trace_id ASC",
      [...binds, traceId],
    );
    const trace = traces[0] ?? null;
    if (trace !== null) Object.assign(trace, spanTotals(spans));
    const childAggregates = await this.spanAggregates(
      orgId,
      children.map((row) => String(row["trace_id"])),
      visibility,
    );
    return {
      trace,
      spans,
      children: children.map((row) => ({
        ...row,
        ...(childAggregates.get(String(row["trace_id"])) ?? {}),
      })),
    };
  }

  /** Filtered spans (newest first) + the total matching count. */
  async spans(filter: SpanFilters): Promise<{ rows: Record<string, unknown>[]; total: number }> {
    const where: string[] = ["org_id = toUUID(?)"];
    const binds: (string | number)[] = [filter.orgId];
    if (filter.spanType !== undefined) {
      where.push("span_type = ?");
      binds.push(filter.spanType);
    }
    applyTraceVisibility(where, binds, filter);
    if (filter.from !== undefined) {
      where.push("start_time >= toDateTime64(?, 3)");
      binds.push(clickhouseDateTime64(filter.from));
    }
    if (filter.to !== undefined) {
      where.push("start_time <= toDateTime64(?, 3)");
      binds.push(clickhouseDateTime64(filter.to));
    }
    if (filter.traceId !== undefined) {
      where.push("trace_id = toUUID(?)");
      binds.push(filter.traceId);
    }
    if (filter.sessionId !== undefined) {
      where.push("session_id = toUUID(?)");
      binds.push(filter.sessionId);
    }
    if (filter.caller !== undefined) {
      where.push("caller = ?");
      binds.push(filter.caller);
    }
    if (filter.model !== undefined) {
      where.push("model = ?");
      binds.push(filter.model);
    }
    if (filter.status !== undefined) {
      where.push("status = ?");
      binds.push(filter.status);
    }
    if (filter.query !== undefined && filter.query !== "") {
      where.push("(positionCaseInsensitive(name, ?) > 0 OR positionCaseInsensitive(model, ?) > 0)");
      binds.push(filter.query, filter.query);
    }
    const predicate = where.join(" AND ");
    await this.ensureOnce();
    const totalRes = await this.client.query(`SELECT count() AS total FROM agent_spans WHERE ${predicate}`, binds);
    const rows = await this.client.query(
      `SELECT ${SPAN_COLUMNS} FROM agent_spans WHERE ${predicate} ` +
        "ORDER BY start_time DESC, span_id DESC LIMIT ? OFFSET ?",
      [...binds, filter.limit, filter.offset],
    );
    return { rows, total: countOf(totalRes) };
  }

  /** Sessions (chats) with their trace, call and token totals. */
  async sessions(filter: SessionFilters): Promise<{ rows: Record<string, unknown>[]; total: number }> {
    const where: string[] = ["org_id = toUUID(?)", "session_id IS NOT NULL"];
    const binds: (string | number)[] = [filter.orgId];
    applyTraceVisibility(where, binds, filter);
    if (filter.from !== undefined) {
      where.push("start_time >= toDateTime64(?, 3)");
      binds.push(clickhouseDateTime64(filter.from));
    }
    if (filter.to !== undefined) {
      where.push("start_time <= toDateTime64(?, 3)");
      binds.push(clickhouseDateTime64(filter.to));
    }
    const predicate = where.join(" AND ");
    await this.ensureOnce();
    const totals = await this.client.query(
      `SELECT count(DISTINCT session_id) AS total FROM agent_spans WHERE ${predicate}`,
      binds,
    );
    const rows = await this.client.query(
      "SELECT session_id, " +
        "count(DISTINCT trace_id) AS traces, countIf(span_type = 'llm') AS calls, " +
        "countIf(span_type = 'tool') AS tool_calls, " +
        "sum(tokens_in) AS tokens_in, sum(tokens_out) AS tokens_out, sum(cost_usd) AS cost_usd, " +
        "min(start_time) AS started_at, max(coalesce(end_time, start_time)) AS ended_at, " +
        "countIf(status = 'error') AS errors " +
        `FROM agent_spans WHERE ${predicate} GROUP BY session_id ` +
        "ORDER BY ended_at DESC LIMIT ? OFFSET ?",
      [...binds, filter.limit, filter.offset],
    );
    return { rows, total: countOf(totals) };
  }

  /** Totals for the activity header + the daily series. */
  async summary(filter: {
    orgId: string;
    userId?: string;
    from: Date;
    to: Date;
    excludeSessions?: readonly string[];
  }): Promise<Record<string, unknown>> {
    const where = ["org_id = toUUID(?)", "start_time >= toDateTime64(?, 3)", "start_time <= toDateTime64(?, 3)"];
    const binds: (string | number)[] = [
      filter.orgId,
      clickhouseDateTime64(filter.from),
      clickhouseDateTime64(filter.to),
    ];
    applyTraceVisibility(where, binds, filter);
    const predicate = where.join(" AND ");
    await this.ensureOnce();
    const totals = await this.client.query(
      "SELECT countIf(span_type = 'llm') AS calls, countIf(span_type = 'tool') AS tool_calls, " +
        "countIf(status = 'error') AS errors, " +
        "sum(tokens_in) AS tokens_in, sum(tokens_out) AS tokens_out, sum(reasoning_tokens) AS reasoning_tokens, " +
        "sum(cost_usd) AS cost_usd, quantile(0.5)(duration_ms) AS p50_ms, quantile(0.95)(duration_ms) AS p95_ms " +
        `FROM agent_spans WHERE ${predicate}`,
      binds,
    );
    const traceWhere = ["org_id = toUUID(?)", "started_at >= toDateTime64(?, 3)", "started_at <= toDateTime64(?, 3)"];
    const traceBinds: (string | number)[] = [
      filter.orgId,
      clickhouseDateTime64(filter.from),
      clickhouseDateTime64(filter.to),
    ];
    applyTraceVisibility(traceWhere, traceBinds, filter);
    const traces = await this.client.query(
      `SELECT count() AS traces, countIf(status = 'failed') AS failed FROM agent_traces FINAL WHERE ${traceWhere.join(" AND ")}`,
      traceBinds,
    );
    const byDay = await this.client.query(
      "SELECT toStartOfDay(start_time) AS day, countIf(span_type = 'llm') AS calls, " +
        "sum(tokens_in) AS tokens_in, sum(tokens_out) AS tokens_out, sum(cost_usd) AS cost_usd, " +
        "quantile(0.95)(duration_ms) AS p95_ms " +
        `FROM agent_spans WHERE ${predicate} GROUP BY day ORDER BY day`,
      binds,
    );
    return {
      totals: {
        ...(totals[0] ?? {}),
        traces: Number(traces[0]?.["traces"] ?? 0),
        failed_traces: Number(traces[0]?.["failed"] ?? 0),
      },
      by_day: byDay,
    };
  }

  /** The stored request/response bodies for one span (admin only). */
  async payloads(
    orgId: string,
    spanId: string,
    excludeSessions: readonly string[] = [],
  ): Promise<Record<string, unknown>[]> {
    await this.ensureOnce();
    if (excludeSessions.length > 0) {
      const where = ["org_id = toUUID(?)", "span_id = toUUID(?)"];
      const binds: (string | number)[] = [orgId, spanId];
      excludeInternalSessions(where, binds, excludeSessions);
      const visible = await this.client.query(
        `SELECT span_id FROM agent_spans WHERE ${where.join(" AND ")} LIMIT 1`,
        binds,
      );
      if (visible.length === 0) return [];
    }
    const rows = await this.client.query(
      "SELECT kind, body, parent_request_id, prefix_count FROM llm_payloads " +
        "WHERE org_id = toUUID(?) AND request_id = toUUID(?) ORDER BY kind",
      [orgId, spanId],
    );
    const request = rows.find((row) => row["kind"] === "request");
    if (request === undefined || Number(request["prefix_count"]) === 0) return rows;
    const chain: Record<string, unknown>[] = [request];
    let parentId = String(request["parent_request_id"]);
    while (parentId !== NO_PARENT && chain.length < MAX_CHAIN_DEPTH) {
      const parent = (
        await this.client.query(
          "SELECT kind, body, parent_request_id, prefix_count FROM llm_payloads " +
            "WHERE org_id = toUUID(?) AND request_id = toUUID(?) AND kind = 'request' LIMIT 1",
          [orgId, parentId],
        )
      )[0];
      if (parent === undefined) break;
      chain.push(parent);
      parentId = String(parent["parent_request_id"]);
    }
    const body = rebuildRequest(chain);
    return rows.map((row) => (row === request ? { ...row, body } : row));
  }

  /** One trace's model and tool call counts, counted as the trace list
   *  counts them. A run's trace id is the run id. */
  async callCounts(orgId: string, traceId: string): Promise<{ call_count: number; tool_count: number }> {
    await this.ensureOnce();
    const row = (await this.spanAggregates(orgId, [traceId])).get(traceId);
    return { call_count: Number(row?.["call_count"] ?? 0), tool_count: Number(row?.["tool_count"] ?? 0) };
  }

  /** Per-run model and tool call counts for the listed run ids (a run's
   *  trace id is the run id). Ids without spans are absent. */
  async runCallCounts(
    orgId: string,
    runIds: string[],
  ): Promise<Map<string, { call_count: number; tool_count: number }>> {
    const out = new Map<string, { call_count: number; tool_count: number }>();
    const rows = await this.spanAggregates(orgId, runIds);
    for (const [id, row] of rows) {
      out.set(id, { call_count: Number(row["call_count"] ?? 0), tool_count: Number(row["tool_count"] ?? 0) });
    }
    return out;
  }

  /** Per-chat token, cost and error totals for the listed chat ids. A chat
   *  with no spans is absent. */
  async sessionTotals(
    orgId: string,
    sessionIds: string[],
  ): Promise<Map<string, { tokens_in: number; tokens_out: number; cost_usd: number; errors: number }>> {
    const out = new Map<string, { tokens_in: number; tokens_out: number; cost_usd: number; errors: number }>();
    if (sessionIds.length === 0) return out;
    await this.ensureOnce();
    const list = sessionIds.map((id) => `toUUID('${id.replace(/'/g, "")}')`).join(", ");
    const rows = await this.client.query(
      "SELECT session_id, sum(tokens_in) AS tokens_in, sum(tokens_out) AS tokens_out, " +
        "sum(cost_usd) AS cost_usd, countIf(status = 'error') AS errors " +
        `FROM agent_spans WHERE org_id = toUUID(?) AND session_id IN (${list}) GROUP BY session_id`,
      [orgId],
    );
    for (const row of rows) {
      out.set(String(row["session_id"]), {
        tokens_in: Number(row["tokens_in"] ?? 0),
        tokens_out: Number(row["tokens_out"] ?? 0),
        cost_usd: Number(row["cost_usd"] ?? 0),
        errors: Number(row["errors"] ?? 0),
      });
    }
    return out;
  }

  /** Per-trace span totals for the listed trace ids. */
  private async spanAggregates(
    orgId: string,
    traceIds: string[],
    visibility: Pick<TraceFilters, "userId" | "excludeSessions"> = {},
  ): Promise<Map<string, Record<string, unknown>>> {
    const out = new Map<string, Record<string, unknown>>();
    if (traceIds.length === 0) return out;
    const list = traceIds.map((id) => `toUUID('${id.replace(/'/g, "")}')`).join(", ");
    const where = ["org_id = toUUID(?)", `trace_id IN (${list})`];
    const binds: (string | number)[] = [orgId];
    applyTraceVisibility(where, binds, visibility);
    const rows = await this.client.query(
      "SELECT trace_id, count() AS span_count, countIf(span_type = 'llm') AS call_count, " +
        "countIf(span_type = 'tool') AS tool_count, countIf(status = 'error') AS error_count, " +
        "sum(tokens_in) AS tokens_in, sum(tokens_out) AS tokens_out, sum(reasoning_tokens) AS reasoning_tokens, " +
        "sum(cost_usd) AS cost_usd, max(duration_ms) AS longest_ms " +
        `FROM agent_spans WHERE ${where.join(" AND ")} GROUP BY trace_id`,
      binds,
    );
    for (const row of rows) out.set(String(row["trace_id"]), row);
    return out;
  }
}

/** Span totals for one trace, from the rows already loaded. */
function spanTotals(spans: Record<string, unknown>[]): Record<string, unknown> {
  let tokensIn = 0;
  let tokensOut = 0;
  let reasoningTokens = 0;
  let costUsd = 0;
  let longestMs = 0;
  let calls = 0;
  let tools = 0;
  let errors = 0;
  const number = (value: unknown): number => (typeof value === "number" ? value : Number(value ?? 0) || 0);
  for (const span of spans) {
    tokensIn += number(span["tokens_in"]);
    tokensOut += number(span["tokens_out"]);
    reasoningTokens += number(span["reasoning_tokens"]);
    costUsd += number(span["cost_usd"]);
    longestMs = Math.max(longestMs, number(span["duration_ms"]));
    if (span["span_type"] === "llm") calls += 1;
    if (span["span_type"] === "tool") tools += 1;
    if (span["status"] === "error") errors += 1;
  }
  return {
    span_count: spans.length,
    call_count: calls,
    tool_count: tools,
    error_count: errors,
    tokens_in: tokensIn,
    tokens_out: tokensOut,
    reasoning_tokens: reasoningTokens,
    cost_usd: costUsd,
    longest_ms: longestMs,
  };
}

function countOf(rows: Record<string, unknown>[]): number {
  const value = Object.values(rows[0] ?? {})[0];
  if (typeof value === "number") return value;
  if (typeof value === "string") return Number(value) || 0;
  return 0;
}
