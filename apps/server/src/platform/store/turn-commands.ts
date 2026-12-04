// Guild command identity and its correlation with the kagent Task.

import { submissionRequestId } from "../../storage/postgres/queries.js";
import { ApiError } from "../errors.js";
import { withTransaction, type PlatformPool } from "../db.js";
import { jsonbText, jsonValue } from "../domain/text.js";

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
  model: string;
  member_text: string | null;
}

export class TurnCommandStore {
  constructor(private readonly pool: PlatformPool) {}

  async admitKagent(
    chatId: string, orgId: string, requestId: string, agentId: string, target: string,
  ): Promise<KagentCommand> {
    const found = await withTransaction(this.pool, async (client) => {
      await client.query("SELECT id FROM chats WHERE id = $1 FOR UPDATE", [chatId]);
      return client.query<KagentCommand>(
      `UPDATE turn_commands tc SET status = 'running', invocation_id = 'kagent:' || tc.position,
         payload = tc.payload || jsonb_build_object('kagent_target', $5::text, 'machine_binding', (
           SELECT jsonb_build_array(p.id, p.machine_id, p.folder) FROM projects p WHERE p.id = c.project_id
         ))
       FROM chats c WHERE tc.id = $1 AND tc.chat_id = $2 AND tc.org_id = $3
         AND c.id = tc.chat_id AND c.user_id = tc.user_id AND c.archived_at IS NULL AND c.deleted_at IS NULL
         AND tc.status = 'pending'
         AND EXISTS (SELECT 1 FROM agent_threads t WHERE t.chat_id = c.id AND t.agent_id = $4)
         AND NOT EXISTS (
           SELECT 1 FROM turn_commands a WHERE a.chat_id = c.id
             AND a.status = 'running' AND a.invocation_id LIKE 'kagent:%'
         )
       RETURNING tc.*, COALESCE(tc.payload->>'model', 'assistant') AS model,
         tc.payload->>'user_message' AS member_text, tc.payload->>'kagent_target' AS kagent_target`,
      [requestId, chatId, orgId, agentId, target],
      );
    }).catch((error: unknown) => {
      if ((error as { code?: string }).code === "23505") throw ApiError.conflict("thread_busy", "Wait for the current turn to finish");
      throw error;
    });
    const command = found.rows[0];
    if (!command) throw ApiError.conflict("thread_busy", "This thread cannot start another turn");
    return command;
  }

  async activeKagent(chatId?: string): Promise<KagentCommand[]> {
    const result = await this.pool.query<KagentCommand>(
      `SELECT tc.*, COALESCE(tc.payload->>'model', 'assistant') AS model,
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
      if (inserted.rowCount === 1) {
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

  /** Marks the command submitted to the durable conversation
   *  (invocation_id = the submission id). */
  async submitted(id: string, invocation: string): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET invocation_id = coalesce(invocation_id,$2), status = CASE WHEN status = 'pending' THEN 'submitted' ELSE status END WHERE id = $1",
      [id, invocation],
    );
  }

  /** The command enters its run (the bridge's run_start). None = unknown
   *  command (legacy); Some(false) = someone else's / already finished. */
  async begin(id: string, chat: string, invocation: string): Promise<boolean | undefined> {
    return withTransaction(this.pool, async (client) => {
      const res = await client.query<{ status: string; invocation_id: string | null }>(
        "SELECT status, invocation_id FROM turn_commands WHERE id = $1 AND chat_id = $2 FOR UPDATE",
        [id, chat],
      );
      const row = res.rows[0];
      if (!row) {
        return undefined;
      }
      if (row.status === "running") {
        return row.invocation_id === invocation;
      }
      // An archived or deleted chat runs nothing: the command settles cancelled.
      const closed = await client.query<{ closed: boolean }>(
        "SELECT (archived_at IS NOT NULL OR deleted_at IS NOT NULL) AS closed FROM chats WHERE id = $1",
        [chat],
      );
      if (closed.rows[0]?.closed) {
        await client.query(
          "UPDATE turn_commands SET status = 'cancelled', finished_at = coalesce(finished_at, now()) WHERE id = $1 AND finished_at IS NULL",
          [id],
        );
        return false;
      }
      if (row.status !== "pending" && row.status !== "submitted") {
        return false;
      }
      if (row.invocation_id !== null && row.invocation_id !== invocation) {
        return false;
      }
      await client.query(
        "UPDATE turn_commands SET status = 'running', invocation_id = $2, started_seq = coalesce(started_seq, nextval(pg_get_serial_sequence('thread_events','seq'))) WHERE id = $1",
        [id, invocation],
      );
      return true;
    });
  }

  /** The chat's command a submission's request id names. Request identity
   *  is durable before the HTTP acknowledgement updates invocation_id. */
  async forSubmission(chatId: string, submissionId: number): Promise<TurnCommand[]> {
    const requestId = await submissionRequestId(this.pool, submissionId);
    if (requestId === null) return [];
    const result = await this.pool.query<TurnCommand>(
      "SELECT tc.* FROM turn_commands tc WHERE tc.chat_id=$1 AND tc.id::text=$2",
      [chatId, requestId],
    );
    return result.rows;
  }

  async finish(id: string, invocation: string, failed: boolean): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET status = $3, finished_at = coalesce(finished_at, now()) WHERE id = $1 AND invocation_id = $2 AND finished_at IS NULL",
      [id, invocation, failed ? "failed" : "completed"],
    );
  }

  /** Marks a withdrawn (aborted / archived) command cancelled — only an
   *  unfinished one; a settled row keeps its outcome. */
  async settleCancelled(id: string, invocation: string): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET status = 'cancelled', finished_at = coalesce(finished_at, now()) WHERE id = $1 AND invocation_id = $2 AND finished_at IS NULL",
      [id, invocation],
    );
  }

  /** Cancels the oldest unfinished command of a chat (stop / archive
   *  settles queued successors). */
  async cancelWaitingHead(chat: string): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET status = 'cancelled', finished_at = now() WHERE id = (SELECT id FROM turn_commands WHERE chat_id = $1 AND finished_at IS NULL ORDER BY position LIMIT 1) AND status IN ('pending','submitted')",
      [chat],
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
  async byId(id: string, chat: string): Promise<TurnCommand | undefined> {
    const res = await this.pool.query<TurnCommand>(
      "SELECT id, org_id, user_id, chat_id, request, payload, status, invocation_id, position FROM turn_commands WHERE id = $1 AND chat_id = $2",
      [id, chat],
    );
    return res.rows[0];
  }

  /** Marks one unfinished command cancelled regardless of its submission
   *  identity (the withdraw path: a never-submitted command has no
   *  invocation; a settled row keeps its outcome). */
  async settleCancelledById(id: string, chat: string): Promise<void> {
    await this.pool.query(
      "UPDATE turn_commands SET status = 'cancelled', finished_at = coalesce(finished_at, now()) WHERE id = $1 AND chat_id = $2 AND finished_at IS NULL",
      [id, chat],
    );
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

  /** Fails every never-delivered command older than the bound: a pending
   *  row older than a few seconds means its submit threw (the accept and
   *  the submit run back to back), and a wedged durable layer once left
   *  such rows forever. Queued (delivered, waiting) commands carry later
   *  statuses and are untouched. Returns the swept commands. */
  async sweepExpired(maxAgeSeconds: number): Promise<{ id: string; chat_id: string }[]> {
    const res = await this.pool.query<{ id: string; chat_id: string }>(
      "UPDATE turn_commands SET status = 'failed', finished_at = now() WHERE status = 'pending' AND finished_at IS NULL AND created_at < now() - ($1 || ' seconds')::interval RETURNING id, chat_id",
      [String(maxAgeSeconds)],
    );
    return res.rows;
  }

  /** Finds a command by its durable submission identity (the bridge's
   *  run_start/run_end carry submission ids). */
  async byInvocation(invocation: string): Promise<TurnCommand[]> {
    const res = await this.pool.query<TurnCommand>(
      "SELECT id, org_id, user_id, chat_id, request, payload, status, invocation_id, position FROM turn_commands WHERE invocation_id = $1",
      [invocation],
    );
    return res.rows;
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
