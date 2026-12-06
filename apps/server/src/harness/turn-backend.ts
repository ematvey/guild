/** A turn submitted into a chat's conversation. The HTTP routes assemble
 *  it after authorizing the Member. */
export interface SubmitTurnInput {
  /** The command id (turn_commands row): the submission's request id, so a
   *  retried dispatch cannot double-admit. */
  requestId: string;
  /** Registry Agent selected for a new personal Thread. */
  kagentAgentUid?: string;
  /** Composed user turn content (typed message + inlined attachment text). */
  content: string;
  /** Image attachments carried by kagent file parts. */
  images: { filename?: string; mimeType: string; data: string }[];
  /** Member message used for the product transcript and recall. */
  entry?: { kind: string; data?: unknown };
}
