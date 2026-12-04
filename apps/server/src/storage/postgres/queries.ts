// Reads of imported Pi journal records, kept as JSON text.

export interface DurableQueryable {
  query<R extends Record<string, unknown> = Record<string, unknown>>(
    text: string,
    values?: unknown[],
  ): Promise<{ rows: R[] }>;
}

export async function compactionTask(
  db: DurableQueryable,
  chatId: string,
  taskId: number,
): Promise<{ status: string; record: string } | null> {
  const result = await db.query<{ status: string; record: string }>(
    `SELECT t.status,t.record FROM tasks t
     JOIN chat_conversations c ON c.conversation_id=t.conversation_id
     WHERE c.chat_id=$1 AND t.id=$2 AND t.kind='"pi.compaction"'`,
    [chatId, taskId],
  );
  return result.rows[0] ?? null;
}

export async function chatSubmission(
  db: DurableQueryable,
  chatId: string,
  submissionId: number,
): Promise<{ status: string; record: string } | null> {
  const result = await db.query<{ status: string; record: string }>(
    `SELECT s.status,s.record FROM submissions s
     JOIN chat_conversations c ON c.conversation_id=s.conversation_id
     WHERE c.chat_id=$1 AND s.id=$2`,
    [chatId, submissionId],
  );
  return result.rows[0] ?? null;
}

export async function submissionRequestId(db: DurableQueryable, submissionId: number): Promise<string | null> {
  const result = await db.query<{ request_id: string | null }>(
    "SELECT request_id::jsonb #>> '{}' AS request_id FROM submissions WHERE id=$1",
    [submissionId],
  );
  return result.rows[0]?.request_id ?? null;
}

export async function entriesSinceHeadAfter(
  db: DurableQueryable,
  orgId: string,
  chatId: string,
  afterId: number,
  limit: number,
): Promise<string[]> {
  const result = await db.query<{ record: string }>(
    `SELECT e.record FROM entries e
     JOIN chat_conversations cc ON cc.conversation_id = e.conversation_id
     JOIN chats ch ON ch.id = cc.chat_id
     WHERE ch.org_id = $1 AND ch.id = $2 AND e.id > $3
       AND e.id > COALESCE((SELECT h.id FROM entries h
         WHERE h.conversation_id = e.conversation_id AND h.head IS NOT NULL ORDER BY h.id DESC LIMIT 1), 0)
     ORDER BY e.id ASC LIMIT $4`,
    [orgId, chatId, afterId, limit],
  );
  return result.rows.map((row) => row.record);
}

export async function assistantEntriesSinceHead(
  db: DurableQueryable,
  orgId: string,
  chatId: string,
  limit: number,
): Promise<string[]> {
  const result = await db.query<{ record: string }>(
    `SELECT e.record FROM entries e
     JOIN chat_conversations cc ON cc.conversation_id = e.conversation_id
     JOIN chats ch ON ch.id = cc.chat_id
     WHERE ch.org_id = $1 AND ch.id = $2
       AND e.id > COALESCE((SELECT h.id FROM entries h
         WHERE h.conversation_id = e.conversation_id AND h.head IS NOT NULL ORDER BY h.id DESC LIMIT 1), 0)
       AND e.kind = 'pi.assistant'
     ORDER BY e.id DESC LIMIT $3`,
    [orgId, chatId, limit],
  );
  return result.rows.map((row) => row.record);
}
