// Thread events back history, the member socket and read markers.

import type { QueuedInput } from "@guild/wire/types";
import { modalityOf } from "../domain/mime.js";
import { ApiError } from "../errors.js";
import { withTransaction, type PlatformPool, type PoolClient } from "../db.js";
import { jsonbText } from "../domain/text.js";
import { pgTimestampToRfc3339, utcText, uuidv7 } from "../time.js";
import { normalizeThreadEvent, type ThreadEvent, type ThreadEventRow } from "../domain/thread-events.js";

interface EventRowDb {
  id: string;
  chat_id: string;
  seq: number;
  type: string;
  payload: unknown;
  created_at: string;
}

function toRow(r: EventRowDb): ThreadEventRow | undefined {
  const event = normalizeThreadEvent(r.payload as Record<string, unknown>);
  // Lenient read for log listings: a payload written by a NEWER server
  // (unknown type) must not fail the whole chat history —
  // unparsable payloads are dropped.
  if (!event) return undefined;
  return { id: r.id, chat_id: r.chat_id, seq: Number(r.seq), event, created_at: pgTimestampToRfc3339(r.created_at) };
}

/** One message event as the history and search reads return it: `title`
 *  is the chat's title on a search hit and null on a history page. */
export interface MessageEventRow {
  chat_id: string;
  title: string | null;
  seq: number;
  type: string;
  payload: Record<string, unknown>;
  created_at: Date;
}

interface MessageEventDb extends Omit<MessageEventRow, "seq"> {
  seq: string;
}

/** The events that are conversation: messages, child results and turns,
 *  and compaction summaries (threadEventText reads each). */
const MESSAGE_TYPES =
  "('user_message','assistant_message','system_message','child_result','child_spawned','compaction')";

/** A message event whose text matches the ILIKE pattern bound at `param`:
 *  content, a text block, a child's final text or task, a summary. */
function messageTextMatch(param: string): string {
  return `(e.payload->>'content' ILIKE ${param} OR e.payload->>'final_text' ILIKE ${param} OR e.payload->>'task' ILIKE ${param} OR e.payload->>'summary' ILIKE ${param} OR EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(e.payload->'blocks') = 'array' THEN e.payload->'blocks' ELSE '[]'::jsonb END) b WHERE b->>'type' = 'text' AND b->>'text' ILIKE ${param}))`;
}

/** Escapes the LIKE metacharacters of a user query used inside an ILIKE pattern. */
function likeEscape(text: string): string {
  return text.replace(/[\\%_]/g, (ch) => `\\${ch}`);
}

function pageOf(rows: readonly MessageEventDb[], limit: number): { rows: MessageEventRow[]; more: boolean } {
  const more = rows.length > limit;
  return { rows: rows.slice(0, limit).map((row) => ({ ...row, seq: Number(row.seq) })), more };
}

/** Checks whether one thread event id has already been journaled. */
export async function hasEvent(client: PoolClient, eventId: string): Promise<boolean> {
  const existing = await client.query("SELECT 1 FROM thread_events WHERE id = $1", [eventId]);
  return Boolean(existing.rowCount);
}

/** Inserts one event row (an id conflict returns the existing row) and
 *  notifies `guild_thread_committed` inside the caller's transaction. */
export async function insertEvent(
  client: PoolClient,
  chatId: string,
  eventId: string,
  event: ThreadEvent,
): Promise<ThreadEventRow> {
  const res = await client.query<EventRowDb>(
    `INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, $3, $4::jsonb)
     ON CONFLICT (id) DO UPDATE SET id = EXCLUDED.id
     RETURNING id, chat_id, seq, payload, ${utcText("created_at")} AS created_at`,
    [eventId, chatId, event.type, jsonbText(event)],
  );
  const row = res.rows[0];
  if (!row) throw ApiError.internal("thread event append returned no row");
  await client.query("SELECT pg_notify('guild_thread_committed', $1)", [chatId]);
  const normalized = toRow(row);
  if (!normalized) throw ApiError.internal("appended thread event does not parse");
  return normalized;
}

/** The first decision journaled for one approval call, if any. */
async function recordedDecision(
  client: PoolClient,
  chatId: string,
  callId: string,
): Promise<ThreadEventRow | undefined> {
  const res = await client.query<EventRowDb>(
    `SELECT id, chat_id, seq, payload,
            ${utcText("created_at")} AS created_at
     FROM thread_events
     WHERE chat_id = $1 AND type = 'approval_decision' AND payload->>'call_id' = $2
     ORDER BY seq ASC LIMIT 1`,
    [chatId, callId],
  );
  const row = res.rows[0];
  return row === undefined ? undefined : toRow(row);
}

export class ThreadStore {
  constructor(private readonly pool: PlatformPool) {}

  /** Appends one event: uuid v7 id, `seq` from the BIGSERIAL (global write
   *  order). `id` supplied = idempotent re-append: the first version wins
   *  and a conflicting re-append returns the existing row unchanged. The
   *  approval gate re-runs recoverably and re-appends its card with a
   *  fresh judge timestamp in the payload — the re-append must keep the
   *  shown card, never fail the tool. An approval decision settles its call
   *  once: when the call already has one, that row is returned unchanged.
   *  Notifies `guild_thread_committed` in the same transaction (the
   *  member-socket sync channel). */
  appendEvent(chatId: string, event: ThreadEvent, id?: string): Promise<ThreadEventRow> {
    return withTransaction(this.pool, async (client) => {
      if (event.type === "approval_decision") {
        await client.query("SELECT id FROM chats WHERE id = $1 FOR UPDATE", [chatId]);
        const recorded = await recordedDecision(client, chatId, event.call_id);
        if (recorded !== undefined) return recorded;
      }
      return insertEvent(client, chatId, id ?? uuidv7(), event);
    });
  }

  /** Settles one approval call from the client's decision. Under the chat
   *  row lock the call's recorded decision, if any, is returned unchanged
   *  (`appended: false`); otherwise `decide` builds the decision from the
   *  chat's generating flag and it is appended. Concurrent resolves of one
   *  call therefore journal exactly one decision. */
  async settleApproval(
    chatId: string,
    callId: string,
    decide: (generating: boolean) => Extract<ThreadEvent, { type: "approval_decision" }>,
  ): Promise<{ row: ThreadEventRow; appended: boolean }> {
    return withTransaction(this.pool, async (client) => {
      const chat = await client.query<{ generating: boolean }>(
        "SELECT generating FROM chats WHERE id = $1 FOR UPDATE",
        [chatId],
      );
      if (chat.rows.length === 0) throw ApiError.notFound("no such chat");
      const recorded = await recordedDecision(client, chatId, callId);
      if (recorded !== undefined) return { row: recorded, appended: false };
      const row = await insertEvent(client, chatId, uuidv7(), decide(chat.rows[0]!.generating));
      return { row, appended: true };
    });
  }

  async queuedInputs(orgId: string, chatId: string): Promise<QueuedInput[]> {
    const { rows } = await this.pool.query<{
      id: string;
      text: string;
      attachments: Omit<QueuedInput["attachments"][number], "modality">[];
    }>(
      `SELECT tc.id, COALESCE(tc.payload->>'user_message', '') AS text, COALESCE((
         SELECT jsonb_agg(jsonb_build_object('id', a.id, 'filename', a.filename,
           'content_type', a.content_type, 'size_bytes', a.size_bytes) ORDER BY a.created_at)
         FROM attachments a WHERE a.org_id = tc.org_id AND a.chat_id = tc.chat_id
           AND (tc.payload->'attachment_ids') ? a.id::text
       ), '[]'::jsonb) AS attachments
       FROM turn_commands tc WHERE tc.org_id = $1 AND tc.chat_id = $2 AND tc.payload ? 'kagent_target'
         AND tc.finished_at IS NULL AND tc.status = 'pending'
         AND EXISTS (
           SELECT 1 FROM turn_commands ahead
           WHERE ahead.chat_id = tc.chat_id AND ahead.position < tc.position
             AND ahead.finished_at IS NULL AND ahead.payload ? 'kagent_target' AND ahead.status IN ('pending', 'running')
         )
       ORDER BY tc.position`, [orgId, chatId],
    );
    return rows.map(({ id, text, attachments }) => ({
      id, text, kind: "message", mode: "queue",
      attachments: attachments.map((attachment) => ({ ...attachment, modality: modalityOf(attachment.content_type) })),
    }));
  }

  async questionAnswer(chatId: string, requestId: string): Promise<string[][] | undefined> {
    const { rows } = await this.pool.query<{ answers: string[][] }>(
      `SELECT payload->'answers' AS answers FROM thread_events
       WHERE chat_id = $1 AND type = 'question_answer' AND payload->>'request_id' = $2
       ORDER BY seq LIMIT 1`,
      [chatId, requestId],
    );
    return rows[0]?.answers;
  }

  /** The type of the chat's newest durable event; undefined for an empty
   *  log. */
  async lastEventType(chatId: string): Promise<string | undefined> {
    const res = await this.pool.query<{ type: string }>(
      "SELECT type FROM thread_events WHERE chat_id = $1 ORDER BY seq DESC LIMIT 1",
      [chatId],
    );
    return res.rows[0]?.type;
  }

  /** Reserves a watermark in the same order space as the durable rows
   *  (ThreadState frame seq — "reserved from the thread-log sequence after
   *  capture"). */
  async watermark(): Promise<number> {
    const res = await this.pool.query<{ nextval: string }>(
      "SELECT nextval(pg_get_serial_sequence('thread_events', 'seq')) AS nextval",
    );
    return Number(res.rows[0]!.nextval);
  }

  /** Lists a chat's events, org-scoped via the chats join, ordered by seq. */
  async listEvents(orgId: string, chatId: string): Promise<ThreadEventRow[]> {
    const res = await this.pool.query<EventRowDb>(
      `SELECT e.id, e.chat_id, e.seq, e.payload,
              ${utcText("e.created_at")} AS created_at
       FROM thread_events e JOIN chats c ON c.id = e.chat_id
       WHERE c.org_id = $1 AND e.chat_id = $2 ORDER BY e.seq`,
      [orgId, chatId],
    );
    return res.rows.map(toRow).filter((row): row is ThreadEventRow => row !== undefined);
  }

  /** One page of a chat's events, newest-first window: rows with seq below
   *  `beforeSeq` (absent = the newest page), oldest-to-newest in the result.
   *  `hasMore` says an older page exists. The client renders a bounded tail
   *  and loads earlier pages on demand. */
  async listEventPage(
    orgId: string,
    chatId: string,
    opts: { beforeSeq?: number; limit: number; types?: string[] },
  ): Promise<{ rows: ThreadEventRow[]; hasMore: boolean }> {
    const before = opts.beforeSeq ?? null;
    const res = await this.pool.query<EventRowDb>(
      `SELECT e.id, e.chat_id, e.seq, e.payload,
              ${utcText("e.created_at")} AS created_at
       FROM thread_events e JOIN chats c ON c.id = e.chat_id
       WHERE c.org_id = $1 AND e.chat_id = $2 AND ($3::bigint IS NULL OR e.seq < $3::bigint)
         AND ($5::text[] IS NULL OR e.type = ANY($5))
       ORDER BY e.seq DESC LIMIT $4`,
      [orgId, chatId, before, opts.limit + 1, opts.types ?? null],
    );
    const hasMore = res.rows.length > opts.limit;
    const page = hasMore ? res.rows.slice(0, opts.limit) : res.rows;
    const rows = page
      .map(toRow)
      .filter((row): row is ThreadEventRow => row !== undefined)
      .reverse();
    return { rows, hasMore };
  }

  /** Events appended after `sinceSeq` (the incremental fan-out lane):
   *  chat-scoped, no org join — the feed calls this only for chats whose
   *  owner it already resolved. */
  async listEventsSince(chatId: string, sinceSeq: number): Promise<ThreadEventRow[]> {
    const res = await this.pool.query<EventRowDb>(
      `SELECT e.id, e.chat_id, e.seq, e.payload,
              ${utcText("e.created_at")} AS created_at
       FROM thread_events e
       WHERE e.chat_id = $1 AND e.seq > $2 ORDER BY e.seq`,
      [chatId, sinceSeq],
    );
    return res.rows.map(toRow).filter((row): row is ThreadEventRow => row !== undefined);
  }

  /** Claims one exact hosted tool approval. A dispatch with an uncertain outcome
   * requires a fresh approval rather than replaying the original operation. */
  async claimKagentDispatch(
    chatId: string, taskId: string, tool: "project_write_text" | "project_execute" | "personal_mcp_call" | "org_mcp_call", args: string,
    approvalName: string = tool,
  ): Promise<boolean> {
    const result = await this.pool.query(
      `INSERT INTO kagent_dispatch_approvals(request_event_id)
       SELECT req.id
       FROM thread_events req
       JOIN thread_events decision ON decision.chat_id = req.chat_id AND decision.type = 'approval_decision'
         AND decision.payload->>'call_id' = req.payload->>'call_id' AND decision.seq > req.seq
       JOIN chats c ON c.id = req.chat_id
       JOIN turn_commands tc ON tc.chat_id = c.id AND tc.kagent_task_id = $2 AND tc.status = 'running'
         AND tc.org_id = c.org_id AND tc.user_id = c.user_id
       WHERE req.chat_id = $1 AND req.type = 'approval_request'
         AND starts_with(req.payload->>'call_id', 'kagent:' || $2 || ':')
         AND req.payload->>'name' = $5 AND req.payload->>'arguments' = $4
         AND decision.payload->>'approved' = 'true' AND decision.payload->>'expired' = 'false'
         AND c.archived_at IS NULL AND c.deleted_at IS NULL
         AND CASE WHEN $3 IN ('personal_mcp_call', 'org_mcp_call') THEN NOT c.internal ELSE EXISTS (
           SELECT 1 FROM projects p WHERE p.id = c.project_id AND p.org_id = c.org_id
             AND p.user_id = c.user_id AND p.archived_at IS NULL
             AND tc.payload->'machine_binding' = jsonb_build_array(p.id, p.machine_id, p.folder)
         ) END
         AND NOT EXISTS (SELECT 1 FROM kagent_dispatch_approvals claimed WHERE claimed.request_event_id = req.id)
       ORDER BY req.seq LIMIT 1
       ON CONFLICT DO NOTHING`,
      [chatId, taskId, tool, args, approvalName],
    );
    return result.rowCount === 1;
  }

  async hostedApprovalCounts(chatId: string, callPrefix: string): Promise<{ approved: number; denied: number }> {
    const { rows } = await this.pool.query<{ approved: number; denied: number }>(
      `SELECT count(*) FILTER (WHERE payload->>'approved' = 'true')::int AS approved,
              count(*) FILTER (WHERE payload->>'approved' = 'false')::int AS denied
       FROM thread_events WHERE chat_id = $1 AND type = 'approval_decision'
         AND starts_with(payload->>'call_id', $2)`,
      [chatId, callPrefix],
    );
    return rows[0]!;
  }

  /** The latest decision journaled for one approval call, if any. */
  async latestApprovalDecision(
    chatId: string,
    callId: string,
  ): Promise<{ approved: boolean; reason: string | null } | null> {
    const res = await this.pool.query<{ approved: boolean; reason: string | null }>(
      `SELECT (payload->>'approved')::boolean AS approved, payload->>'reason' AS reason
       FROM thread_events WHERE chat_id = $1 AND type = 'approval_decision' AND payload->>'call_id' = $2
       ORDER BY seq DESC LIMIT 1`,
      [chatId, callId],
    );
    return res.rows[0] ?? null;
  }

  /** The judge verdict on the latest approval card for one call: undefined
   *  when the call has no card, null when its card carries no verdict. */
  async approvalRequestJudge(chatId: string, callId: string): Promise<Record<string, unknown> | null | undefined> {
    const res = await this.pool.query<{ judge: Record<string, unknown> | null }>(
      `SELECT payload->'judge' AS judge FROM thread_events
       WHERE chat_id = $1 AND type = 'approval_request' AND payload->>'call_id' = $2
       ORDER BY seq DESC LIMIT 1`,
      [chatId, callId],
    );
    const row = res.rows[0];
    return row === undefined ? undefined : row.judge;
  }

  /** One newest-first page of a chat's message events (user, assistant,
   *  system), optionally narrowed by role and a case-insensitive text match
   *  on message content; at most `limit` rows plus whether an older page
   *  exists. */
  async messagePage(
    chatId: string,
    opts: { role?: "user" | "assistant"; text?: string; beforeSeq?: number; limit: number },
  ): Promise<{ rows: MessageEventRow[]; more: boolean }> {
    const params: unknown[] = [chatId, opts.beforeSeq ?? null, opts.role === undefined ? null : `${opts.role}_message`];
    let textClause = "";
    if (opts.text !== undefined) {
      params.push(`%${likeEscape(opts.text)}%`);
      textClause = `AND ${messageTextMatch("$4")}`;
    }
    params.push(opts.limit + 1);
    const res = await this.pool.query<MessageEventDb>(
      `SELECT e.chat_id, NULL::text AS title, e.seq, e.type, e.payload, e.created_at
       FROM thread_events e
       WHERE e.chat_id = $1 AND e.type IN ${MESSAGE_TYPES}
         AND ($2::bigint IS NULL OR e.seq < $2::bigint)
         AND ($3::text IS NULL OR e.type = $3::text)
         ${textClause}
       ORDER BY e.seq DESC
       LIMIT $${params.length}`,
      params,
    );
    return pageOf(res.rows, opts.limit);
  }

  /** Message events containing `query` (case-insensitive) across every chat
   *  sharing `chatId`'s org and owner, newest first; at most `limit` rows
   *  plus whether more matched. */
  async searchOwnerMessages(
    chatId: string,
    query: string,
    limit: number,
  ): Promise<{ rows: MessageEventRow[]; more: boolean }> {
    const res = await this.pool.query<MessageEventDb>(
      `SELECT e.chat_id, c.title, e.seq, e.type, e.payload, e.created_at
       FROM thread_events e
       JOIN chats c ON c.id = e.chat_id
       WHERE c.org_id = (SELECT org_id FROM chats WHERE id = $1)
         AND c.user_id = (SELECT user_id FROM chats WHERE id = $1)
         AND e.type IN ${MESSAGE_TYPES}
         AND ${messageTextMatch("$2")}
       ORDER BY e.seq DESC
       LIMIT $3`,
      [chatId, `%${likeEscape(query)}%`, limit + 1],
    );
    return pageOf(res.rows, limit);
  }

  /** Highest `turn` value in the chat's log (0 when empty). */
  async projectedActivityAnchor(chatId: string, eventId: string, db: PoolClient) {
    return (await db.query<{ turn: number; call_id: string; type: string }>(
      `SELECT (payload->>'turn')::int AS turn, type,
        coalesce(payload->>'call_id', payload->'blocks'->0->>'id') AS call_id
        FROM thread_events WHERE chat_id = $1 AND id = $2`,
      [chatId, eventId],
    )).rows[0];
  }

  async latestTurn(chatId: string, db: PlatformPool | PoolClient = this.pool): Promise<number> {
    const res = await db.query<{ max: number | null }>(
      "SELECT max((payload->>'turn')::int) AS max FROM thread_events WHERE chat_id = $1",
      [chatId],
    );
    return Math.max(0, res.rows[0]!.max ?? 0);
  }
}
