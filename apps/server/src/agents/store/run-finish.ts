// Export terminal Guild Runs over OTLP.

import type { TraceRecordInput, TraceStore } from "../../platform/trace.js";
import type { PlatformPool } from "../../platform/db.js";
import { threadEventText } from "../../platform/domain/thread-events.js";
import { kagentEventId } from "../../platform/store/turn-commands.js";

async function runTraceRow(pool: PlatformPool, runId: string): Promise<Record<string, unknown> | null> {
  const res = await pool.query<Record<string, unknown>>(
    `SELECT r.id, r.agent_id, CASE WHEN r.internal THEN NULL ELSE r.user_id END AS user_id,
            r.thread_id, r.routine_id, r.parent_run_id,
            r.trigger, r.status,
            r.started_at, r.finished_at, r.created_at,
            a.org_id, a.name AS agent_name, t.chat_id
     FROM agent_runs r
     JOIN agents a ON a.id = r.agent_id
     LEFT JOIN agent_threads t ON t.id = r.thread_id
     WHERE r.id = $1 AND r.finished_at IS NOT NULL`,
    [runId],
  );
  return res.rows[0] ?? null;
}

async function hostedMessages(pool: PlatformPool, chatId: string, runId: string) {
  const replyId = kagentEventId(`result:${runId}`);
  const { rows } = await pool.query<{ id: string; type: string; payload: Record<string, unknown> }>(
    `SELECT id, type, payload FROM thread_events
     WHERE chat_id = $1 AND ((id = $2 AND type = 'user_message') OR (id = $3 AND type = 'assistant_message'))`,
    [chatId, runId, replyId],
  );
  const input = rows.find(({ id }) => id === runId);
  const output = rows.find(({ id }) => id === replyId);
  const message = (event: typeof input, role: string, limit: number) => {
    const content = event && threadEventText(event.type, event.payload).slice(0, limit);
    const blocks = event?.payload.blocks;
    const summary = role === "assistant" && Array.isArray(blocks)
      ? blocks.filter((block) => block?.type === "reasoning" && typeof block.text === "string")
        .map((block) => block.text as string).join("\n\n").slice(0, 4_000)
      : "";
    const parts = [
      ...(summary ? [{ type: "reasoning", content: summary }] : []),
      ...(content ? [{ type: "text", content }] : []),
    ];
    return parts.length > 0 ? JSON.stringify([{ role, parts }]) : undefined;
  };
  return { input: message(input, "user", 4_000), output: message(output, "assistant", 16_000) };
}

export function mirrorFinishedRun(
  pool: PlatformPool,
  trace: TraceStore | undefined,
  runId: string,
  hosted?: Pick<TraceRecordInput, "kagent_task_id" | "kagent_session_id" | "approvals">,
): Promise<void> {
  if (trace === undefined) return Promise.resolve();
  return trace.trackWrite(runTraceRow(pool, runId).then(async (row) => {
    if (row === null) return;
    const chatId = row["chat_id"] === null ? null : String(row["chat_id"]);
    const messages = hosted && chatId !== null && trace.capturesOtlpContent
      ? await hostedMessages(pool, chatId, runId).catch(() => undefined)
      : undefined;
    await trace.recordTrace({
      ...hosted,
      ...messages,
      trace_id: String(row["id"]),
      org_id: String(row["org_id"]),
      user_id: row["user_id"] === null ? null : String(row["user_id"]),
      agent_id: String(row["agent_id"]),
      agent_name: String(row["agent_name"] ?? ""),
      session_id: chatId,
      thread_id: row["thread_id"] === null ? null : String(row["thread_id"]),
      parent_trace_id: row["parent_run_id"] === null ? null : String(row["parent_run_id"]),
      routine_id: row["routine_id"] === null ? null : String(row["routine_id"]),
      trigger: String(row["trigger"]),
      status: String(row["status"]),
      started_at: new Date((row["started_at"] ?? row["created_at"]) as string | Date),
      finished_at: row["finished_at"] === null ? null : new Date(row["finished_at"] as string | Date),
    });
  }).catch(() => {}));
}
