// Authorized conversation browsing over the same thread log used by chat.

import type {
  ConversationRow,
  ActivityConversationRow,
  ConversationMessageItem,
  ThreadEventRow,
  ConversationThread,
} from "@guild/wire/rest";
import { canReadOwned, ownerScope, readsWholeOrg } from "../domain/access.js";
import type { TraceStore } from "../trace.js";
import { threadEventText } from "../domain/thread-events.js";
import type { ThreadStore } from "./thread.js";
import type { UserRow } from "./identity.js";
import type { PlatformPool } from "../db.js";
import { pgTimestampToRfc3339, utcText } from "../time.js";

export type { ConversationRow } from "@guild/wire/rest";

const RUN_COUNTS = `SELECT count(*)::int AS runs,
  count(*) FILTER (WHERE r.status IN ('queued','running'))::int AS open_runs,
  count(*) FILTER (WHERE r.status = 'failed')::int AS failed_runs
  FROM agent_runs r`;

export interface ConversationFilters {
  includeBackground?: boolean;
  orgId: string;
  /** When set, only this owner's conversations (a member's own history). */
  userId?: string;
  from?: Date;
  to?: Date;
  agentId?: string;
  query?: string;
  limit: number;
  offset: number;
}

const legacyRoles: Partial<Record<ThreadEventRow["event"]["type"], ConversationMessageItem["role"]>> = {
  user_message: "user", assistant_message: "assistant", system_message: "system",
  turn_error: "error", compaction: "compaction",
  child_spawned: "system", child_result: "system", child_closed: "system",
};

function legacyMessages(events: ThreadEventRow[]): ConversationMessageItem[] {
  return events.flatMap(({ seq, event, created_at }) => {
    const role = legacyRoles[event.type];
    if (role === undefined) return [];
    const text = event.type === "turn_error" ? event.message : threadEventText(event.type, event);
    if (role === "assistant" && text.trim() === "") return [];
    return [{ kind: "message", seq, role, text: text.length <= 8000 ? text : `${text.slice(0, 8000)}…`, ts: created_at }];
  });
}

export async function withConversationTotals(
  trace: Pick<TraceStore, "sessionTotals">, orgId: string, rows: ConversationRow[],
): Promise<ActivityConversationRow[]> {
  const totalsByChat = await trace.sessionTotals(orgId, rows.map((row) => row.id)).catch(() => null);
  return rows.map((row) => {
    const totals = totalsByChat?.get(row.id);
    return {
      ...row,
      tokens_in: totals?.tokens_in ?? 0,
      tokens_out: totals?.tokens_out ?? 0,
      cost_usd: totals?.cost_usd ?? 0,
      errors: totals?.errors ?? 0,
      calls: totals?.calls ?? 0,
      tool_calls: totals?.tool_calls ?? 0,
    };
  });
}

export class ConversationHistoryStore {
  constructor(private readonly pool: PlatformPool, private readonly threads: ThreadStore) {}

  /** The org's internal chats: coordinator and reflection histories. */
  async internalChatIds(orgId: string): Promise<string[]> {
    const res = await this.pool.query<{ id: string }>(`SELECT id FROM chats WHERE org_id=$1 AND internal`, [orgId]);
    return res.rows.map(({ id }) => id);
  }

  /** The org's conversations, newest activity first. Admin scope has no
   *  owner filter; a member reads only their own rows. */
  async list(filter: ConversationFilters): Promise<{ rows: ConversationRow[]; total: number }> {
    const params: unknown[] = [filter.orgId];
    const where: string[] = ["c.org_id = $1", "c.deleted_at IS NULL"];
    if (!filter.includeBackground) where.push("NOT c.internal");
    if (filter.userId !== undefined) {
      params.push(filter.userId);
      where.push(`c.user_id = $${params.length}`);
    }
    if (filter.agentId !== undefined) {
      params.push(filter.agentId);
      where.push(`xt.agent_id = $${params.length}`);
    }
    if (filter.from !== undefined) {
      params.push(filter.from);
      where.push(`COALESCE(le.created_at, c.created_at) >= $${params.length}::timestamptz`);
    }
    if (filter.to !== undefined) {
      params.push(filter.to);
      where.push(`COALESCE(le.created_at, c.created_at) <= $${params.length}::timestamptz`);
    }
    if (filter.query !== undefined && filter.query !== "") {
      params.push(`%${filter.query}%`);
      where.push(
        `(c.title ILIKE $${params.length} OR u.display_name ILIKE $${params.length} OR u.email ILIKE $${params.length} OR a.name ILIKE $${params.length})`,
      );
    }
    const predicate = where.join(" AND ");
    const totalRes = await this.pool.query<{ total: number }>(
      `SELECT count(*)::int AS total FROM chats c
       JOIN users u ON u.id = c.user_id
       LEFT JOIN agent_threads xt ON xt.chat_id = c.id
       LEFT JOIN agents a ON a.id = xt.agent_id
       LEFT JOIN LATERAL (
         SELECT e.created_at FROM thread_events e WHERE e.chat_id = c.id ORDER BY e.seq DESC LIMIT 1
       ) le ON true
       WHERE ${predicate}`,
      params,
    );
    params.push(filter.limit, filter.offset);
    const rows = await this.pool.query<Record<string, unknown>>(
      `SELECT c.id, c.title, c.internal, ${utcText("c.created_at")} AS created_at,
              c.user_id, u.email, u.display_name,
              c.archived_at IS NOT NULL AS archived, c.deleted_at IS NOT NULL AS deleted,
              xt.id AS thread_id, xt.type AS thread_type,
              xt.parent_thread_id, pt.chat_id AS parent_chat_id, pt.title AS parent_title,
              xt.agent_id, a.name AS agent_name,
              ${utcText("COALESCE(le.created_at, c.created_at)")} AS last_activity_at,
              COALESCE(msg.messages, 0) AS messages,
              COALESCE(runs.runs, 0) AS runs,
              COALESCE(runs.open_runs, 0) AS open_runs,
              COALESCE(runs.failed_runs, 0) AS failed_runs
       FROM chats c
       JOIN users u ON u.id = c.user_id
       LEFT JOIN agent_threads xt ON xt.chat_id = c.id
       LEFT JOIN agent_threads pt ON pt.id = xt.parent_thread_id AND pt.execution_role <> 'coordinator'
       LEFT JOIN agents a ON a.id = xt.agent_id
       LEFT JOIN LATERAL (
         SELECT e.created_at FROM thread_events e WHERE e.chat_id = c.id ORDER BY e.seq DESC LIMIT 1
       ) le ON true
       LEFT JOIN LATERAL (
         SELECT count(*)::int AS messages FROM thread_events e
         WHERE e.chat_id = c.id AND e.type IN ('user_message','assistant_message')
       ) msg ON true
       LEFT JOIN LATERAL (
         ${RUN_COUNTS} WHERE r.thread_id = xt.id
       ) runs ON true
       WHERE ${predicate}
       ORDER BY COALESCE(le.created_at, c.created_at) DESC, c.id DESC
       LIMIT $${params.length - 1} OFFSET $${params.length}`,
      params,
    );
    return {
      rows: rows.rows.map(rowToConversation),
      total: Number(totalRes.rows[0]?.total ?? 0),
    };
  }

  /** One conversation's header by id, without an access check. */
  async header(orgId: string, chatId: string, includeBackground = false): Promise<ConversationRow | null> {
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT c.id, c.title, c.internal, ${utcText("c.created_at")} AS created_at,
              c.user_id, u.email, u.display_name,
              c.archived_at IS NOT NULL AS archived, c.deleted_at IS NOT NULL AS deleted,
              xt.id AS thread_id, xt.type AS thread_type,
              xt.parent_thread_id, pt.chat_id AS parent_chat_id, pt.title AS parent_title,
              xt.agent_id, a.name AS agent_name,
              ${utcText("COALESCE(le.created_at, c.created_at)")} AS last_activity_at,
              COALESCE(msg.messages, 0) AS messages,
              COALESCE(runs.runs, 0) AS runs,
              COALESCE(runs.open_runs, 0) AS open_runs,
              COALESCE(runs.failed_runs, 0) AS failed_runs
       FROM chats c
       JOIN users u ON u.id = c.user_id
       LEFT JOIN agent_threads xt ON xt.chat_id = c.id
       LEFT JOIN agent_threads pt ON pt.id = xt.parent_thread_id AND ($3 OR pt.execution_role <> 'coordinator')
       LEFT JOIN agents a ON a.id = xt.agent_id
       LEFT JOIN LATERAL (
         SELECT e.created_at FROM thread_events e WHERE e.chat_id = c.id ORDER BY e.seq DESC LIMIT 1
       ) le ON true
       LEFT JOIN LATERAL (
         SELECT count(*)::int AS messages FROM thread_events e
         WHERE e.chat_id = c.id AND e.type IN ('user_message','assistant_message')
       ) msg ON true
       LEFT JOIN LATERAL (
         ${RUN_COUNTS} WHERE r.thread_id = xt.id
       ) runs ON true
       WHERE c.org_id = $1 AND c.id = $2 AND ($3 OR NOT c.internal)`,
      [orgId, chatId, includeBackground],
    );
    const row = res.rows[0];
    return row === undefined ? null : rowToConversation(row);
  }

  async watchedChatsOwnedBy(orgId: string, ownerId: string, watchedIds: readonly string[]): Promise<string[]> {
    const result = await this.pool.query<{ id: string }>(
      "SELECT id FROM chats WHERE org_id=$1 AND user_id=$2 AND id=ANY($3::uuid[])",
      [orgId, ownerId, watchedIds],
    );
    return result.rows.map(({ id }) => id);
  }

  async runCounts(threadId: string): Promise<Pick<ConversationRow, "runs" | "open_runs" | "failed_runs">> {
    const result = await this.pool.query<Pick<ConversationRow, "runs" | "open_runs" | "failed_runs">>(
      `${RUN_COUNTS} WHERE r.thread_id = $1`,
      [threadId],
    );
    return result.rows[0]!;
  }

  /** The conversation reader uses the same durable events as the chat pane. */
  async detail(user: UserRow, chatId: string, opts: { beforeSeq?: number; limit: number }) {
    const header = await this.header(user.org_id, chatId, readsWholeOrg(user));
    if (header === null || !canReadOwned(user, header.owner.id)) return null;
    const page = await this.threads.listEventPage(user.org_id, chatId, opts);
    const relatedThreads =
      opts.beforeSeq === undefined ? await this.relatedThreads(user.org_id, chatId, ownerScope(user)) : [];
    let items = legacyMessages(page.rows);
    if (items.length === 0 && page.hasMore) {
      const textPage = await this.threads.listEventPage(user.org_id, chatId, { ...opts, types: Object.keys(legacyRoles) });
      items = legacyMessages(textPage.rows);
    }
    return { header, events: page.rows, items, hasMore: page.hasMore, relatedThreads };
  }

  async relatedThreads(orgId: string, chatId: string, owner: string | undefined) {
    const { rows } = await this.pool.query<{ id: string; title: string | null; internal: boolean }>(
      `SELECT c.id, c.title, c.internal
       FROM agent_threads source
       JOIN agent_threads t ON (
         t.parent_thread_id = source.id
         OR ($3::uuid IS NULL AND t.agent_id = source.agent_id AND t.execution_role IN ('coordinator', 'reflection'))
       )
       JOIN chats c ON c.id = t.chat_id
       WHERE source.chat_id = $2 AND c.org_id = $1 AND c.id <> $2 AND c.deleted_at IS NULL
         AND ($3::uuid IS NULL OR (NOT c.internal AND c.user_id = $3))
       ORDER BY (t.execution_role = 'coordinator') DESC, (t.parent_thread_id = source.id) DESC NULLS LAST,
         c.created_at DESC, c.id
       LIMIT 40`,
      [orgId, chatId, owner ?? null],
    );
    return rows;
  }

  /** The thread a run belongs to, with its parent thread's chat. */
  async threadOfRun(orgId: string, threadId: string, includeBackground = false): Promise<ConversationThread | null> {
    const res = await this.pool.query<Record<string, unknown>>(
      `SELECT t.id, t.chat_id, t.type, t.parent_thread_id, pt.chat_id AS parent_chat_id, pt.title AS parent_title
       FROM agent_threads t
       JOIN chats c ON c.id = t.chat_id
       LEFT JOIN agent_threads pt ON pt.id = t.parent_thread_id AND pt.execution_role <> 'coordinator'
       WHERE c.org_id = $1 AND t.id = $2 AND ($3 OR NOT c.internal)`,
      [orgId, threadId, includeBackground],
    );
    const row = res.rows[0];
    if (row === undefined) return null;
    return {
      id: String(row["id"]),
      chat_id: String(row["chat_id"]),
      type: String(row["type"] ?? "user"),
      parent_thread_id: row["parent_thread_id"] === null ? null : String(row["parent_thread_id"]),
      parent_chat_id:
        row["parent_chat_id"] === null || row["parent_chat_id"] === undefined ? null : String(row["parent_chat_id"]),
      parent_title:
        row["parent_title"] === null || row["parent_title"] === undefined ? null : String(row["parent_title"]),
    };
  }
}

function rowToConversation(row: Record<string, unknown>): ConversationRow {
  const threadId = row["thread_id"];
  return {
    id: String(row["id"]),
    internal: row["internal"] === true,
    title: row["title"] === null || row["title"] === undefined ? null : String(row["title"]),
    owner: {
      id: String(row["user_id"]),
      email: String(row["email"] ?? ""),
      display_name:
        row["display_name"] === null || row["display_name"] === undefined ? null : String(row["display_name"]),
    },
    agent:
      row["agent_id"] === null || row["agent_id"] === undefined
        ? null
        : { id: String(row["agent_id"]), name: String(row["agent_name"] ?? "") },
    thread:
      threadId === null || threadId === undefined
        ? null
        : {
            id: String(threadId),
            chat_id: String(row["id"]),
            type: String(row["thread_type"] ?? "user"),
            parent_thread_id:
              row["parent_thread_id"] === null || row["parent_thread_id"] === undefined
                ? null
                : String(row["parent_thread_id"]),
            parent_chat_id:
              row["parent_chat_id"] === null || row["parent_chat_id"] === undefined
                ? null
                : String(row["parent_chat_id"]),
            parent_title:
              row["parent_title"] === null || row["parent_title"] === undefined ? null : String(row["parent_title"]),
          },
    created_at: pgTimestampToRfc3339(String(row["created_at"])),
    last_activity_at: pgTimestampToRfc3339(String(row["last_activity_at"])),
    messages: Number(row["messages"] ?? 0),
    runs: Number(row["runs"] ?? 0),
    open_runs: Number(row["open_runs"] ?? 0),
    failed_runs: Number(row["failed_runs"] ?? 0),
    archived: Boolean(row["archived"]),
    deleted: Boolean(row["deleted"]),
  };
}
