// Chat attachments:
// metadata in Postgres, bytes in object storage under the object key.

import { ApiError } from "../errors.js";
import { withTransaction, type PlatformPool, type PoolClient } from "../db.js";
import { kagentEventId } from "./turn-commands.js";
import { pgTimestampToRfc3339, utcText } from "../time.js";

// Stock Substrate replaces this non-secret marker with the Actor JWT.
export const HOSTED_FILE_HEADERS = { Authorization: "actor" } as const;

export const HOSTED_FILES_PATH = "/api/v1/internal/hosted-files";

export function hostedFileUrl(origin: string | undefined, id?: string): string | undefined {
  if (!origin) return undefined;
  return new URL(id ? `${HOSTED_FILES_PATH}/${encodeURIComponent(id)}` : HOSTED_FILES_PATH, origin).href;
}

export interface AttachmentRow {
  id: string;
  org_id: string;
  chat_id: string;
  filename: string;
  content_type: string;
  size_bytes: number;
  created_at: string;
}

// created_at is always selected as the to_char text alias (chrono-shaped
// RFC 3339 formatting happens in SQL), never as the plain column.
const ATTACHMENT_COLUMNS = "id, org_id, chat_id, filename, content_type, size_bytes";

interface AttachmentDbRow {
  id: string;
  org_id: string;
  chat_id: string;
  filename: string;
  content_type: string;
  size_bytes: number;
  created_at: string;
}

function toRow(db: AttachmentDbRow): AttachmentRow {
  return { ...db, created_at: pgTimestampToRfc3339(db.created_at) };
}

/** Object-storage key for an attachment (shared by the HTTP upload/download
 *  handlers and the turn-injection path in the worker). */
export function attachmentObjectKey(orgId: string, id: string, filename: string): string {
  return `attachments/${orgId}/${id}/${filename}`;
}

/** A safe path segment for object keys: letters and digits of any script,
 *  and `.`, `-`, `_`. A Cyrillic or CJK name survives, because the name is
 *  what the user sees and the key is what stores it; path separators,
 *  control characters and quotes do not. */
export function safeFilename(name: string): string | null {
  let cleaned = "";
  for (const c of name) {
    cleaned += /[\p{L}\p{N}.\-_]/u.test(c) ? c : "_";
  }
  if (cleaned === "" || cleaned.length > 128 || cleaned.startsWith(".")) return null;
  return cleaned;
}

export class AttachmentStore {
  constructor(readonly pool: PlatformPool) {}

  /** Inserts a user upload: the author is known now, the event id stays null
   *  until a message references the attachment. */
  async create(
    id: string,
    orgId: string,
    chatId: string,
    authorId: string,
    filename: string,
    contentType: string,
    sizeBytes: number,
    objectKey: string,
  ): Promise<AttachmentRow> {
    const res = await this.pool.query<AttachmentDbRow>(
      `INSERT INTO attachments
         (id, org_id, chat_id, filename, content_type, size_bytes, object_key,
          author_kind, author_id)
       VALUES ($1, $2, $3, $4, $5, $6, $7, 'user', $8)
       RETURNING ${ATTACHMENT_COLUMNS},
         ${utcText("created_at")} AS created_at`,
      [id, orgId, chatId, filename, contentType, sizeBytes, objectKey, authorId],
    );
    return toRow(res.rows[0]!);
  }

  /** Inserts an agent-authored attachment bound to the running turn: the
   *  event id stays null until the turn ends and the lifecycle publishes it. */
  async createAgentFile(input: {
    id: string;
    orgId: string;
    chatId: string;
    filename: string;
    contentType: string;
    sizeBytes: number;
    objectKey: string;
    authorId: string;
    commandId: string;
  }, persist: () => Promise<void>): Promise<AttachmentRow> {
    return withTransaction(this.pool, async (client) => {
      const command = await client.query<{ status: string }>(
        `SELECT status FROM turn_commands
         WHERE id = $1 AND chat_id = $2 AND org_id = $3 AND invocation_id LIKE 'kagent:%' FOR UPDATE`,
        [input.commandId, input.chatId, input.orgId],
      );
      if (!command.rows[0]) throw ApiError.notFound("no active Turn");
      const existing = await client.query<AttachmentDbRow>(
        `SELECT ${ATTACHMENT_COLUMNS}, ${utcText("created_at")} AS created_at
         FROM attachments WHERE id = $1 AND hosted_command_id = $2`,
        [input.id, input.commandId],
      );
      if (existing.rows[0]) return toRow(existing.rows[0]);

      const outcome = await client.query("SELECT id FROM thread_events WHERE id = $1", [kagentEventId(`result:${input.commandId}`)]);
      if (command.rows[0].status !== "running" || outcome.rowCount) {
        throw ApiError.conflict("hosted_files_closed", "This Turn has finished accepting files");
      }
      await persist();
      const res = await client.query<AttachmentDbRow>(
        `INSERT INTO attachments
           (id, org_id, chat_id, filename, content_type, size_bytes, object_key,
            author_kind, author_id, hosted_command_id)
         VALUES ($1, $2, $3, $4, $5, $6, $7, 'agent', $8, $9)
         RETURNING ${ATTACHMENT_COLUMNS}, ${utcText("created_at")} AS created_at`,
        [input.id, input.orgId, input.chatId, input.filename, input.contentType, input.sizeBytes,
          input.objectKey, input.authorId, input.commandId],
      );
      return toRow(res.rows[0]!);
    });
  }

  async hostedFiles(chatId: string, commandId: string, db: PoolClient): Promise<AttachmentRow[]> {
    const res = await db.query<AttachmentDbRow>(
      `SELECT ${ATTACHMENT_COLUMNS}, ${utcText("created_at")} AS created_at
       FROM attachments WHERE chat_id = $1 AND hosted_command_id = $2 ORDER BY created_at, id`,
      [chatId, commandId],
    );
    return res.rows.map(toRow);
  }

  async publishHostedFiles(chatId: string, commandId: string, eventId: string, attachmentIds: string[], db: PoolClient): Promise<void> {
    if (attachmentIds.length === 0) return;
    await db.query(
      `UPDATE attachments SET event_id = $3 WHERE chat_id = $1 AND hosted_command_id = $2
       AND id = ANY($4::uuid[]) AND event_id IS NULL`,
      [chatId, commandId, eventId, attachmentIds],
    );
  }

  async byIds(orgId: string, ids: readonly string[]): Promise<AttachmentRow[]> {
    if (ids.length === 0) return [];
    const res = await this.pool.query<AttachmentDbRow>(
      `SELECT ${ATTACHMENT_COLUMNS},
         ${utcText("created_at")} AS created_at
       FROM attachments WHERE org_id = $1 AND id = ANY($2::uuid[])`,
      [orgId, ids],
    );
    return res.rows.map(toRow);
  }

  async list(orgId: string, chatId: string): Promise<AttachmentRow[]> {
    const res = await this.pool.query<AttachmentDbRow>(
      `SELECT ${ATTACHMENT_COLUMNS},
         ${utcText("created_at")} AS created_at
       FROM attachments WHERE org_id = $1 AND chat_id = $2 ORDER BY attachments.created_at`,
      [orgId, chatId],
    );
    return res.rows.map(toRow);
  }

  /** The attachments an agent in this chat may fetch: the chat's own, plus
   *  the files its child results carry (they belong to the child's chat). */
  async reachableFromChat(orgId: string, chatId: string): Promise<AttachmentRow[]> {
    const res = await this.pool.query<AttachmentDbRow>(
      `SELECT ${ATTACHMENT_COLUMNS},
         ${utcText("created_at")} AS created_at
       FROM attachments
       WHERE org_id = $1 AND (chat_id = $2 OR id::text IN (
         SELECT item->>'id' FROM thread_events e,
           jsonb_array_elements(COALESCE(e.payload->'attachments', '[]'::jsonb)) item
         WHERE e.chat_id = $2 AND e.type = 'child_result' AND jsonb_typeof(item) = 'object'))
       ORDER BY attachments.created_at`,
      [orgId, chatId],
    );
    return res.rows.map(toRow);
  }

  async get(orgId: string, id: string): Promise<AttachmentRow> {
    const res = await this.pool.query<AttachmentDbRow>(
      `SELECT ${ATTACHMENT_COLUMNS},
         ${utcText("created_at")} AS created_at
       FROM attachments WHERE org_id = $1 AND id = $2`,
      [orgId, id],
    );
    const row = res.rows[0];
    if (!row) throw ApiError.notFound("no such attachment");
    return toRow(row);
  }

  /** By id alone: the preview link is signed for the file, and the row
   *  carries its own org. Only the signed-link route uses this. */
  async getById(id: string): Promise<AttachmentRow> {
    const res = await this.pool.query<AttachmentDbRow>(
      `SELECT ${ATTACHMENT_COLUMNS},
         ${utcText("created_at")} AS created_at
       FROM attachments WHERE id = $1`,
      [id],
    );
    const row = res.rows[0];
    if (!row) throw ApiError.notFound("no such attachment");
    return toRow(row);
  }
}
