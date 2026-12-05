// Attachment endpoints:
// upload bytes into object storage and reference them from a chat.

import { createReadStream } from "node:fs";
import { createHash } from "node:crypto";
import type { AgentStore } from "../../agents/store.js";
import type { Readable } from "node:stream";
import type { FastifyInstance, FastifyReply, FastifyRequest } from "fastify";
import type { IdentityCtx } from "../route-contexts.js";
import type { InfraContext } from "../route-contexts.js";
import { ApiError } from "../errors.js";
import { sortedJson } from "../domain/json.js";
import { parseUuidParam, requireUser, queryParam } from "./error.js";
import { attachmentObjectKey, hostedFileUrl, HOSTED_FILES_PATH, safeFilename } from "../store/attachments.js";
import { contentDisposition } from "../domain/mime.js";
import { previewReply, verifyPreviewLink } from "./preview-link.js";
import type { ChatStore } from "../store/chats.js";
import { uuidv5, uuidv7 } from "../time.js";

import { activeActorMember, actorAuthenticator } from "./actor-mcp.js";

const MAX_ATTACHMENT_BYTES = 64 * 1024 * 1024;
/** MIME type token pair, no parameters: keeps the stored value echo-safe in
 *  the download's Content-Type header. */
const MIME_RE = /^[a-z0-9!#$&^_.+-]+\/[a-z0-9!#$&^_.+-]+$/i;

function safeContentType(raw: string): string {
  const value = raw.trim();
  if (value.length > 128 || !MIME_RE.test(value)) throw ApiError.badRequest("bad content type");
  return value.toLowerCase();
}

export function registerAttachmentRoutes(
  app: FastifyInstance,
  ctx: IdentityCtx,
  infra: InfraContext,
  chats: ChatStore,
): void {
  // Deprecated alias: /api/v1/chats/:chatId/attachments (the thread-domain
  // rename — /api/v1/threads/:chatId/attachments is primary).
  const uploadAttachment = async (req: FastifyRequest, reply: FastifyReply) => {
    const user = await requireUser(ctx, req);
    const chatId = parseUuidParam(req, "chatId");
    const rawFilename = queryParam(req, "filename");
    const filename = rawFilename === undefined ? null : safeFilename(rawFilename);
    if (filename === null) throw ApiError.badRequest("bad filename");
    const contentType = safeContentType(queryParam(req, "content_type") ?? "application/octet-stream");
    // An upload writes into the conversation: the owner's alone.
    const chat = await chats.getOwnChat(user.org_id, chatId, user);
    const id = uuidv7();
    const key = attachmentObjectKey(user.org_id, id, filename);
    const bytes = Buffer.isBuffer(req.body) ? req.body : Buffer.from(typeof req.body === "string" ? req.body : []);
    try {
      await infra.objects.put(key, bytes);
    } catch (error) {
      throw ApiError.internal(`object store write failed: ${(error as Error).message}`);
    }
    const row = await ctx.attachments.create(
      id,
      user.org_id,
      chat.id,
      user.id,
      filename,
      contentType,
      bytes.length,
      key,
    );
    return reply.status(200).send(sortedJson(row));
  };
  app.post("/api/v1/chats/:chatId/attachments", { bodyLimit: MAX_ATTACHMENT_BYTES }, uploadAttachment);
  app.post("/api/v1/threads/:chatId/attachments", { bodyLimit: MAX_ATTACHMENT_BYTES }, uploadAttachment);

  // Deprecated alias: GET /api/v1/chats/:chatId/attachments.
  const listAttachments = async (req: FastifyRequest, reply: FastifyReply) => {
    const user = await requireUser(ctx, req);
    const chatId = parseUuidParam(req, "chatId");
    await chats.getChat(user.org_id, chatId, user);
    const rows = await ctx.attachments.list(user.org_id, chatId);
    return reply.status(200).send({ attachments: rows.map((r) => sortedJson(r)) });
  };
  app.get("/api/v1/chats/:chatId/attachments", listAttachments);
  app.get("/api/v1/threads/:chatId/attachments", listAttachments);

  app.get("/api/v1/attachments/:id", async (req, reply) => {
    const id = parseUuidParam(req, "id");
    // A preview link carries its own signature instead of a session: the
    // browser's frame cannot send the Authorization header.
    const signed = queryParam(req, "preview");
    if (signed !== undefined) {
      verifyPreviewLink(ctx.config.jwtSecret, "attachment", id, signed);
      const row = await ctx.attachments.getById(id);
      const key = attachmentObjectKey(row.org_id, row.id, row.filename);
      return previewReply(reply, await infra.objects.getStream(key), row);
    }
    const user = await requireUser(ctx, req);
    const row = await ctx.attachments.get(user.org_id, id);
    // The attachment rides a chat, so the chat's read gate applies: org
    // scoping alone would let a member pull another member's uploads.
    await chats.getChat(user.org_id, row.chat_id, user);
    const key = attachmentObjectKey(row.org_id, row.id, row.filename);
    let bytes: Readable;
    try {
      bytes = await infra.objects.getStream(key);
    } catch (error) {
      throw ApiError.internal(`object store read failed: ${(error as Error).message}`);
    }
    // `?inline=1` is the preview path: the viewer renders the bytes instead
    // of saving them. The sandboxed iframe the client puts around HTML is
    // what keeps a hostile page off this origin.
    const mode = queryParam(req, "inline") === "1" ? "inline" : "attachment";
    return reply
      .status(200)
      .type(row.content_type)
      .header("content-disposition", contentDisposition(row.filename, mode))
      .header("x-content-type-options", "nosniff")
      .send(bytes);
  });
}

export function stageHostedAttachment(
  ctx: Pick<IdentityCtx, "attachments"> & Pick<InfraContext, "objects">,
  scope: { org_id: string; chat_id: string; agent_id: string; command_id: string },
  rawFilename: string,
  rawContentType: string,
  bytes: Buffer,
) {
  const filename = safeFilename(rawFilename);
  if (!filename) throw ApiError.badRequest("bad filename");
  if (bytes.length > MAX_ATTACHMENT_BYTES) throw ApiError.badRequest("attachment is too large");
  const contentType = safeContentType(rawContentType);
  const digest = createHash("sha256").update(bytes).digest("hex");
  const id = uuidv5(scope.command_id, JSON.stringify([filename, contentType, digest]));
  const key = attachmentObjectKey(scope.org_id, id, filename);
  return ctx.attachments.createAgentFile({
    id, orgId: scope.org_id, chatId: scope.chat_id, authorId: scope.agent_id, commandId: scope.command_id,
    filename, contentType, sizeBytes: bytes.length, objectKey: key,
  }, () => ctx.objects.put(key, bytes, AbortSignal.timeout(30_000)));
}

export function registerHostedAttachmentRoutes(
  app: FastifyInstance,
  ctx: Pick<IdentityCtx, "config" | "identity" | "attachments"> &
    Pick<InfraContext, "objects"> & { chats: ChatStore; agents: Pick<AgentStore, "requireAccess"> },
): void {
  const authenticate = actorAuthenticator(app, ctx.config.kagent.url, "guild-hosted-files");
  const base = HOSTED_FILES_PATH;
  const { hostedFilesOrigin } = ctx.config.kagent;
  const scopeOf = async (req: FastifyRequest) => {
    const actor = await authenticate(req.headers.authorization);
    if (!actor) throw ApiError.unauthorized("Actor identity required");
    const scope = (await activeActorMember(ctx, actor))?.scope;
    if (!scope) throw ApiError.notFound("no active Thread");
    return scope;
  };

  app.get(base, async (req, reply) => {
    const scope = await scopeOf(req);
    const files = await ctx.attachments.list(scope.org_id, scope.chat_id);
    const current = new Set(Array.isArray(scope.attachment_ids) ? scope.attachment_ids : []);
    return reply.header("cache-control", "no-store").send({
      command_id: scope.command_id,
      upload_url: hostedFileUrl(hostedFilesOrigin, scope.command_id),
      files: files.map(({ id, filename, content_type, size_bytes }) => ({
        id, filename, content_type, size_bytes, current: current.has(id), download_url: hostedFileUrl(hostedFilesOrigin, id),
      })),
    });
  });

  app.get(base + "/helper", async (req, reply) => {
    await scopeOf(req);
    return reply.header("cache-control", "no-store")
      .header("x-content-type-options", "nosniff")
      .type("application/octet-stream")
      .send(createReadStream(new URL("../../../assets/guild-files", import.meta.url)));
  });

  app.get(base + "/:id", async (req, reply) => {
    const scope = await scopeOf(req);
    const row = await ctx.attachments.get(scope.org_id, parseUuidParam(req, "id"));
    if (row.chat_id !== scope.chat_id) throw ApiError.notFound("no such attachment");
    return reply.header("cache-control", "no-store")
      .header("x-content-type-options", "nosniff")
      .header("content-disposition", contentDisposition(row.filename, "attachment"))
      .type("application/octet-stream")
      .send(await ctx.objects.getStream(attachmentObjectKey(row.org_id, row.id, row.filename)));
  });

  app.post(base + "/:commandId", { bodyLimit: MAX_ATTACHMENT_BYTES }, async (req, reply) => {
    const scope = await scopeOf(req);
    if (parseUuidParam(req, "commandId") !== scope.command_id) throw ApiError.notFound("no active Turn");
    if (!Buffer.isBuffer(req.body) || req.headers["content-type"] !== "application/octet-stream") {
      throw ApiError.badRequest("an application/octet-stream body is required");
    }
    const row = await stageHostedAttachment(ctx, scope, queryParam(req, "filename") ?? "",
      queryParam(req, "content_type") ?? "application/octet-stream", req.body);
    return reply.header("cache-control", "no-store").send(sortedJson(row));
  });
}
