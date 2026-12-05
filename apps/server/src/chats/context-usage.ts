// Archived context usage feeds the member socket and the Thread context route.
import type { WsServerMsg } from "../hub/protocol.js";
import type { GatewayStore } from "../platform/store/gateway.js";
import {
  assistantEntriesSinceHead,
  entriesSinceHeadAfter,
  type DurableQueryable,
} from "../storage/postgres/queries.js";

interface HistoricalMessage {
  role: string;
  model?: string;
  stopReason?: string;
  usage?: { totalTokens: number; input: number; output: number; cacheRead: number; cacheWrite: number };
  content?: string | { type: string; text?: string; thinking?: string; name?: string; arguments?: unknown }[];
  sections?: Record<string, string | null>;
  toolsAdded?: unknown[];
  toolsRemoved?: unknown[];
}

interface HistoricalEntry {
  id: string | number;
  model?: HistoricalMessage[];
}

function estimatedTokens(message: HistoricalMessage): number {
  const blocks = message.content ?? [];
  const tokens = (chars: number) => Math.ceil(chars / 3.5);
  if (message.role === "system") {
    const text = typeof blocks === "string" ? blocks : blocks
      .filter((block) => block.type === "text").map((block) => block.text ?? "").join("\n");
    const prompt = [text, ...Object.values(message.sections ?? {})].filter(Boolean).join("\n\n");
    return tokens(prompt.length) + tokens(message.toolsAdded?.length ? JSON.stringify(message.toolsAdded).length : 0)
      + tokens(message.toolsRemoved?.length ? JSON.stringify(message.toolsRemoved).length : 0);
  }
  if (typeof blocks === "string") return tokens(blocks.length);
  let chars = 0;
  for (const block of blocks) {
    if (block.type === "text") chars += block.text?.length ?? 0;
    else if (message.role === "user" || message.role === "toolResult") chars += 4_800;
    else if (block.type === "thinking") chars += block.thinking?.length ?? 0;
    else chars += (block.name?.length ?? 0) + (JSON.stringify(block.arguments) ?? "undefined").length;
  }
  return tokens(chars);
}

/** Entries after the measured request read for the estimate. */
const TRAILING_ENTRIES = 500;

/** The context window of a model whose route sets none. */
export const DEFAULT_CONTEXT_WINDOW = 128_000;

export interface ContextUsageReads {
  /** The durable entries the measurement is read from. */
  readonly pool: DurableQueryable;
  readonly gatewayStore: Pick<GatewayStore, "aliasOf">;
}

/** Latest measured context, including the answer and cached input. A head
 *  change (reset/compaction) invalidates measurements of the old prefix.
 *  Reads immutable entries directly, so it works without starting a
 *  worker. Records are JSON text and may carry characters JSONB rejects, so
 *  the parse happens here. */
export async function contextUsage(
  db: DurableQueryable,
  orgId: string,
  chatId: string,
): Promise<{ tokens: number; model: string } | null> {
  let measured: { id: number; tokens: number; model: string } | null = null;
  for (const record of await assistantEntriesSinceHead(db, orgId, chatId, 50)) {
    const entry = JSON.parse(record) as HistoricalEntry;
    const message = entry.model?.find((m) => m.role === "assistant");
    if (message === undefined || message.role !== "assistant") continue;
    if (message.stopReason === "error" || message.stopReason === "aborted") continue;
    const usage = message.usage;
    if (usage && message.model !== undefined) {
      const tokens = usage.totalTokens || usage.input + usage.output + usage.cacheRead + usage.cacheWrite;
      if (Number.isFinite(tokens) && tokens > 0) measured = { id: Number(entry.id), tokens, model: message.model };
    }
    break;
  }
  let tokens = measured?.tokens ?? 0;
  let model = measured?.model ?? null;
  for (const record of await entriesSinceHeadAfter(db, orgId, chatId, measured?.id ?? 0, TRAILING_ENTRIES)) {
    const entry = JSON.parse(record) as HistoricalEntry;
    for (const message of entry.model ?? []) {
      // A failed or aborted reply is not part of the next request.
      if (message.role === "assistant" && (message.stopReason === "error" || message.stopReason === "aborted"))
        continue;
      tokens += estimatedTokens(message);
      if (model === null && message.role === "assistant" && message.model) model = message.model;
    }
  }
  return tokens > 0 && model !== null ? { tokens, model } : null;
}

/** The `context_usage` frame for one chat. */
export async function contextUsageMsg(ctx: ContextUsageReads, orgId: string, chatId: string): Promise<WsServerMsg> {
  const usage = await contextUsage(ctx.pool, orgId, chatId);
  const usageModel = usage?.model ?? null;
  const alias = usageModel === null ? null : await ctx.gatewayStore.aliasOf(orgId, usageModel);
  return {
    type: "context_usage",
    chat_id: chatId,
    tokens: usage?.tokens ?? null,
    usage_model: usageModel,
    usage_model_alias: alias,
  };
}
