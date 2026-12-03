// Tool artifacts: the bytes a tool result, a staged file or a tool-result
// image cannot carry inline become a tool_artifacts row + object-storage
// bytes, reachable by id or filename through the `download` tool and the
// chat-files list. The write is idempotent — deterministic uuid v5 +
// ON CONFLICT DO NOTHING — so a replay reuses the row.
//
// Text results are not spilled here: the harness already bounds every tool
// result, and its full-output file lives in the chat's own execution
// environment, where `read` reaches it.

import { ApiError } from "../platform/errors.js";
import type { ObjectStore } from "../platform/s3.js";
import { safeFilename } from "../platform/store/attachments.js";
import {
  artifactUuid,
  type ToolArtifactStore,
  toolArtifactObjectKey,
  type ToolArtifactRow,
} from "../platform/store/tool-artifacts.js";

/** Inline tool-result image bytes above this size stay out of the event.
 *  (A text result is bounded by its own tool, not here.) */
export const SPILL_THRESHOLD_BYTES = 64 * 1024;

export interface SpilledArtifact {
  artifact_id: string;
  filename: string;
  content_type: string;
  size_bytes: number;
}

/** Whether a tool result's inline images stay on its event. They are a
 *  display copy (the durable entry keeps the model's own), so the shared
 *  threshold bounds them: past it the event drops them instead of carrying
 *  megabytes of base64 into every ThreadState frame. */
export function imagesFitInline(images: readonly string[]): boolean {
  let total = 0;
  for (const image of images) {
    total += image.length;
    if (total > SPILL_THRESHOLD_BYTES) return false;
  }
  return true;
}

function spilledFromRow(row: ToolArtifactRow): SpilledArtifact {
  return {
    artifact_id: row.id,
    filename: row.filename,
    content_type: row.content_type,
    size_bytes: row.size_bytes,
  };
}

/** Creates (or reuses) the artifact row and object bytes for one tool
 *  result, resolving the filename collision rule: when the same filename
 *  already exists in the chat under a different artifact, the materialized
 *  filename is prefixed with a short id segment (deterministic — the
 *  segment derives from the fixed artifact id, so a replay re-derives the
 *  same materialized name). */
export async function spillArtifact(
  artifacts: ToolArtifactStore,
  objects: ObjectStore,
  orgId: string,
  chatId: string,
  callId: string,
  toolName: string,
  filename: string,
  contentType: string,
  bytes: Buffer,
): Promise<SpilledArtifact> {
  const artifactId = artifactUuid(chatId, callId);
  // Replay fast path: the artifact of this call already exists.
  try {
    return spilledFromRow(await artifacts.get(orgId, artifactId));
  } catch (error) {
    if (!(error instanceof ApiError) || error.status !== 404) throw error;
  }
  let safe = safeFilename(filename) ?? "artifact.bin";
  // Collision rule: same filename under a different artifact in this chat
  // gets an id-prefix.
  const existing = await artifacts.listForChat(orgId, chatId);
  if (existing.some((row) => row.filename === safe)) {
    const seg = artifactId.replaceAll("-", "").slice(0, 8);
    safe = `${seg}_${safe}`;
  }
  const key = toolArtifactObjectKey(orgId, artifactId, safe);
  await objects.put(key, bytes);
  const row = await artifacts.create(artifactId, orgId, chatId, safe, contentType, bytes.length, key, toolName, callId);
  return spilledFromRow(row);
}
