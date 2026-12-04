// Member attachment chips and the text sent with a kagent turn.

import { StringDecoder } from "node:string_decoder";
import { attachmentObjectKey, type AttachmentRow } from "../platform/store/attachments.js";
import type { ObjectStore } from "../platform/s3.js";
import type { MessageAttachment } from "../platform/domain/thread-events.js";
import type { SubmitTurnInput } from "../harness/turn-backend.js";
import { isTextual, modalityOf } from "../platform/domain/mime.js";
/** Inline cap for one document attachment's textual content (chars) — a
 *  single huge file must not blow the context window by itself. */
const ATTACHMENT_INLINE_LIMIT = 80_000;
const DOCUMENT_CHARS_PER_TURN = 4 * ATTACHMENT_INLINE_LIMIT;
// Base64 encoding expands the bytes. Leave room for text and framing
// in kagent's 16 MiB message limit.
const IMAGE_BYTES_PER_TURN = 8 * 1024 * 1024;
const IMAGE_MEDIA_TYPES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif"]);

async function readDocumentPrefix(objects: Pick<ObjectStore, "getStream">, key: string, limit: number) {
  const decoder = new StringDecoder("utf8");
  const stream = await objects.getStream(key);
  let text = "";
  let length = 0;
  for await (const bytes of stream) {
    const characters = Array.from(decoder.write(bytes));
    const remaining = limit - length;
    if (characters.length > remaining) {
      return { text: text + characters.slice(0, remaining).join(""), length: limit, truncated: true };
    }
    text += characters.join("");
    length += characters.length;
  }
  const tail = Array.from(decoder.end());
  return { text: text + tail.slice(0, limit - length).join(""), length: Math.min(limit, length + tail.length),
    truncated: length + tail.length > limit };
}

/** Builds the arrival-turn user event from the requested attachment ids (in
 *  the chat's attachment order): chip metadata plus the text appended to the
 *  typed message (inlined document text, or a note for media). The marker
 *  `"\n\n[Attachment: "` is the UI's strip boundary — clients render the
 *  typed text plus chips, not the wire text. */
export async function buildTurnText(
  objects: Pick<ObjectStore, "get" | "getStream">,
  orgId: string,
  requested: readonly string[],
  rows: readonly AttachmentRow[],
): Promise<{ chips: MessageAttachment[]; inline: string; images: SubmitTurnInput["images"] }> {
  const requestedIds = new Set(requested);
  const chips: MessageAttachment[] = [];
  const blocks: string[] = [];
  const images: SubmitTurnInput["images"] = [];
  let remainingImageBytes = IMAGE_BYTES_PER_TURN;
  let remainingDocumentChars = DOCUMENT_CHARS_PER_TURN;
  for (const row of rows) {
    if (!requestedIds.has(row.id)) continue;
    const modality = modalityOf(row.content_type);
    chips.push({
      id: row.id,
      filename: row.filename,
      content_type: row.content_type,
      size_bytes: Number(row.size_bytes),
      modality,
    });
    const label = `[Attachment: ${row.filename} (${row.content_type}, ${row.size_bytes} bytes)`;
    const image = IMAGE_MEDIA_TYPES.has(row.content_type) && Number(row.size_bytes) <= remainingImageBytes;
    const document = remainingDocumentChars > 0 && modality === "document" && isTextual(row.content_type, row.filename);
    const key = attachmentObjectKey(orgId, row.id, row.filename);
    try {
      if (image) {
        const bytes = await objects.get(key);
        if (bytes.length && bytes.length <= remainingImageBytes) {
          images.push({ filename: row.filename, mimeType: row.content_type, data: bytes.toString("base64") });
          remainingImageBytes -= bytes.length;
          blocks.push(`${label} — included as an image]`);
          continue;
        }
      } else if (document) {
        const { text, length, truncated } = await readDocumentPrefix(objects, key, Math.min(ATTACHMENT_INLINE_LIMIT, remainingDocumentChars));
        remainingDocumentChars -= length;
        if (text) {
          blocks.push(`${label}]\n${text}${truncated ? "\n…[truncated]" : ""}`);
          continue;
        }
      }
    } catch (error) {
      const name = (error as { name?: string }).name;
      if (name !== "NoSuchKey" && name !== "NotFound") throw error;
      blocks.push(`${label} — file missing from storage]`);
      continue;
    }
    blocks.push(`${label} — original bytes available through hosted file transfer]`);
  }
  return { chips, inline: blocks.join("\n\n"), images };
}
