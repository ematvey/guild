/** A turn submitted into a chat's conversation. The HTTP routes assemble
 *  it after authorizing the Member. */
export interface SubmitTurnInput {
  orgId: string;
  /** The command id (turn_commands row): the submission's request id, so a
   *  retried dispatch cannot double-admit. */
  requestId: string;
  /** Composed user turn content (typed message + inlined attachment text). */
  content: string;
  /** Image attachments carried by kagent file parts. */
  images: { filename?: string; mimeType: string; data: string }[];
  model: string | null;
  /** Place the input as this entry instead of `pi.user` (a child result, a
   *  posted turn); the transcript row is projected from it. */
  entry?: { kind: string; data?: unknown };
}
