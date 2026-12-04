import type { MessageAttachment } from "../platform/domain/thread-events.js";

/** Entry kind of a member's message. */
export const MEMBER_MESSAGE_KIND = "guild.member-message";

export interface MemberMessage {
  /** The message id: the turn command id, and the id of its thread row. */
  message_id: string;
  text: string;
  attachments: MessageAttachment[];
}

/** The input entry a member's message is placed as. */
export function memberMessageEntry(message: MemberMessage): { kind: string; data: MemberMessage } {
  return { kind: MEMBER_MESSAGE_KIND, data: message };
}

/** The message an entry (or a queued item's entry) carries, or null. */
export function memberMessageOf(entry: { kind: string; data?: unknown } | undefined): MemberMessage | null {
  if (entry?.kind !== MEMBER_MESSAGE_KIND) return null;
  const data = entry.data as Partial<MemberMessage> | null;
  if (data === null || typeof data !== "object" || typeof data.message_id !== "string") return null;
  return {
    message_id: data.message_id,
    text: typeof data.text === "string" ? data.text : "",
    attachments: Array.isArray(data.attachments) ? data.attachments : [],
  };
}
