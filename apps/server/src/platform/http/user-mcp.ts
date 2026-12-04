// User-owned MCP server surface (session auth only — org API keys never
// mutate): CRUD for the caller's servers plus the probe. The probe connects
// with the stored (decrypted) headers and lists tools; a probe failure is a
// RESULT ({ok:false, error}), HTTP 200 — the same philosophy as
// integration_tools.ts, never an HTTP error.
//
// SSRF guard: URLs whose host is an IP literal in loopback/private/
// link-local ranges (127.0.0.0/8, 10/8, 172.16/12, 192.168/16, 169.254/16,
// ::1, fe80::/10) are rejected unless GUILD_MCP_ALLOW_PRIVATE=1. Only IP
// LITERALS are checked — DNS names are never resolved and never blocked
// (the compose deployment legitimately reaches `host.docker.internal`, a
// name, so the literal check passes it). Header values are encrypted at
// rest and leave the API only as masked previews; decrypted values flow to
// the MCP peer at call time only.

import { createHash, randomBytes } from "node:crypto";
import type { FastifyInstance, FastifyReply, FastifyRequest } from "fastify";
import type { UserMcpRow } from "../store/user-mcp.js";
import type { IdentityCtx } from "../route-contexts.js";
import { ApiError } from "../errors.js";
import { requireUser, parseUuidParam, requireJsonBody, sendJson } from "./error.js";
import { discoverMcpOAuth, oauthPost } from "../../integrations/mcp-oauth.js";
import { mcpConnect, type McpPeer } from "../../integrations/mcp.js";
import { validateUrl } from "../../integrations/mcp-url.js";
import { namespacedTool } from "../domain/mcp.js";
import type { JsonObject } from "../../integrations/shared.js";

/** Tool names Guild reserves for its own machinery — a user server's name
 *  must not collide with them (the callable tool name is <slug>_<tool>, but
 *  the bare name stays reserved to avoid ambiguity). */
const RESERVED_NAMES = new Set([
  "read",
  "write",
  "edit",
  "bash",
  "codemode",
  "read_skill",
  "search_skills",
  "push_skill",
  "tool_search",
]);

/** The server-name rule: identifier-safe slug, 1–64 chars. The chat runtime
 *  wires tools as <slug>_<tool>, so the name must stay slug-safe. */
export function validateName(name: string): void {
  if (!/^[a-z0-9][a-z0-9_-]{0,63}$/.test(name)) {
    throw ApiError.badRequest("name must match [a-z0-9][a-z0-9_-]{0,63}");
  }
  if (RESERVED_NAMES.has(name)) {
    throw ApiError.badRequest(`name ${name} is reserved`);
  }
  if (name.startsWith("int_")) {
    throw ApiError.badRequest("names starting with int_ are reserved");
  }
}

/** Validates the optional headers object: flat string→string map, header
 *  names non-empty, size bounded. */
export function validateHeaders(raw: unknown): Record<string, string> | undefined {
  if (raw === undefined || raw === null) return undefined;
  if (raw === null || typeof raw !== "object" || Array.isArray(raw)) {
    throw ApiError.badRequest("headers must be a JSON object of name → value");
  }
  const entries = Object.entries(raw as JsonObject);
  if (entries.length > 32) throw ApiError.badRequest("too many headers");
  const out: Record<string, string> = {};
  for (const [name, value] of entries) {
    if (name.trim() === "" || name.length > 128) throw ApiError.badRequest("invalid header name");
    if (typeof value !== "string") throw ApiError.badRequest("header values must be strings");
    if (value.length > 8192) throw ApiError.badRequest("header value too long");
    out[name] = value;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}

function discoveredName(url: string, used: ReadonlySet<string>, reportedName?: string): string {
  const slug = (value: string) =>
    value
      .toLowerCase()
      .replace(/[^a-z0-9_-]+/g, "-")
      .replace(/^[^a-z0-9]+|[-_]+$/g, "")
      .slice(0, 64);
  const base = slug(reportedName ?? "") || slug(new URL(url).hostname) || "mcp-server";
  const availableBase = RESERVED_NAMES.has(base) || base.startsWith("int_") ? `mcp-${base}`.slice(0, 64) : base;
  let name = availableBase;
  for (let index = 2; used.has(name); index++) {
    const suffix = `-${index}`;
    name = availableBase.slice(0, 64 - suffix.length) + suffix;
  }
  return name;
}

/** The live tool list of one stored server — the probe and the tools
 *  listing share this path (one code path, two routes). A connect or
 *  list failure is a result ({ok:false, error}), not a thrown error. */
export async function probeServer(server: {
  name?: string;
  usedNames?: ReadonlySet<string>;
  url: string;
  headers?: Record<string, string>;
  connect?: () => Promise<Pick<McpPeer, "serverName" | "listTools">>;
  oauth?: boolean;
}): Promise<
  | { ok: true; name: string; tools: { name: string; call_name: string; description: string }[] }
  | { ok: false; error: string }
> {
  try {
    if (server.oauth) await validateUrl(server.url);
    const peer = await (server.connect?.() ??
      mcpConnect(server.url, server.headers ?? {}, AbortSignal.timeout(20_000), server.oauth ? "error" : "follow"));
    const name = server.name ?? discoveredName(server.url, server.usedNames ?? new Set(), peer.serverName);
    const tools = await peer.listTools();
    return {
      ok: true,
      name,
      tools: tools.map((t) => ({
        name: t.name,
        call_name: namespacedTool(name, t.name),
        description: t.description,
      })),
    };
  } catch (error) {
    return { ok: false, error: (error as Error).message };
  }
}

async function connectOAuthProbe(auth: IdentityCtx, row: UserMcpRow) {
  await validateUrl(row.url);
  const signal = AbortSignal.timeout(20_000);
  const key = auth.masterKey();
  const headers = await auth.userMcp.connectionHeaders(row, key, oauthPost, signal);
  const inspect = async (credentials: Record<string, string>) => {
    const peer = await mcpConnect(row.url, credentials, signal, "error");
    const tools = await peer.listTools();
    return { serverName: peer.serverName, listTools: async () => tools };
  };
  try {
    return await inspect(headers);
  } catch (error) {
    if (!(error instanceof Error) || error.cause !== 401) throw error;
    const renewed = await auth.userMcp.connectionHeaders(row, key, oauthPost, signal, headers.Authorization);
    return inspect(renewed);
  }
}

async function connectionDraft(
  body: JsonObject,
): Promise<{ name?: string; url: string; headers?: Record<string, string> }> {
  const name = body["name"];
  if (name !== undefined && typeof name !== "string") throw ApiError.badRequest("name must be a string");
  if (name !== undefined) validateName(name);
  const url = body["url"];
  if (typeof url !== "string") throw ApiError.badRequest("missing url");
  await validateUrl(url);
  return { name, url, headers: validateHeaders(body["headers"]) };
}

export function registerUserMcpRoutes(app: FastifyInstance, auth: IdentityCtx): void {
  const callbackPath = "/api/v1/mcp/oauth/callback";

  app.post("/api/v1/mcp/oauth/start", async (req, reply) => {
    const user = await requireUser(auth, req);
    const { name, url } = await connectionDraft(requireJsonBody(req));
    const rows = await auth.userMcp.list(user.org_id, user.id);
    if (rows.some((row) => row.name === name)) {
      throw ApiError.conflict("name_taken", `a server named ${name} already exists`);
    }

    const signal = AbortSignal.timeout(20_000);
    try {
      const metadata = await discoverMcpOAuth(url, signal);
      if (!metadata) {
        sendJson(reply, { authorizationUrl: null });
        return reply;
      }
      if (!metadata.registrationEndpoint) {
        throw new Error("This MCP server requires a pre-registered OAuth client");
      }
      const callback = new URL(callbackPath, auth.config.apiUrl);
      if (callback.protocol !== "https:") throw new Error("The Guild OAuth callback must use HTTPS");
      const redirectUri = callback.href;
      const client = await oauthPost(
        metadata.registrationEndpoint,
        {
          client_name: "Guild",
          redirect_uris: [redirectUri],
          grant_types: ["authorization_code", "refresh_token"],
          response_types: ["code"],
          token_endpoint_auth_method: "none",
        },
        signal,
      );
      const clientId = client["client_id"];
      if (typeof clientId !== "string" || !clientId) throw new Error("OAuth registration did not return a client ID");
      if (client["token_endpoint_auth_method"] !== undefined && client["token_endpoint_auth_method"] !== "none") {
        throw new Error("MCP OAuth server did not register a public client");
      }
      const state = randomBytes(32).toString("base64url");
      const verifier = randomBytes(32).toString("base64url");
      const challenge = createHash("sha256").update(verifier).digest("base64url");
      const authorizationUrl = new URL(metadata.authorizationEndpoint);
      for (const [key, value] of Object.entries({
        response_type: "code",
        client_id: clientId,
        redirect_uri: redirectUri,
        state,
        code_challenge: challenge,
        code_challenge_method: "S256",
        resource: metadata.resource,
      }))
        authorizationUrl.searchParams.set(key, value);
      if (metadata.scope) authorizationUrl.searchParams.set("scope", metadata.scope);

      await auth.userMcp.beginOAuth(
        user.org_id,
        user.id,
        state,
        {
          name,
          url,
          redirectUri,
          verifier,
          issuer: metadata.issuer,
          client: {
            clientId,
            tokenEndpoint: metadata.tokenEndpoint,
            resource: metadata.resource,
            accessToken: "",
            expiresAt: null,
          },
        },
        auth.masterKey(),
      );
      sendJson(reply, { authorizationUrl: authorizationUrl.href });
      return reply;
    } catch (error) {
      throw ApiError.badRequest(error instanceof Error ? error.message : "MCP OAuth discovery failed");
    }
  });

  app.get<{ Querystring: { state?: string; code?: string; error?: string; iss?: string } }>(
    callbackPath,
    async (req, reply) => {
      reply.header("Cache-Control", "no-store").header("Referrer-Policy", "no-referrer");
      const { state, code, error, iss } = req.query;
      if (typeof state !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(state)) {
        return reply.code(400).type("text/plain").send("Invalid MCP authorization request.");
      }
      try {
        const pending = await auth.userMcp.consumeOAuth(state, auth.masterKey());
        if (!pending || typeof code !== "string" || error || (iss !== undefined && iss !== pending.draft.issuer)) {
          return reply
            .code(400)
            .type("text/plain")
            .send("MCP authorization was declined, expired, or invalid. Start again in Guild.");
        }
        const { orgId, userId, draft } = pending;
        const completion = randomBytes(16).toString("base64url");
        await auth.userMcp.beginOAuth(orgId, userId, completion, { ...draft, code }, auth.masterKey());
        return reply
          .type("text/plain")
          .send(`Paste this one-time code into Guild to connect your MCP server:\n\n${completion}`);
      } catch {
        return reply
          .code(400)
          .type("text/plain")
          .send("MCP authorization could not be completed. Start again in Guild.");
      }
    },
  );

  app.post("/api/v1/mcp/oauth/complete", async (req, reply) => {
    const user = await requireUser(auth, req);
    const { completion } = requireJsonBody(req);
    if (typeof completion !== "string" || !/^[A-Za-z0-9_-]{22}$/.test(completion)) {
      throw ApiError.badRequest("Enter the one-time code from your browser");
    }
    const { org_id: orgId, id: userId } = user;
    const key = auth.masterKey();
    try {
      const draft = await auth.userMcp.exchangeOAuthCompletion(completion, orgId, userId, key, oauthPost);
      if (!draft) throw new Error("This authorization code expired or was already used");
      const existing = await auth.userMcp.list(orgId, userId);
      const probe = await probeServer({
        name: draft.name,
        usedNames: new Set(existing.map((row) => row.name)),
        url: draft.url,
        headers: { Authorization: `Bearer ${draft.client.accessToken}` },
        oauth: true,
      });
      if (!probe.ok) throw new Error(probe.error);
      const row = await auth.userMcp.saveOAuthCompletion(completion, orgId, userId, probe.name, key);
      if (!row) throw new Error("This authorization code expired or was already used");
      sendJson(reply, { server: serverView(auth, row), probe });
    } catch (error) {
      throw ApiError.badRequest(error instanceof Error ? error.message : "MCP authorization could not be completed");
    }
    return reply;
  });

  app.post("/api/v1/mcp/probe", async (req, reply) => {
    await requireUser(auth, req);
    sendJson(reply, await probeServer(await connectionDraft(requireJsonBody(req))));
    return reply;
  });
  // `GET /api/v1/mcp/servers` — the caller's servers (masked headers).
  app.get("/api/v1/mcp/servers", async (req, reply) => {
    const user = await requireUser(auth, req);
    const rows = await auth.userMcp.list(user.org_id, user.id);
    sendJson(reply, {
      servers: rows.map((r) => ({
        id: r.id,
        name: r.name,
        url: r.url,
        enabled: r.enabled,
        oauth: r.oauth_enc !== null,
        created_at: r.created_at,
        updated_at: r.updated_at,
        headers: auth.userMcp.previews(r.headers_enc, auth.masterKey()),
      })),
    });
    return reply;
  });

  // `POST /api/v1/mcp/servers` — create {name, url, headers?, enabled?}.
  app.post("/api/v1/mcp/servers", async (req, reply) => {
    const user = await requireUser(auth, req);
    const body = requireJsonBody(req);
    const { name: providedName, url, headers } = await connectionDraft(body);
    const enabled = body["enabled"] === undefined ? true : body["enabled"] === true;
    const existing = await auth.userMcp.list(user.org_id, user.id);
    if (existing.some((r) => r.name === providedName)) {
      throw ApiError.conflict("name_taken", `a server named ${providedName} already exists`);
    }
    const usedNames = new Set(existing.map((row) => row.name));
    const probe = providedName === undefined ? await probeServer({ url, headers, usedNames }) : undefined;
    const name = providedName ?? (probe?.ok ? probe.name : discoveredName(url, usedNames));
    const row = await auth.userMcp.create(user.org_id, user.id, name, url, headers, enabled, auth.masterKey());
    sendJson(reply, { server: serverView(auth, row), probe });
    return reply;
  });

  // `PATCH /api/v1/mcp/servers/:id` — any subset of name/url/headers/enabled.
  app.patch("/api/v1/mcp/servers/:id", async (req, reply) => {
    const user = await requireUser(auth, req);
    const id = parseUuidParam(req, "id");
    const body = requireJsonBody(req);
    const patch: { name?: string; url?: string; headers?: Record<string, string>; enabled?: boolean } = {};
    if (body["name"] !== undefined) {
      if (typeof body["name"] !== "string") throw ApiError.badRequest("name must be a string");
      validateName(body["name"]);
      patch.name = body["name"];
    }
    if (body["url"] !== undefined) {
      if (typeof body["url"] !== "string") throw ApiError.badRequest("url must be a string");
      await validateUrl(body["url"]);
      patch.url = body["url"];
    }
    if (body["headers"] !== undefined) patch.headers = validateHeaders(body["headers"]);
    if (body["enabled"] !== undefined) {
      if (typeof body["enabled"] !== "boolean") throw ApiError.badRequest("enabled must be a boolean");
      patch.enabled = body["enabled"];
    }
    if (patch.name !== undefined) {
      const rows = await auth.userMcp.list(user.org_id, user.id);
      if (rows.some((r) => r.id !== id && r.name === patch.name)) {
        throw ApiError.conflict("name_taken", `a server named ${patch.name} already exists`);
      }
    }
    const row = await auth.userMcp.update(user.org_id, user.id, id, patch, auth.masterKey());
    if (row === null) throw ApiError.notFound("no such server");
    sendJson(reply, { server: serverView(auth, row) });
    return reply;
  });

  // `DELETE /api/v1/mcp/servers/:id`.
  app.delete("/api/v1/mcp/servers/:id", async (req, reply) => {
    const user = await requireUser(auth, req);
    const id = parseUuidParam(req, "id");
    const gone = await auth.userMcp.delete(user.org_id, user.id, id);
    if (!gone) throw ApiError.notFound("no such server");
    sendJson(reply, { ok: true });
    return reply;
  });

  const probeSavedServer = async (req: FastifyRequest, reply: FastifyReply) => {
    const user = await requireUser(auth, req);
    const id = parseUuidParam(req, "id");
    const row = await auth.userMcp.get(user.org_id, user.id, id);
    if (row === null) throw ApiError.notFound("no such server");
    const connection =
      row.oauth_enc === null
        ? { headers: auth.userMcp.resolveHeaders(row.headers_enc, auth.masterKey()) }
        : { connect: () => connectOAuthProbe(auth, row) };
    sendJson(reply, await probeServer({ name: row.name, url: row.url, ...connection }));
    return reply;
  };

  app.post("/api/v1/mcp/servers/:id/probe", probeSavedServer);
  app.get("/api/v1/mcp/servers/:id/tools", probeSavedServer);
}

/** The masked API view of one row (header names + previews, no values). */
function serverView(
  auth: IdentityCtx,
  row: {
    id: string;
    name: string;
    url: string;
    enabled: boolean;
    headers_enc: Buffer | null;
    oauth_enc: Buffer | null;
    created_at: string;
    updated_at: string;
  },
): JsonObject {
  return {
    id: row.id,
    name: row.name,
    url: row.url,
    enabled: row.enabled,
    oauth: row.oauth_enc !== null,
    created_at: row.created_at,
    updated_at: row.updated_at,
    headers: auth.userMcp.previews(row.headers_enc, auth.masterKey()),
  };
}
