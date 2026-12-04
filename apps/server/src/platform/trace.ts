// GenAI traces go to the configured OTLP endpoint. ClickHouse keeps only
// call facts used by Guild analytics. Payloads are never mirrored locally.

import { createHash } from "node:crypto";
import { clickhouseDateTime64, type ClickhouseClient } from "./clickhouse.js";
import type { PlatformPool } from "./db.js";
import { errorText, primaryTeamId } from "./usage.js";

const otlpId = (value: string, length: number) => createHash("sha256").update(value).digest("hex").slice(0, length);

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
  kagent_task_id?: string;
  kagent_session_id?: string;
  approvals?: { approved: number; denied: number };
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
      this.ready = this.client.execute(
        "CREATE TABLE IF NOT EXISTS agent_spans (" +
          "span_id UUID, trace_id UUID, org_id UUID, user_id Nullable(UUID), session_id Nullable(UUID), " +
          "span_type LowCardinality(String), status LowCardinality(String), " +
          "start_time DateTime64(3), duration_ms UInt32 DEFAULT 0, model String, provider String, " +
          "tokens_in UInt32, tokens_out UInt32, reasoning_tokens UInt32, cost_usd Float64, " +
          "caller LowCardinality(String)" +
          ") ENGINE = MergeTree PARTITION BY toYYYYMM(start_time) ORDER BY (org_id, trace_id, start_time) " +
          "TTL toDateTime(start_time) + INTERVAL 90 DAY",
      ).catch((error: unknown) => {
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

  /** Export the Run after its terminal transition commits. */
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
          "guild.turn.id": trace.kagent_task_id ? trace.trace_id : undefined,
          "a2a.task.id": trace.kagent_task_id,
          "guild.kagent.session.id": trace.kagent_session_id,
          "guild.approvals.approved": trace.approvals?.approved,
          "guild.approvals.denied": trace.approvals?.denied,
          "guild.parent_run.id": trace.parent_trace_id,
          "guild.run.trigger": trace.trigger,
          "guild.routine.id": trace.routine_id,
          "guild.run.status": trace.status,
        });
    }
    return Promise.resolve();
  }

  /** Export the span and record the call facts for analytics. */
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
    } else if (span.span_type === "run" && span.run_id && span.parent_span_id && span.end_time) {
      const attributes = Object.fromEntries(Object.entries(span.attributes ?? {}).filter(([, value]) =>
        typeof value === "string" || typeof value === "number" ||
        (Array.isArray(value) && value.every((item) => typeof item === "string")),
      )) as Record<string, string | number | string[]>;
      this.exportSpan(span.trace_id, span.span_id, span.parent_span_id, span.name, span.start_time, span.end_time,
        span.status === "error", attributes);
    }
    return this.trackWrite(this.writeSpan(span));
  }

  async runTraceparent(runId: string): Promise<string | undefined> {
    if (!this.otlpEndpoint) return undefined;
    const identity = await this.runIdentity(runId);
    return `00-${otlpId(identity?.root_id ?? runId, 32)}-${otlpId(runId, 16)}-01`;
  }

  private async runIdentity(traceId: string) {
    return this.pool?.query<{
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
    const timestamp = (value: Date) => String(BigInt(value.getTime()) * 1_000_000n);
    const send = async () => {
      const headers = new Headers({ "content-type": "application/json" });
      const identity = await this.runIdentity(traceId);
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
                traceId: otlpId(identity?.root_id ?? traceId, 32),
                spanId: otlpId(spanId, 16),
                parentSpanId: parentId ? otlpId(parentId, 16) : undefined,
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
          org_id: span.org_id,
          user_id: span.user_id ?? null,
          session_id: span.session_id ?? null,
          span_type: span.span_type,
          status: span.status ?? "ok",
          start_time: clickhouseDateTime64(start),
          duration_ms: Math.min(4_294_967_295, Math.round(duration)),
          model: span.model ?? "",
          provider: span.provider ?? "",
          tokens_in: span.tokens_in ?? 0,
          tokens_out: span.tokens_out ?? 0,
          reasoning_tokens: span.reasoning_tokens ?? 0,
          cost_usd: span.cost_usd ?? 0,
          caller: span.caller ?? "",
        },
      ]);
      if (span.session_id) {
        await this.pool?.query(
          "SELECT pg_notify('guild_activity_list', json_build_object('org_id', $1::text)::text)",
          [span.org_id],
        ).catch((error: unknown) => console.warn(`activity analytics notification dropped: ${errorText(error)}`));
      }
    } catch (error) {
      console.warn(`agent span row dropped: ${errorText(error)}`);
    }
  }

  /** Record one LLM call with its gateway request ID. */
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

  async callCounts(orgId: string, runId: string): Promise<{ call_count: number; tool_count: number }> {
    await this.ensureOnce();
    const rows = await this.client.query(
      "SELECT countIf(span_type = 'llm') AS call_count, countIf(span_type = 'tool') AS tool_count " +
        "FROM agent_spans WHERE org_id = toUUID(?) AND trace_id = toUUID(?)",
      [orgId, runId],
    );
    return { call_count: Number(rows[0]?.call_count ?? 0), tool_count: Number(rows[0]?.tool_count ?? 0) };
  }

  /** Per-chat token, cost and error totals for the listed chat ids. A chat
   *  with no spans is absent. */
  async sessionTotals(
    orgId: string,
    sessionIds: string[],
  ): Promise<Map<string, { tokens_in: number; tokens_out: number; cost_usd: number; errors: number; calls: number; tool_calls: number }>> {
    const out = new Map<string, { tokens_in: number; tokens_out: number; cost_usd: number; errors: number; calls: number; tool_calls: number }>();
    if (sessionIds.length === 0) return out;
    await this.ensureOnce();
    const list = sessionIds.map((id) => `toUUID('${id.replace(/'/g, "")}')`).join(", ");
    const rows = await this.client.query(
      "SELECT session_id, sum(tokens_in) AS tokens_in, sum(tokens_out) AS tokens_out, " +
        "sum(cost_usd) AS cost_usd, countIf(status = 'error') AS errors, " +
        "countIf(span_type = 'llm') AS calls, countIf(span_type = 'tool') AS tool_calls " +
        `FROM agent_spans WHERE org_id = toUUID(?) AND session_id IN (${list}) GROUP BY session_id`,
      [orgId],
    );
    for (const row of rows) {
      out.set(String(row["session_id"]), {
        tokens_in: Number(row["tokens_in"] ?? 0),
        tokens_out: Number(row["tokens_out"] ?? 0),
        cost_usd: Number(row["cost_usd"] ?? 0),
        errors: Number(row["errors"] ?? 0),
        calls: Number(row["calls"] ?? 0),
        tool_calls: Number(row["tool_calls"] ?? 0),
      });
    }
    return out;
  }

}
