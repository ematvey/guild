// Guild command identity and its correlation with the kagent Task.

import { createHash } from "node:crypto";
import { ApiError } from "../errors.js";
import { withTransaction, type PlatformPool, type PoolClient } from "../db.js";
import { jsonbText, jsonValue } from "../domain/text.js";

export function kagentEventId(key: string): string {
  const hex = createHash("sha256").update("kagent:").update(key).digest("hex");
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-8${hex.slice(13, 16)}-a${hex.slice(17, 20)}-${hex.slice(20, 32)}`;
}

export interface TurnCommand {
  id: string;
  org_id: string;
  user_id: string;
  chat_id: string;
  request: unknown;
  payload: unknown;
  status: string;
  invocation_id: string | null;
  /** Arrival order (BIGSERIAL) — the queue order and the run's originating
   *  delivery (the earliest position = the generation identity). */
  position: number | null;
}

export interface KagentCommand {
  id: string;
  chat_id: string;
  org_id: string;
  user_id: string;
  invocation_id: string;
  kagent_task_id: string | null;
  kagent_target: string | null;
  created_at: Date;
  position: string;
  member_text: string | null;
  payload?: { attachment_ids?: string[]; agent_id?: string; project_id?: string | null };
  project_context?: { name: string; machine: string | null } | null;
}

export class TurnCommandStore {
  constructor(private readonly pool: PlatformPool) {}

  async admitKagent(chatId: string): Promise<KagentCommand | undefined> {
    return withTransaction(this.pool, async (client) => {
      await client.query("SELECT id FROM chats WHERE id = $1 FOR UPDATE", [chatId]);
      const { rows } = await client.query<KagentCommand>(
        `UPDATE turn_commands tc SET status = 'running', invocation_id = 'kagent:' || tc.position,
           payload = tc.payload || jsonb_build_object('kagent_target', COALESCE(c.kagent_agent, tc.payload->>'kagent_target'), 'machine_binding', (
             SELECT jsonb_build_array(p.id, p.machine_id, p.folder) FROM projects p
             WHERE p.id = (tc.payload->>'project_id')::uuid AND p.org_id = tc.org_id AND p.user_id = tc.user_id AND p.archived_at IS NULL
           ))
         FROM chats c WHERE c.id = $1 AND c.id = tc.chat_id
           AND c.org_id = tc.org_id AND c.user_id = tc.user_id AND c.archived_at IS NULL AND c.deleted_at IS NULL
           AND tc.id = (
             SELECT q.id FROM turn_commands q WHERE q.chat_id = c.id
               AND q.status = 'pending' AND q.payload ? 'kagent_target'
             ORDER BY q.position LIMIT 1
           )
           AND tc.status = 'pending'
           AND NOT EXISTS (
             SELECT 1 FROM turn_commands a WHERE a.chat_id = c.id
               AND a.status = 'running' AND a.invocation_id LIKE 'kagent:%'
           )
         RETURNING tc.*,
           tc.payload->>'user_message' AS member_text, tc.payload->>'kagent_target' AS kagent_target,
           (SELECT jsonb_build_object('name', p.name, 'machine', m.label)
            FROM projects p LEFT JOIN machines m ON m.machine_id = p.machine_id
            WHERE p.id = (tc.payload->>'project_id')::uuid AND p.org_id = tc.org_id
              AND p.user_id = tc.user_id AND p.archived_at IS NULL) AS project_context`,
        [chatId],
      );
      const command = rows[0];
      if (command?.payload?.project_id && command.project_context) {
        await client.query(
          `UPDATE chats c SET project_id = p.id, machine_id = p.machine_id,
             machine_label = (SELECT label FROM machines WHERE machine_id = p.machine_id)
           FROM projects p WHERE c.id = $1 AND p.id = $2
             AND p.org_id = c.org_id AND p.user_id = c.user_id AND p.archived_at IS NULL`,
          [chatId, command.payload.project_id],
        );
      }
      return command;
    });
  }

  async queuedKagentChats(): Promise<string[]> {
    const { rows } = await this.pool.query<{ chat_id: string }>(
      `SELECT DISTINCT chat_id FROM turn_commands WHERE status = 'pending' AND payload ? 'kagent_target'`,
    );
    return rows.map(({ chat_id }) => chat_id);
  }

  async activeKagent(chatId?: string): Promise<KagentCommand[]> {
    const result = await this.pool.query<KagentCommand>(
      `SELECT tc.*,
         tc.payload->>'user_message' AS member_text, tc.payload->>'kagent_target' AS kagent_target
       FROM turn_commands tc WHERE tc.status = 'running' AND tc.invocation_id LIKE 'kagent:%'
         AND ($1::uuid IS NULL OR tc.chat_id = $1)`,
      [chatId ?? null],
    );
    return result.rows;
  }

  /** The command row when `id` was accepted for exactly this
   *  (org, user, chat, request); a reused id with a different command is a
   *  `command_id_conflict`. */
  async existing(
    id: string,
    org: string,
    user: string,
    chat: string,
    request: unknown,
  ): Promise<TurnCommand | undefined> {
    const res = await this.pool.query<TurnCommand & { request: unknown }>(
      "SELECT id, org_id, user_id, chat_id, request, payload, status, invocation_id FROM turn_commands WHERE id = $1",
      [id],
    );
    const row = res.rows[0];
    if (!row) return undefined;
    if (
      row.org_id !== org ||
      row.user_id !== user ||
      row.chat_id !== chat ||
      !deepEq(row.request, jsonValue(request))
    ) {
      throw ApiError.conflict("command_id_conflict", "message ID was already used for a different command");
    }
    return row;
  }

  /** Atomic acceptance of one member turn. Locks the chat row (archived
   *  chats reject, deleted chats are not found), applies an explicit
   *  project binding and inserts the command under the message id. The
   *  thread row is not written here: it is projected from the
   *  conversation entry once the inbox places the message. */
  async accept(
    id: string,
    org: string,
    user: string,
    chat: string,
    request: unknown,
    payload: unknown,
  ): Promise<TurnCommand> {
    return withTransaction(this.pool, async (client) => {
      const requestedProject =
        typeof (request as Record<string, unknown>)["project_id"] === "string"
          ? ((request as Record<string, unknown>)["project_id"] as string)
          : null;
      let binding: { project: string; machine_id: string | null; label: string | null } | undefined;
      if (requestedProject) {
        const proj = await client.query<{ machine_id: string | null; label: string | null }>(
          `SELECT p.machine_id, m.label FROM projects p
           LEFT JOIN machines m ON m.machine_id = p.machine_id
           WHERE p.id = $1 AND p.org_id = $2 FOR UPDATE OF p`,
          [requestedProject, org],
        );
        if (proj.rows[0]) {
          binding = {
            project: requestedProject,
            machine_id: proj.rows[0].machine_id,
            label: proj.rows[0].label,
          };
        }
      }
      const chatRow = await client.query<{
        project_id: string | null;
        machine_id: string | null;
        machine_label: string | null;
        archived_at: string | null;
      }>(
        "SELECT project_id, machine_id, machine_label, archived_at FROM chats WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL FOR UPDATE",
        [chat, org],
      );
      if (!chatRow.rows[0]) throw ApiError.notFound("no such chat");
      const current = chatRow.rows[0];
      if (current.archived_at !== null) {
        throw ApiError.conflict("chat_archived", "chat is archived — unarchive it to send");
      }
      const payloadObj = payload as Record<string, unknown>;
      if ((request as Record<string, unknown>)["project_id"] === undefined) {
        payloadObj["project_id"] = current.project_id;
        payloadObj["machine_id"] = current.machine_id;
        payloadObj["machine_label"] = current.machine_label;
      }
      const inserted = await client.query(
        "INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload) VALUES ($1,$2,$3,$4,$5::jsonb,$6::jsonb) ON CONFLICT (id) DO NOTHING",
        [id, org, user, chat, jsonbText(request), jsonbText(payload)],
      );
      const rowRes = await client.query<TurnCommand>(
        "SELECT id, org_id, user_id, chat_id, request, payload, status, invocation_id FROM turn_commands WHERE id = $1",
        [id],
      );
      const row = rowRes.rows[0]!;
      // The stored row holds the sanitized form, so a retry compares against
      // that form. A NUL must not turn a valid retry into a conflict.
      if (
        row.org_id !== org ||
        row.user_id !== user ||
        row.chat_id !== chat ||
        !deepEq(row.request, jsonValue(request))
      ) {
        throw ApiError.conflict("command_id_conflict", "message ID was already used for a different command");
      }
      if (inserted.rowCount === 0 && row.status === "pending"
          && typeof payloadObj.kagent_target === "string" && !(row.payload as Record<string, unknown>).kagent_target) {
        const target = { kagent_target: payloadObj.kagent_target, agent_id: payloadObj.agent_id };
        await client.query("UPDATE turn_commands SET payload = payload || $2::jsonb WHERE id = $1", [id, jsonbText(target)]);
        row.payload = { ...(row.payload as Record<string, unknown>), ...target };
      }
      if (row.status === "pending" && payloadObj.kagent_target) {
        await client.query("SELECT pg_notify('guild_turn_queue', $1)", [chat]);
      }
      if (inserted.rowCount === 1 && !payloadObj.kagent_target) {
        if (binding) {
          if (binding.machine_id !== null || binding.label !== null) {
            await client.query("UPDATE chats SET project_id=$2, machine_id=$3, machine_label=$4 WHERE id=$1", [
              chat,
              binding.project,
              binding.machine_id,
              binding.label,
            ]);
          } else {
            await client.query("UPDATE chats SET project_id=$2 WHERE id=$1", [chat, binding.project]);
          }
        }
      }
      return row;
    });
  }

  async lockHostedCommand(chatId: string, commandId: string, db: PoolClient): Promise<void> {
    await db.query("SELECT id FROM turn_commands WHERE id = $1 AND chat_id = $2 FOR UPDATE", [commandId, chatId]);
  }

  async finish(id: string, invocation: string, failed: boolean): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET status = $3, finished_at = coalesce(finished_at, now()) WHERE id = $1 AND invocation_id = $2 AND finished_at IS NULL",
      [id, invocation, failed ? "failed" : "completed"],
    );
  }

  async stageMemory(db: PoolClient, command: KagentCommand, agentId: string, content: string): Promise<void> {
    await db.query(
      `UPDATE turn_commands SET payload = payload || jsonb_build_object(
         'pending_memory', jsonb_build_object('agent_id', $3::text, 'content', $4::text))
       WHERE id = $1 AND invocation_id = $2 AND status = 'running'`,
      [command.id, command.invocation_id, agentId, content],
    );
  }

  async pendingMemory() {
    const { rows } = await this.pool.query<{
      id: string; org_id: string; user_id: string; chat_id: string; agent_id: string; content: string;
    }>(
      `SELECT id, org_id, user_id, chat_id, payload->'pending_memory'->>'agent_id' AS agent_id,
         payload->'pending_memory'->>'content' AS content
       FROM turn_commands WHERE status = 'completed' AND payload ? 'pending_memory'
       ORDER BY position LIMIT 1`,
    );
    return rows[0];
  }

  async finishMemory(id: string): Promise<void> {
    await this.pool.query("UPDATE turn_commands SET payload = payload - 'pending_memory' WHERE id = $1", [id]);
  }

  /** Marks a withdrawn (aborted / archived) command cancelled — only an
   *  unfinished one; a settled row keeps its outcome. */
  async settleCancelled(id: string, invocation: string): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET status = 'cancelled', finished_at = coalesce(finished_at, now()) WHERE id = $1 AND invocation_id = $2 AND finished_at IS NULL",
      [id, invocation],
    );
  }

  /** Records a stop even while kagent admission has no Task ID yet. */
  async requestKagentStop(chatId: string): Promise<string[]> {
    const { rows } = await this.pool.query<{ id: string }>(
      `UPDATE turn_commands SET payload = payload || '{"kagent_stop_requested":true}'::jsonb
       WHERE chat_id = $1 AND status = 'running' AND invocation_id LIKE 'kagent:%'
         AND payload->'kagent_stop_requested' IS DISTINCT FROM 'true'::jsonb
       RETURNING id`,
      [chatId],
    );
    return rows.map(({ id }) => id);
  }

  /** Cancels the oldest unfinished command of a chat (stop / archive
   *  settles queued successors). */
  async cancelWaitingHead(chat: string): Promise<void> {
    await this.pool.query(
      `WITH cancelled AS (
         UPDATE turn_commands SET status = 'cancelled', finished_at = now()
         WHERE id = (SELECT id FROM turn_commands WHERE chat_id = $1 AND finished_at IS NULL ORDER BY position LIMIT 1)
           AND status IN ('pending','submitted') RETURNING chat_id
       ) SELECT pg_notify('guild_turn_queue', chat_id::text) FROM cancelled`, [chat],
    );
  }

  /** Cancels every unfinished command of a chat (archiving). */
  async cancelAllWaiting(chat: string): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET status = 'cancelled', finished_at = now() WHERE chat_id = $1 AND finished_at IS NULL AND status IN ('pending','submitted')",
      [chat],
    );
  }

  /** The command row by id + chat (the withdraw path; no request material
   *  to re-verify — the caller is org/user-gated by the route). */
  async byId(id: string, chat: string, db: PoolClient | PlatformPool = this.pool): Promise<TurnCommand | undefined> {
    const res = await db.query<TurnCommand>(
      "SELECT id, org_id, user_id, chat_id, request, payload, status, invocation_id, position FROM turn_commands WHERE id = $1 AND chat_id = $2",
      [id, chat],
    );
    return res.rows[0];
  }

  /** Withdraws an accepted command only while it can still be kept out of kagent. */
  async withdrawPending(id: string, chat: string): Promise<boolean> {
    const result = await this.pool.query(
      `WITH cancelled AS (
         UPDATE turn_commands SET status = 'cancelled', finished_at = now()
         WHERE id = $1 AND chat_id = $2 AND status = 'pending'
           AND invocation_id IS NULL AND finished_at IS NULL RETURNING chat_id
       ) SELECT pg_notify('guild_turn_queue', chat_id::text) FROM cancelled`,
      [id, chat],
    );
    return result.rowCount === 1;
  }

  /** Marks one command failed when its delivery into the durable
   *  conversation threw (the accept's echo stays — the user typed it — but
   *  the row stops claiming a pending delivery). */
  async failUnsubmitted(id: string): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET status = 'failed', finished_at = coalesce(finished_at, now()) WHERE id = $1 AND status = 'pending' AND finished_at IS NULL",
      [id],
    );
  }

  /** Drops a command whose input never reached the conversation, so a
   *  retry under the same id is accepted afresh. A delivered command is
   *  kept. */
  async discardUnsubmitted(id: string): Promise<void> {
    await this.pool.query(
      "DELETE FROM turn_commands WHERE id = $1 AND status IN ('pending', 'failed') AND invocation_id IS NULL",
      [id],
    );
  }
}

/** JSON value equality: structural, object keys unordered. */
function deepEq(a: unknown, b: unknown): boolean {
  if (a === b) return true;
  if (a === null || b === null || typeof a !== "object" || typeof b !== "object") return false;
  if (Array.isArray(a) || Array.isArray(b)) {
    if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) return false;
    return a.every((item, i) => deepEq(item, b[i]));
  }
  const ka = Object.keys(a as Record<string, unknown>).sort();
  const kb = Object.keys(b as Record<string, unknown>).sort();
  if (ka.length !== kb.length || ka.some((k, i) => k !== kb[i])) return false;
  return ka.every((k) => deepEq((a as Record<string, unknown>)[k], (b as Record<string, unknown>)[k]));
}
