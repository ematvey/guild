// Member attachment chips and the text sent with a kagent turn.

import { attachmentObjectKey, type AttachmentRow } from "../platform/store/attachments.js";
import type { ObjectStore } from "../platform/s3.js";
import type { MessageAttachment } from "../platform/domain/thread-events.js";
import { isTextual, modalityOf } from "../platform/domain/mime.js";
/** Inline cap for one document attachment's textual content (chars) — a
 *  single huge file must not blow the context window by itself. */
const ATTACHMENT_INLINE_LIMIT = 80_000;

/** Builds the arrival-turn user event from the requested attachment ids (in
 *  the chat's attachment order): chip metadata plus the text appended to the
 *  typed message (inlined document text, or a note for media). The marker
 *  `"\n\n[Attachment: "` is the UI's strip boundary — clients render the
 *  typed text plus chips, not the wire text. */
export async function buildTurnText(
  objects: ObjectStore,
  orgId: string,
  requested: readonly string[],
  rows: readonly AttachmentRow[],
): Promise<{ chips: MessageAttachment[]; inline: string }> {
  const chips: MessageAttachment[] = [];
  const blocks: string[] = [];
  for (const row of rows) {
    if (!requested.includes(row.id)) continue;
    const modality = modalityOf(row.content_type);
    chips.push({
      id: row.id,
      filename: row.filename,
      content_type: row.content_type,
      size_bytes: Number(row.size_bytes),
      modality,
    });
    const label = `[Attachment: ${row.filename} (${row.content_type}, ${row.size_bytes} bytes)`;
    if (modality !== "document" || !isTextual(row.content_type, row.filename)) {
      blocks.push(`${label} — stored; content unavailable to this Agent]`);
      continue;
    }
    let text: string;
    try {
      text = (await objects.get(attachmentObjectKey(orgId, row.id, row.filename))).toString("utf-8");
    } catch (error) {
      const name = (error as { name?: string }).name;
      if (name !== "NoSuchKey" && name !== "NotFound") throw error;
      text = "";
    }
    if (text.length > ATTACHMENT_INLINE_LIMIT) {
      text = `${Array.from(text).slice(0, ATTACHMENT_INLINE_LIMIT).join("")}\n…[truncated]`;
    }
    blocks.push(text ? `${label}]\n${text}` : `${label} — content not inlined]`);
  }
  return { chips, inline: blocks.join("\n\n") };
}
