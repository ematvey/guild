// Authorized conversation history with optional ClickHouse call aggregates.

import { readsWholeOrg } from "../domain/access.js";
import type { FastifyInstance, FastifyRequest } from "fastify";
import { ApiError } from "../errors.js";
import { queryParam, requireUser } from "./error.js";
import { isUuid } from "../time.js";
import type { ConversationRow } from "../store/conversation-history.js";
import type { IdentityCtx, InfraContext } from "../route-contexts.js";

const MAX_LIMIT = 500;
const DEFAULT_LIMIT = 100;

/** RFC 3339 or YYYY-MM-DD, same contract as the usage routes. */
function parseDate(s: string, field: string): Date {
  const rfc = /^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2}:\d{2})(\.\d+)?(Z|[+-]\d{2}:\d{2})$/.exec(s);
  if (rfc) {
    const date = new Date(s);
    if (!Number.isNaN(date.getTime())) return date;
  }
  const day = /^(\d{4})-(\d{2})-(\d{2})$/.exec(s);
  if (day) return new Date(`${s}T00:00:00Z`);
  throw ApiError.badRequest(`${field} must be RFC 3339 or YYYY-MM-DD`);
}

function limitOf(req: FastifyRequest): number {
  const raw = queryParam(req, "limit");
  if (raw === undefined) return DEFAULT_LIMIT;
  const value = Number(raw);
  if (!Number.isInteger(value) || value < 1 || value > MAX_LIMIT) {
    throw ApiError.badRequest(`limit must be an integer in [1, ${MAX_LIMIT}]`);
  }
  return value;
}

function offsetOf(req: FastifyRequest): number {
  const raw = queryParam(req, "offset");
  if (raw === undefined) return 0;
  const value = Number(raw);
  if (!Number.isInteger(value) || value < 0) throw ApiError.badRequest("offset must be a nonnegative integer");
  return value;
}

function uuidFilter(req: FastifyRequest, name: string): string | undefined {
  const value = queryParam(req, name);
  if (value === undefined || value === "") return undefined;
  if (!isUuid(value)) throw ApiError.badRequest(`invalid ${name}: ${value}`);
  return value;
}

function windowOf(req: FastifyRequest): { from: Date; to: Date } {
  const from = queryParam(req, "from");
  const to = queryParam(req, "to");
  return {
    from: from === undefined ? new Date(Date.now() - 7 * 86_400_000) : parseDate(from, "from"),
    to: to === undefined ? new Date(Date.now() + 86_400_000) : parseDate(to, "to"),
  };
}

export function registerActivityRoutes(app: FastifyInstance, ctx: IdentityCtx, infra: InfraContext): void {
  /** The same access policy governs the transcript and its analytics. */
  const viewer = async (req: FastifyRequest) => requireUser(ctx, req);

  /** The page's token, cost and error totals, keyed by chat id. An
   *  unreachable ClickHouse degrades to no totals, like every activity
   *  read. */
  const chatTotals = async (orgId: string, chatIds: string[]) => {
    try {
      return await infra.trace.sessionTotals(orgId, chatIds);
    } catch {
      return new Map<string, { tokens_in: number; tokens_out: number; cost_usd: number; errors: number; calls: number; tool_calls: number }>();
    }
  };

  const renderConversation = (
    row: ConversationRow,
    totals: { tokens_in: number; tokens_out: number; cost_usd: number; errors: number; calls: number; tool_calls: number } | undefined,
  ) => ({
    ...row,
    tokens_in: totals?.tokens_in ?? 0,
    tokens_out: totals?.tokens_out ?? 0,
    cost_usd: totals?.cost_usd ?? 0,
    errors: totals?.errors ?? 0,
    calls: totals?.calls ?? 0,
    tool_calls: totals?.tool_calls ?? 0,
  });

  /** The org's conversations, newest activity first. A member reads only
   *  their own rows; an admin reads the whole org and may narrow it to one
   *  owner with `user`. */
  app.get("/api/v1/activity/conversations", async (req) => {
    const user = await viewer(req);
    const window = windowOf(req);
    const agent = uuidFilter(req, "agent");
    const owner = readsWholeOrg(user) ? uuidFilter(req, "user") : user.id;
    const q = queryParam(req, "q");
    const result = await infra.conversationHistory.list({
      orgId: user.org_id,
      userId: owner,
      includeBackground: user.role === "admin" && queryParam(req, "background") === "true",
      from: window.from,
      to: window.to,
      ...(agent === undefined ? {} : { agentId: agent }),
      ...(q === undefined || q === "" ? {} : { query: q }),
      limit: limitOf(req),
      offset: offsetOf(req),
    });
    const totals = await chatTotals(
      user.org_id,
      result.rows.map((row) => row.id),
    );
    return JSON.stringify({
      conversations: result.rows.map((row) => renderConversation(row, totals.get(row.id))),
      total: result.total,
    });
  });

  /** One page of durable thread events. The cursor reads older pages. */
  app.get("/api/v1/activity/conversations/:id", async (req) => {
    const user = await requireUser(ctx, req);
    const id = (req.params as Record<string, string>)["id"] ?? "";
    if (!isUuid(id)) throw ApiError.badRequest(`invalid conversation id: ${id}`);
    const rawBefore = queryParam(req, "before");
    const before = rawBefore === undefined || rawBefore === "" ? undefined : Number(rawBefore);
    if (before !== undefined && (!Number.isSafeInteger(before) || before < 0)) {
      throw ApiError.badRequest("before must be a nonnegative integer");
    }
    const detail = await infra.conversationHistory.detail(user, id, {
      ...(before === undefined ? {} : { beforeSeq: before }),
      limit: limitOf(req),
    });
    if (detail === null) throw ApiError.notFound("no such conversation");
    const totals = await chatTotals(user.org_id, [id]);
    return JSON.stringify({
      conversation: renderConversation(detail.header, totals.get(id)),
      related_threads: detail.relatedThreads,
      items: [],
      events: detail.events,
      has_more: detail.hasMore,
    });
  });

}
