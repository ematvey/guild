// Links Guild Threads and commands to the kagent Sessions and Tasks that execute them.

import { withTransaction, type PlatformPool } from "../db.js";

export class ConversationMapStore {
  constructor(private readonly pool: PlatformPool) {}

  /** Resolves a Thread only under the Member whose upstream principal owns its Session. */
  async sessionOf(chatId: string, orgId: string, memberId: string): Promise<{
    agent: string | null;
    sessionId: string | null;
  } | null> {
    const result = await this.pool.query<{ agent: string | null; sessionId: string | null }>(
      `SELECT kagent_agent AS agent, kagent_session_id AS "sessionId"
       FROM chats WHERE id = $1 AND org_id = $2 AND user_id = $3 AND deleted_at IS NULL`,
      [chatId, orgId, memberId],
    );
    return result.rows[0] ?? null;
  }

  /** Keep title writes ordered with the Thread rename until kagent acknowledges. */
  withSessionTitle(
    chatId: string,
    write: (session: { org_id: string; user_id: string; title: string | null; kagent_session_id: string }) => Promise<void>,
  ): Promise<void> {
    return withTransaction(this.pool, async (client) => {
      const { rows: [session] } = await client.query<Parameters<typeof write>[0]>(
        `SELECT org_id, user_id, title, kagent_session_id FROM chats
         WHERE id = $1 AND NOT internal AND deleted_at IS NULL AND kagent_session_id IS NOT NULL
         FOR NO KEY UPDATE`,
        [chatId],
      );
      if (session) await write(session);
    });
  }

  async titledSessions(): Promise<string[]> {
    const { rows } = await this.pool.query<{ id: string }>(
      `SELECT id FROM chats WHERE kagent_session_id IS NOT NULL AND NOT internal AND deleted_at IS NULL
       AND title IS NOT NULL AND title <> '' ORDER BY id`,
    );
    return rows.map(({ id }) => id);
  }

  /** Commits an upstream admission under the original product command.
   * A recovered acknowledgement can confirm the same link but cannot replace it. */
  async linkTask(input: {
    chatId: string;
    orgId: string;
    memberId: string;
    commandId: string;
    agent: string;
    sessionId: string;
    taskId: string;
  }): Promise<void> {
    await withTransaction(this.pool, async (client) => {
      const linked = await client.query(
        `UPDATE chats
         SET kagent_agent = $4, kagent_session_id = $5
         WHERE id = $1 AND org_id = $2 AND user_id = $3 AND deleted_at IS NULL
           AND (kagent_agent IS NULL OR kagent_agent = $4)
           AND (kagent_session_id IS NULL OR kagent_session_id = $5)`,
        [input.chatId, input.orgId, input.memberId, input.agent, input.sessionId],
      );
      if (linked.rowCount !== 1) throw new Error("Thread does not own this kagent Session");

      const command = await client.query(
        `UPDATE turn_commands SET kagent_task_id = $5
         WHERE id = $1 AND chat_id = $2 AND org_id = $3 AND user_id = $4
           AND (kagent_task_id IS NULL OR kagent_task_id = $5)`,
        [input.commandId, input.chatId, input.orgId, input.memberId, input.taskId],
      );
      if (command.rowCount !== 1) throw new Error("Command does not own this kagent Task");
    });
  }

  /** The chats mapped to one conversation. */
  async chatsOf(conversationId: string | number): Promise<string[]> {
    const res = await this.pool.query<{ chat_id: string }>(
      "SELECT chat_id FROM chat_conversations WHERE conversation_id = $1",
      [conversationId],
    );
    return res.rows.map((row) => row.chat_id);
  }
}
