// Move stored image blobs out of the database.
//
// Rewrites inline images in durable entries as artifact references. A thread
// event is updated only when a single durable message owns its call and all
// its image values match. Ambiguous entries and unmatched events keep their
// bytes. A retry can verify a converted entry against the stored objects.
//
// --dry-run reads the source data and reports the plan without writing it.
//
//   bun scripts/spill-entry-images.mjs --database-url postgres://… [--dry-run]
//
// Needs the same S3 settings as the server (GUILD_S3_*), because the bytes
// move into that bucket.

import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import pg from "pg";

if (!process.versions.bun) {
  const result = spawnSync("bun", [fileURLToPath(import.meta.url), ...process.argv.slice(2)], { stdio: "inherit" });
  if (result.error) console.error(result.error.message);
  process.exit(result.status ?? 1);
}

const args = process.argv.slice(2);
const flag = (name) => {
  const at = args.indexOf(name);
  return at === -1 ? null : (args[at + 1] ?? "");
};
const dryRun = args.includes("--dry-run");
const databaseUrl =
  flag("--database-url") ?? process.env.GUILD_DATABASE_URL ?? "postgres://guild:guild@127.0.0.1:5432/guild";

const { ObjectStore } = await import("../apps/server/src/platform/s3.ts");
const { ToolArtifactStore } = await import("../apps/server/src/platform/store/tool-artifacts.ts");
const { spillImageParts } = await import("../apps/server/src/chats/media-spill.ts");
const { AttachmentStore } = await import("../apps/server/src/platform/store/attachments.ts");
const { MediaResolver, isImagePart, parseMediaRef } = await import("../apps/server/src/platform/media-ref.ts");

const objects = new ObjectStore({
  s3Url: process.env.GUILD_S3_URL ?? "http://127.0.0.1:9000",
  s3Bucket: process.env.GUILD_S3_BUCKET ?? "guild",
  s3AccessKeyId: process.env.GUILD_S3_ACCESS_KEY_ID ?? "guild",
  s3SecretAccessKey: process.env.GUILD_S3_SECRET_ACCESS_KEY ?? "guild",
});
const pool = new pg.Pool({ connectionString: databaseUrl, max: 2 });
const artifacts = new ToolArtifactStore(pool);

const resolver = new MediaResolver({ artifacts, objects, attachments: new AttachmentStore(pool) });
const imageUri = (part) => `data:${part.mimeType};base64,${part.data}`;

function* imageMessages(record, entryId) {
  for (const [index, message] of (record.model ?? []).entries()) {
    if (!Array.isArray(message.content)) continue;
    const images = message.content.filter(isImagePart);
    if (images.length === 0) continue;
    const inlineCount = images.filter((part) => parseMediaRef(part.data) === null).length;
    // Keep the legacy spill key for ordinary calls and single member
    // messages. A mixed message's remaining bytes need a separate key.
    const memberKey = index === 0 ? `entry-${entryId}` : `entry-${entryId}/message-${index}`;
    const spillKey =
      inlineCount > 0 && inlineCount < images.length
        ? `entry-${entryId}/message-${index}/inline`
        : (message.toolCallId ?? memberKey);
    const keys = new Set([spillKey]);
    if (typeof message.toolCallId === "string") keys.add(message.toolCallId);
    yield { message, images, inlineCount, spillKey, keys };
  }
}

// Compare the actual source bytes on a retry, when one side is now a
// reference. A different MIME type, order, value or number of images leaves
// the original display copy in place.
async function matchingImages(orgId, original, replacements) {
  if (original.length !== replacements?.length) return false;
  for (const [index, uri] of original.entries()) {
    const next = replacements[index];
    if (uri === next) continue;
    if (parseMediaRef(uri) !== null || parseMediaRef(next) === null) return false;
    if ((await resolver.resolve(orgId, next)) !== uri) return false;
  }
  return true;
}

let movedEntries = 0;
let movedImages = 0;
let movedEvents = 0;
let unmatchedImages = 0;
let ambiguousEntryImages = 0;
/** chat + call → the references its event's images now name. */
const refsByCall = new Map();
try {
  const rows = await pool.query(
    `SELECT e.id, e.record, cc.chat_id, c.org_id
       FROM entries e
       JOIN chat_conversations cc ON cc.conversation_id = e.conversation_id
       JOIN chats c ON c.id = cc.chat_id
      WHERE e.record LIKE '%"image"%'
      ORDER BY e.id`,
  );
  // An artifact id depends on the chat and call. Find reused keys before
  // either owner spills, including owners whose entries already hold refs.
  const seen = new Set();
  const ambiguous = new Set();
  for (const row of rows.rows) {
    for (const { keys } of imageMessages(JSON.parse(row.record), row.id)) {
      for (const key of keys) {
        const scoped = `${row.chat_id}:${key}`;
        if (seen.has(scoped)) ambiguous.add(scoped);
        seen.add(scoped);
      }
    }
  }
  for (const row of rows.rows) {
    const record = JSON.parse(row.record);
    let changed = false;
    for (const { message, images, inlineCount, spillKey, keys } of imageMessages(record, row.id)) {
      if ([...keys].some((key) => ambiguous.has(`${row.chat_id}:${key}`))) {
        ambiguousEntryImages += inlineCount;
        continue;
      }
      if (inlineCount > 0) {
        movedImages += inlineCount;
        changed = true;
        if (!dryRun) {
          const spilled = await spillImageParts(
            { artifacts, objects },
            { orgId: row.org_id, chatId: row.chat_id, callId: spillKey, toolName: message.toolName ?? "member" },
            message.content,
          );
          if (
            !(await matchingImages(row.org_id, images.map(imageUri), spilled.parts.filter(isImagePart).map(imageUri)))
          ) {
            throw new Error(`Artifact bytes differ from entry ${row.id}. Kept the inline entry.`);
          }
          message.content = spilled.parts;
        }
      }
      if (typeof message.toolCallId === "string") {
        refsByCall.set(`${row.chat_id}:${message.toolCallId}`, message.content.filter(isImagePart).map(imageUri));
      }
    }
    if (!changed) continue;
    movedEntries += 1;
    if (dryRun) continue;
    const updated = await pool.query("UPDATE entries SET record = $2 WHERE id = $1 AND record = $3", [
      row.id,
      JSON.stringify(record),
      row.record,
    ]);
    if (updated.rowCount !== 1) throw new Error(`Entry ${row.id} changed during conversion. Rerun to reconcile.`);
  }

  const events = await pool.query(
    `SELECT e.id, e.chat_id, e.payload, c.org_id
       FROM thread_events e JOIN chats c ON c.id = e.chat_id
      WHERE e.type = 'tool_result'
        AND jsonb_typeof(e.payload->'images') = 'array'
        AND jsonb_array_length(e.payload->'images') > 0
      ORDER BY e.id`,
  );
  for (const row of events.rows) {
    const payload = row.payload;
    const images = payload.images;
    if (!images.every((uri) => typeof uri === "string")) {
      unmatchedImages += images.length;
      continue;
    }
    if (images.every((uri) => parseMediaRef(uri) !== null)) continue;
    // Only replace the display copy when its durable source is known. An
    // unmatched event may hold the last copy of the image.
    const refs = refsByCall.get(`${row.chat_id}:${payload.call_id}`);
    if (!(await matchingImages(row.org_id, images, refs))) {
      unmatchedImages += images.length;
      continue;
    }
    movedEvents += 1;
    if (dryRun) continue;
    const updated = await pool.query(
      "UPDATE thread_events SET payload = jsonb_set(payload, '{images}', $2::jsonb) WHERE id = $1 AND payload->'images' = $3::jsonb",
      [row.id, JSON.stringify(refs), JSON.stringify(images)],
    );
    if (updated.rowCount !== 1) throw new Error(`Event ${row.id} changed during conversion. Rerun to reconcile.`);
  }
  console.log(
    `${dryRun ? "[dry run] " : ""}entries ${movedEntries} (images ${movedImages}), ` +
      `events ${movedEvents} (preserved ${unmatchedImages} unmatched event images, ${ambiguousEntryImages} ambiguous inline entry images)`,
  );
} finally {
  await pool.end();
  objects.destroy();
}
