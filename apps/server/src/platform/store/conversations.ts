// The chat ↔ durable-conversation mapping (chat_conversations): which
// pi-durable conversation holds a chat's agent state, and the project
// instruction chain the chat's latest desktop submit carried.

import { withTransaction, type PlatformPool } from "../db.js";

/** One durable submission's projected state (chat_submission_projections). */
export interface SubmissionProjection {
  id: string | number;
  status: string;
  entry: string | number | null;
  answer: string | number | null;
}

export class ConversationMapStore {
  constructor(private readonly pool: PlatformPool) {}

  /** `create` commits the conversation and its chat link together. */
  async ensure(chatId: string, create: () => Promise<number>): Promise<number> {
    const existing = await this.conversationOf(chatId);
    if (existing !== null) return existing;
    try {
      return await create();
    } catch (error) {
      // Another process can win creation. Use only a committed link.
      const winner = await this.conversationOf(chatId);
      if (winner !== null) return winner;
      throw error;
    }
  }

  /** The chat's conversation id; null when it has none. */
  async conversationOf(chatId: string): Promise<number | null> {
    const res = await this.pool.query<{ conversation_id: string }>(
      "SELECT conversation_id FROM chat_conversations WHERE chat_id = $1",
      [chatId],
    );
    return res.rows[0] === undefined ? null : Number(res.rows[0].conversation_id);
  }

  /** The conversation ids of the given chats that have one. */
  async conversationsOf(chatIds: readonly string[]): Promise<Map<string, number>> {
    const out = new Map<string, number>();
    if (chatIds.length === 0) return out;
    const res = await this.pool.query<{ chat_id: string; conversation_id: string }>(
      "SELECT chat_id, conversation_id FROM chat_conversations WHERE chat_id = ANY($1::uuid[])",
      [chatIds],
    );
    for (const row of res.rows) out.set(row.chat_id, Number(row.conversation_id));
    return out;
  }

  /** The chats mapped to one conversation. */
  async chatsOf(conversationId: string | number): Promise<string[]> {
    const res = await this.pool.query<{ chat_id: string }>(
      "SELECT chat_id FROM chat_conversations WHERE conversation_id = $1",
      [conversationId],
    );
    return res.rows.map((row) => row.chat_id);
  }

  /** Drops the chat's mapping (its conversation is gone). */
  async remove(chatId: string): Promise<void> {
    await this.pool.query("DELETE FROM chat_conversations WHERE chat_id = $1", [chatId]);
  }

  /** The project instruction chain the chat's latest submit carried. */
  async projectInstructions(chatId: string): Promise<string | undefined> {
    const res = await this.pool.query<{ project_instructions: string | null }>(
      "SELECT project_instructions FROM chat_conversations WHERE chat_id = $1",
      [chatId],
    );
    return res.rows[0]?.project_instructions ?? undefined;
  }

  async setProjectInstructions(chatId: string, instructions: string): Promise<void> {
    await this.pool.query("UPDATE chat_conversations SET project_instructions = $2 WHERE chat_id = $1", [
      chatId,
      instructions,
    ]);
  }

  /** Upserts the submissions' projected state and advances the chat's
   *  reconciliation cursor to the highest id, in one transaction; a cursor
   *  on another conversation restarts at this batch. */
  async acknowledgeSubmissions(
    chatId: string,
    conversationId: string | number,
    records: readonly SubmissionProjection[],
  ): Promise<void> {
    if (records.length === 0) return;
    await withTransaction(this.pool, async (client) => {
      for (const record of records) {
        await client.query(
          `INSERT INTO chat_submission_projections(submission_id,chat_id,status,entry_id,answer_id)
          VALUES($1,$2,$3,$4,$5) ON CONFLICT(submission_id) DO UPDATE SET status=EXCLUDED.status,entry_id=EXCLUDED.entry_id,answer_id=EXCLUDED.answer_id`,
          [record.id, chatId, record.status, record.entry, record.answer],
        );
      }
      const last = records.reduce((max, record) => Math.max(max, Number(record.id)), 0);
      await client.query(
        `INSERT INTO chat_reconciliation_cursors(chat_id,conversation_id,submission_id) VALUES($1,$2,$3)
        ON CONFLICT(chat_id) DO UPDATE SET conversation_id=EXCLUDED.conversation_id,
          submission_id=CASE WHEN chat_reconciliation_cursors.conversation_id=EXCLUDED.conversation_id
            THEN GREATEST(chat_reconciliation_cursors.submission_id,EXCLUDED.submission_id) ELSE EXCLUDED.submission_id END`,
        [chatId, conversationId, last],
      );
    });
  }
}
