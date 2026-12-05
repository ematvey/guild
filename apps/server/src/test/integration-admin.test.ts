// Integration admin: the script-facing integration tool API, the admin
// integration save path (config validation, secret merge, connection tests
// against local fake connector/MCP servers), the tools listing, and the
// /api/v1/me/approval policy surface — against a disposable database. The
// wire shapes are pinned by the fixed capture in
// platform/fixtures/integration-admin-capture.json.

import {
  createServer,
  type Server,
  type IncomingMessage,
  type ServerResponse,
} from "node:http";
import type { AddressInfo } from "node:net";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import path from "node:path";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import type { InjectPayload } from "light-my-request";
import {
  createObjectStoreStack,
  packBundle,
  type ObjectStoreStack,
} from "./support/object-store-stack.js";
import { AppStore } from "../platform/store/apps.js";
import { APP_CSP, APP_BRIDGE } from "../platform/http/apps.js";
import { parseAppFunctions } from "../platform/domain/app-functions.js";

const PASSWORD = "hunter227";
const CAPTURE = JSON.parse(
  readFileSync(
    path.join(
      process.cwd(),
      "src/test/platform/fixtures/integration-admin-capture.json",
    ),
    "utf8",
  ),
) as Record<string, { status: number; body: string }>;

interface Env {
  env: ObjectStoreStack;
  adminToken: string;
  memberToken: string;
  memberEmail: string;
  orgId: string;
}

let e: Env;
let connectorServer: Server;
let connectorHits: string[] = [];
let mcpServer: Server;
/** The headers of the fake MCP server's last request. */
let mcpLastHeaders: Record<string, unknown> = {};

beforeAll(async () => {
  const env = await createObjectStoreStack("error", {}, "m7");
  const orgId = crypto.randomUUID();
  const adminId = crypto.randomUUID();
  const memberId = crypto.randomUUID();
  const suffix = crypto.randomUUID().slice(0, 8);
  const adminEmail = `m7-admin-${suffix}@example.test`;
  const memberEmail = `m7-member-${suffix}@example.test`;
  const { hashPassword } = await import("../platform/crypto.js");
  const hash = await hashPassword(PASSWORD);
  await env.db.query("INSERT INTO orgs (id, name) VALUES ($1, 'm7 test org')", [
    orgId,
  ]);
  await env.db.query(
    "INSERT INTO users (id, org_id, email, password_hash, role, identity_type) VALUES " +
      "($1, $2, $3, $4, 'admin', 'managed'), ($5, $2, $6, $4, 'member', 'managed')",
    [adminId, orgId, adminEmail, hash, memberId, memberEmail],
  );
  const login = async (email: string): Promise<string> => {
    const res = await env.app.inject({
      method: "POST",
      url: "/api/v1/auth/login",
      headers: { "content-type": "application/json" },
      payload: { email, password: PASSWORD },
    });
    if (res.statusCode !== 200) throw new Error(`login failed: ${res.body}`);
    return (JSON.parse(res.body) as { token: string }).token;
  };
  e = {
    env,
    adminToken: await login(adminEmail),
    memberToken: await login(memberEmail),
    memberEmail,
    orgId,
  };

  // Local fake connector backend: tests point connector configs at it.
  connectorServer = createServer(
    (req: IncomingMessage, res: ServerResponse) => {
      connectorHits.push(req.url ?? "");
      if ((req.url ?? "").includes("unauthorized")) {
        res.writeHead(401, { "content-type": "application/json" });
        res.end("{}");
        return;
      }
      res.writeHead(200, { "content-type": "application/json" });
      res.end('{"ok": true}');
    },
  );
  await new Promise<void>((resolve) =>
    connectorServer.listen(0, "127.0.0.1", resolve),
  );

  // Minimal fake MCP server (streamable HTTP): initialize + tools/list.
  mcpServer = createServer((req: IncomingMessage, res: ServerResponse) => {
    if (req.method !== "POST") {
      res.writeHead(req.method === "DELETE" ? 200 : 405);
      res.end();
      return;
    }
    mcpLastHeaders = req.headers;
    // The /auth-mcp path stands in for a third-party server: it wants a
    // bearer token in Authorization.
    if (
      (req.url ?? "").startsWith("/auth-mcp") &&
      req.headers["authorization"] !== "Bearer s3cret"
    ) {
      res.writeHead(401);
      res.end();
      return;
    }
    if (req.url === "/langfuse-tools" && req.headers["x-langfuse-mcp-caller"] !== "fixture-token") {
      res.writeHead(401);
      res.end();
      return;
    }
    if (req.url === "/search-tools" && req.headers["x-searxng-mcp-caller"] !== "search-fixture-token") {
      res.writeHead(401);
      res.end();
      return;
    }
    let body = "";
    req.on("data", (c: Buffer) => (body += c));
    req.on("end", () => {
      const msg = JSON.parse(body) as {
        id?: number;
        method: string;
        params?: { arguments?: { text?: string; query?: string; count?: number } };
      };
      if (msg.method === "initialize") {
        res.writeHead(200, {
          "content-type": "application/json",
          "mcp-session-id": "sess-1",
        });
        res.end(
          JSON.stringify({
            jsonrpc: "2.0",
            id: msg.id,
            result: {
              protocolVersion: "2025-06-18",
              capabilities: {},
              serverInfo: { name: "fake", version: "1" },
            },
          }),
        );
        return;
      }
      if (msg.method === "notifications/initialized") {
        res.writeHead(202);
        res.end();
        return;
      }
      if (msg.method === "tools/call" && req.url === "/search-tools") {
        const args = msg.params?.arguments ?? {};
        const sources = [
          { title: "First result", url: "https://example.com/a", snippet: "snippet a" },
          { title: "Second result", url: "https://example.com/b", snippet: "snippet b" },
        ];
        const returned = sources.slice(0, args.count ?? sources.length);
        const structuredContent = {
          content: returned.map((hit, index) => `${index + 1}. ${hit.title}\n${hit.url}\n${hit.snippet}\n\n`).join(""),
          meta: { card: "web", kind: "search", sources: returned, truncated: returned.length < sources.length },
        };
        const error = args.query === undefined ? "query is required"
          : args.query === "unreachable" || args.query === "journaled" ? "Upstream HTTP 503" : undefined;
        const result = error
          ? { isError: true, content: [{ type: "text", text: error }] }
          : { content: [{ type: "text", text: JSON.stringify(structuredContent) }], structuredContent };
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result }));
        return;
      }
      if (msg.method === "tools/call") {
        const args =
          (msg as { params?: { arguments?: { text?: string } } }).params
            ?.arguments ?? {};
        res.writeHead(200, { "content-type": "application/json" });
        res.end(
          JSON.stringify({
            jsonrpc: "2.0",
            id: msg.id,
            result: {
              content: [{ type: "text", text: req.url === "/identity-tools" ? req.headers["x-guild-acting-as"] : `echo:${args.text ?? ""}` }],
              isError: false,
            },
          }),
        );
        return;
      }
      if (msg.method === "tools/list") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(
          JSON.stringify({
            jsonrpc: "2.0",
            id: msg.id,
            result: {
              tools: req.url === "/github-tools" ? [
                { name: "get_file", description: "Read a file", inputSchema: { type: "object" } },
                { name: "create_issue", description: "Create an issue", inputSchema: { type: "object" } },
              ] : req.url === "/search-tools" ? [{
                name: "web_search",
                description: "Search the public web",
                inputSchema: { type: "object", properties: { query: { type: "string" } }, required: ["query"] },
              }] : req.url === "/langfuse-tools" ? [
                { name: "listObservations", description: "List observations", inputSchema: { type: "object" } },
                { name: "getObservation", description: "Read an observation", inputSchema: { type: "object" } },
              ] : [
                {
                  name: req.url === "/prefixed-tool" ? "test-mcp-m7b_echo" : "echo",
                  description: "Echo the input.",
                  inputSchema: {
                    type: "object",
                    properties: { text: { type: "string" } },
                  },
                  annotations: { readOnlyHint: true },
                },
                {
                  name: "write_thing",
                  description: "Write something.",
                  inputSchema: { type: "object" },
                },
              ],
            },
          }),
        );
        return;
      }
      res.writeHead(400);
      res.end("{}");
    });
  });
  await new Promise<void>((resolve) =>
    mcpServer.listen(0, "127.0.0.1", resolve),
  );
}, 120_000);

afterAll(async () => {
  await e?.env.cleanup();
  await new Promise<void>((resolve) => connectorServer.close(() => resolve()));
  await new Promise<void>((resolve) => mcpServer.close(() => resolve()));
}, 60_000);

function connectorBase(): string {
  return `http://127.0.0.1:${(connectorServer.address() as AddressInfo).port}`;
}

function mcpUrl(): string {
  return `http://127.0.0.1:${(mcpServer.address() as AddressInfo).port}/mcp`;
}

async function call(
  method: "GET" | "POST" | "PUT" | "PATCH" | "DELETE",
  url: string,
  token?: string,
  payload?: unknown,
  extraHeaders: Record<string, string> = {},
): Promise<{
  statusCode: number;
  body: string;
  headers: Record<string, unknown>;
}> {
  const res = await e.env.app.inject({
    method,
    url,
    headers: {
      ...(token ? { authorization: `Bearer ${token}` } : {}),
      ...(payload !== undefined ? { "content-type": "application/json" } : {}),
      ...extraHeaders,
    },
    ...(payload !== undefined ? { payload: payload as InjectPayload } : {}),
  });
  return { statusCode: res.statusCode, body: res.body, headers: res.headers };
}

/** Seeds (or replaces) one integration row + optional secrets; returns the
 *  row id. The row's audience is every member at read, which is what
 *  existing Integrations migrated to; a test of the audience narrows it. */
async function seedIntegration(
  name: string,
  config: unknown,
  enabled: boolean,
  secrets: Record<string, string> = {},
  kind = name,
): Promise<string> {
  const res = await e.env.db.query(
    "INSERT INTO integrations (org_id, name, kind, config, enabled, audience) VALUES ($1, $2, $5, $3, $4, 'org') " +
      "ON CONFLICT (org_id, name) DO UPDATE SET config = EXCLUDED.config, enabled = EXCLUDED.enabled " +
      "RETURNING id",
    [e.orgId, name, JSON.stringify(config ?? {}), enabled, kind],
  );
  const id = res.rows[0]!.id as string;
  const { masterKeyBytes, encryptSecret } =
    await import("../platform/crypto.js");
  const master = masterKeyBytes(e.env.config.masterKeyHex);
  for (const [secretName, value] of Object.entries(secrets)) {
    await e.env.db.query(
      "INSERT INTO integration_secrets (org_id, integration, name, secret_enc) VALUES ($1, $2, $3, $4) " +
        "ON CONFLICT (org_id, integration, name) DO UPDATE SET secret_enc = EXCLUDED.secret_enc",
      [e.orgId, name, secretName, encryptSecret(master, value)],
    );
  }
  return id;
}

const searchSecrets = { caller_token: "search-fixture-token" };
function searchConfig() {
  return {
    mcp: {
      url: new URL("/search-tools", mcpUrl()).href,
      headers: { "X-SearXNG-MCP-Caller": "{caller_token}" },
      envelope: false,
    },
  };
}

/** Opens an installed Integration to every member at read: a new one is
 *  for admins only. */
async function openToMembers(name: string): Promise<void> {
  await e.env.db.query(
    "UPDATE integrations SET audience = 'org' WHERE org_id = $1 AND name = $2",
    [e.orgId, name],
  );
}

/** Publishes + approves a v2 MCP plugin in the registry, then installs it
 *  (the install creates the integration row + a disabled routine). */
async function installMcpPlugin(
  slug: string,
  url: string,
  authKind: "org_secret" | "org_secret_impersonated" = "org_secret",
): Promise<void> {
  const manifest = {
    kind: "integration",
    slug,
    version: "1.0.0",
    description: `Test MCP plugin ${slug}`,
    mcp: { url },
    auth: {
      kind: authKind,
      secret_names: ["api_key"],
      identity_key: "email",
    },
    tools: { classes: { echo: "read", write_thing: "write" } },
  };
  const bundle = await packBundle({
    "manifest.json": JSON.stringify(manifest),
  });
  const pub = await call(
    "POST",
    `/api/v1/registry/integration?slug=${slug}&version=1.0.0`,
    e.adminToken,
    bundle,
    {
      "content-type": "application/octet-stream",
    },
  );
  if (pub.statusCode !== 200)
    throw new Error(`registry publish failed: ${pub.body}`);
  const approve = await call(
    "POST",
    `/api/v1/registry/integration/${slug}/review`,
    e.adminToken,
    {
      status: "approved",
      reviewed_version: "1.0.0",
      reviewed_bundle_sha256: createHash("sha256").update(bundle).digest("hex"),
    },
  );
  if (approve.statusCode !== 200)
    throw new Error(`registry review failed: ${approve.body}`);
  const install = await call(
    "POST",
    `/api/v1/registry/integration/${slug}/install`,
    e.memberToken,
    {},
  );
  if (install.statusCode !== 200)
    throw new Error(`registry install failed: ${install.body}`);
}

// ---------- script-facing integration tool API ----------

describe("script API auth", () => {
  it("401 without a bearer token, in the Rust envelope", async () => {
    const res = await call("GET", "/api/v1/integrations");
    expect(res.statusCode).toBe(401);
    expect(JSON.parse(res.body)).toEqual(
      JSON.parse(CAPTURE.execute_unauthenticated.body),
    );
  });

  it("401 with an unknown token", async () => {
    const res = await call("GET", "/api/v1/integrations", "nope");
    expect(res.statusCode).toBe(401);
    expect(JSON.parse(res.body).error.message).toBe("invalid credentials");
  });

  it("an org API key authenticates (the key's owner is the acting principal)", async () => {
    const mint = await call("POST", "/api/v1/api-keys", e.memberToken, {
      name: "scripts",
    });
    expect(mint.statusCode).toBe(200);
    const { plaintext } = JSON.parse(mint.body) as { plaintext: string };
    const res = await call("GET", "/api/v1/integrations", plaintext);
    expect(res.statusCode).toBe(200);
    expect(JSON.parse(res.body).items).toEqual([]);
  });
});

describe("GET /api/v1/integrations + /{slug}/tools", () => {
  beforeAll(async () => {
    await seedIntegration("searxng", searchConfig(), true, searchSecrets);
  });

  it("lists enabled plugins policy-filtered to a count — byte-identical to the Rust capture", async () => {
    const res = await call("GET", "/api/v1/integrations", e.adminToken);
    expect(res.statusCode).toBe(200);
    expect(JSON.parse(res.body)).toEqual({
      items: [
        {
          description: "Web search through a SearxNG instance",
          slug: "searxng",
          tool_count: 1,
        },
      ],
    });
  });

  it("lists the policy-filtered tool catalog with schemas and classes — a trait tool carries the selected provider’s prefix", async () => {
    const res = await call(
      "GET",
      "/api/v1/integrations/searxng/tools",
      e.adminToken,
    );
    expect(res.statusCode).toBe(200);
    const body = JSON.parse(res.body) as {
      tools: {
        name: string;
        class: string;
        description: string;
        parameters: unknown;
      }[];
    };
    expect(body.tools).toHaveLength(1);
    expect(body.tools[0]).toMatchObject({ name: "searxng_web_search", class: "read" });
    expect(body.tools[0].description).toContain("Search the public web");
    expect(body.tools[0].parameters).toMatchObject({ required: ["query"] });
  });

  it("404 for an unknown slug, exactly like Rust", async () => {
    const res = await call(
      "GET",
      "/api/v1/integrations/nope/tools",
      e.adminToken,
    );
    expect(res.statusCode).toBe(404);
    expect(JSON.parse(res.body)).toEqual(
      JSON.parse(CAPTURE.list_tools_unknown.body),
    );
  });

  it("discovers GitHub MCP tools and limits Members to reads", async () => {
    await seedIntegration("github", { mcp: { url: new URL("/github-tools", mcpUrl()).href } }, true, {
      token: "gh-token",
      caller_token: "caller-token",
    });
    const url = "/api/v1/integrations/github/tools";
    const admin = await call("GET", url, e.adminToken);
    const member = await call("GET", url, e.memberToken);
    expect(JSON.parse(admin.body).tools.map((tool: { name: string }) => tool.name).sort())
      .toEqual(["github_create_issue", "github_get_file"]);
    expect(JSON.parse(member.body).tools.map((tool: { name: string }) => tool.name))
      .toEqual(["github_get_file"]);
  });

  it("per-tool curation hides a disabled tool from the catalog", async () => {
    await seedIntegration(
      "gitlab",
      {
        base_url: connectorBase(),
        tools: { list_mrs: { enabled: false, approval: "default" } },
      },
      true,
      { token: "gl-token" },
    );
    const member = await call(
      "GET",
      "/api/v1/integrations/gitlab/tools",
      e.memberToken,
    );
    const names = JSON.parse(member.body).tools.map(
      (t: { name: string }) => t.name,
    );
    expect(names).not.toContain("gitlab_list_mrs");
  });
});

describe("POST /api/v1/integrations/{slug}/tools/{tool} (execute)", () => {
  beforeAll(async () => {
    await seedIntegration("searxng", searchConfig(), true, searchSecrets);
  });

  it("an upstream tool failure is a result (200, ok:false), never an HTTP error", async () => {
    const res = await call(
      "POST",
      "/api/v1/integrations/searxng/tools/web_search",
      e.adminToken,
      { query: "unreachable" },
    );
    expect(res.statusCode).toBe(200);
    const parsed = JSON.parse(res.body) as { ok: boolean; error: string };
    expect(parsed.ok).toBe(false);
    expect(parsed.error).toContain("Upstream HTTP 503");
    expect(Object.keys(parsed).sort()).toEqual(["error", "ok"]);
  });

  it("executes a connector tool through the runtime against the fake backend (real dispatch)", async () => {
    // Row names are the connector slugs (org-unique): the live-backend test
    // re-points the searxng row at the fake server.
    await seedIntegration("searxng", searchConfig(), true, searchSecrets);
    const res = await call(
      "POST",
      "/api/v1/integrations/searxng/tools/web_search",
      e.adminToken,
      {
        query: "guild",
        count: 1,
      },
    );
    expect(res.statusCode).toBe(200);
    const parsed = JSON.parse(res.body) as {
      ok: boolean;
      content: string;
      meta: Record<string, unknown> | null;
    };
    expect(parsed.ok).toBe(true);
    expect(parsed.content).toContain("1. First result");
    expect(parsed.content).not.toContain("Second result");
    expect(parsed.meta).toMatchObject({
      card: "web",
      kind: "search",
      truncated: true,
    });
    const audit = await e.env.db.query(
      "SELECT payload FROM events WHERE kind = 'integration.tool_called' AND payload->>'slug' = 'searxng' ORDER BY created_at DESC LIMIT 1",
    );
    expect((audit.rows[0]!.payload as Record<string, unknown>)["ok"]).toBe(
      true,
    );
  });

  it("404 shapes for unknown integration and unknown tool, exactly like Rust", async () => {
    const unknownIntegration = await call(
      "POST",
      "/api/v1/integrations/nope/tools/x",
      e.adminToken,
      {},
    );
    expect(JSON.parse(unknownIntegration.body)).toEqual(
      JSON.parse(CAPTURE.execute_wrong_integration.body),
    );
    const unknownTool = await call(
      "POST",
      "/api/v1/integrations/searxng/tools/nope",
      e.adminToken,
      {},
    );
    expect(JSON.parse(unknownTool.body)).toEqual(
      JSON.parse(CAPTURE.execute_wrong_tool.body),
    );
  });

  it("400 for a non-object body, exactly like Rust", async () => {
    const res = await call(
      "POST",
      "/api/v1/integrations/searxng/tools/web_search",
      e.adminToken,
      '"not-json-object"',
    );
    expect(res.statusCode).toBe(400);
    expect(JSON.parse(res.body)).toEqual(
      JSON.parse(CAPTURE.execute_bad_body.body),
    );
  });

  it("an empty body is an empty arguments object (validation passes; the runtime boundary still fails clean)", async () => {
    const res = await call(
      "POST",
      "/api/v1/integrations/searxng/tools/web_search",
      e.adminToken,
    );
    expect(res.statusCode).toBe(200);
    expect(JSON.parse(res.body).ok).toBe(false);
  });

  it("a tool curated to always_ask is refused (the script API is non-interactive)", async () => {
    await seedIntegration(
      "slack",
      {
        mcp: { url: mcpUrl(), envelope: false },
        tools: { echo: { enabled: true, approval: "always_ask" } },
      },
      true,
      { caller_token: "fixture-key" },
    );
    const res = await call(
      "POST",
      "/api/v1/integrations/slack/tools/echo",
      e.adminToken,
      {
        text: "hi",
      },
    );
    expect(res.statusCode).toBe(403);
    expect(JSON.parse(res.body)).toEqual({
      error: {
        code: "forbidden",
        message:
          "this tool needs an approval and cannot be called from a script",
      },
    });
  });

  it("blocks GitHub issue creation for Members and accepts raw read tool names", async () => {
    await seedIntegration("github", { mcp: { url: new URL("/github-tools", mcpUrl()).href } }, true, {
      token: "gh-token",
      caller_token: "caller-token",
    });
    const denied = await call("POST", "/api/v1/integrations/github/tools/create_issue", e.memberToken, {});
    expect(denied.statusCode).toBe(403);
    const allowed = await call("POST", "/api/v1/integrations/github/tools/get_file", e.adminToken, { text: "file" });
    expect(allowed.statusCode).toBe(200);
    expect(JSON.parse(allowed.body)).toMatchObject({ ok: true, content: "echo:file" });
  });

  it("sends the authenticated Member identity to an impersonating MCP integration", async () => {
    const url = new URL("/identity-tools", mcpUrl()).href;
    await installMcpPlugin("identity-tools", url, "org_secret_impersonated");
    await seedIntegration("identity-tools", { mcp: { url } }, true, { api_key: "fixture-key" });
    await openToMembers("identity-tools");
    const res = await call("POST", "/api/v1/integrations/identity-tools/tools/echo", e.memberToken, {});
    expect(res.statusCode).toBe(200);
    expect(JSON.parse(res.body)).toMatchObject({ ok: true, content: e.memberEmail });
  });

  it("journales the audit event (integration.tool_called, via=script)", async () => {
    await seedIntegration(
      "searxng",
      searchConfig(),
      true,
      searchSecrets,
    );
    await call(
      "POST",
      "/api/v1/integrations/searxng/tools/web_search",
      e.adminToken,
      { query: "journaled" },
    );
    const res = await e.env.db.query(
      "SELECT payload FROM events WHERE kind = 'integration.tool_called' AND payload->>'slug' = 'searxng' ORDER BY created_at DESC LIMIT 1",
    );
    const payload = res.rows[0]!.payload as Record<string, unknown>;
    expect(payload["via"]).toBe("script");
    expect(payload["ok"]).toBe(false);
    expect(payload["caller"]).toBeTypeOf("string");
    expect(payload["call_id"]).toBeTypeOf("string");
  });
});

// ---------- admin integration CRUD (save path + tools listing) ----------

describe("admin integration save path", () => {
  it("a HubSpot create-stub registers the row disabled with its MCP settings", async () => {
    const res = await call("POST", "/api/v1/admin/integrations", e.adminToken, {
      name: "hubspot",
    });
    expect(res.statusCode).toBe(200);
    const parsed = JSON.parse(res.body) as Record<string, unknown>;
    expect(parsed["enabled"]).toBe(false);
    expect(parsed["config"]).toMatchObject({
      mcp: { url: "https://api.hubapi.com/guild-mcp", envelope: false },
      auth: { secret_names: ["caller_token", "token"] },
    });
    expect(typeof parsed["id"]).toBe("string");
  });

  it("a duplicate create is a 409 already_configured; an unknown kind is a 404", async () => {
    const dup = await call("POST", "/api/v1/admin/integrations", e.adminToken, {
      name: "hubspot",
    });
    expect(dup.statusCode).toBe(409);
    expect(JSON.parse(dup.body).error.code).toBe("already_configured");
    const unknown = await call(
      "POST",
      "/api/v1/admin/integrations",
      e.adminToken,
      { name: "not_a_connector" },
    );
    expect(unknown.statusCode).toBe(404);
    expect(JSON.parse(unknown.body).error.message).toBe(
      "unknown integration not_a_connector",
    );
  });

  it("a valid save with connection test persists config + secrets (test passed against the fake backend)", async () => {
    await seedIntegration("gitlab", {}, false);
    const rows = JSON.parse(
      (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
    ) as {
      items: { id: string; name: string }[];
    };
    const id = rows.items.find((r) => r.name === "gitlab")!.id;
    connectorHits = [];
    const res = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}`,
      e.adminToken,
      {
        config: { base_url: connectorBase() },
        enabled: true,
        secrets: { token: "tok-1" },
      },
    );
    expect(res.statusCode).toBe(200);
    expect(JSON.parse(res.body)).toMatchObject({ ok: true, name: "gitlab" });
    expect(connectorHits.some((h) => h.startsWith("/api/v4/user"))).toBe(true);
    const row = (
      await e.env.db.query(
        "SELECT enabled, config FROM integrations WHERE id = $1",
        [id],
      )
    ).rows[0]!;
    expect(row.enabled).toBe(true);
    expect(row.config.base_url).toBe(connectorBase());
    const secretRow = (
      await e.env.db.query(
        "SELECT secret_enc, masked FROM integration_secrets WHERE org_id = $1 AND integration = 'gitlab'",
        [e.orgId],
      )
    ).rows[0]!;
    expect(secretRow.secret_enc).not.toContain("tok-1");
    expect(secretRow.masked).toBe("•".repeat(5));
  });

  it("a failing connection test is a 400 and nothing is persisted (a broken connection is never stored)", async () => {
    await seedIntegration(
      "github",
      { mcp: { url: new URL("/auth-mcp", mcpUrl()).href } },
      false,
      { token: "old", caller_token: "caller-token" },
    );
    const rows = JSON.parse(
      (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
    ) as {
      items: { id: string; name: string }[];
    };
    const id = rows.items.find((r) => r.name === "github")!.id;
    const res = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}`,
      e.adminToken,
      {
        enabled: true,
        secrets: { token: "new" },
      },
    );
    expect(res.statusCode).toBe(400);
    expect(JSON.parse(res.body).error.message).toContain("401");
    const row = (
      await e.env.db.query("SELECT enabled FROM integrations WHERE id = $1", [
        id,
      ])
    ).rows[0]!;
    expect(row.enabled).toBe(false); // the enable did not persist
    const secret = (
      await e.env.db.query(
        "SELECT secret_enc FROM integration_secrets WHERE org_id = $1 AND integration = 'github' AND name = 'token'",
        [e.orgId],
      )
    ).rows[0]!;
    const { masterKeyBytes, decryptSecret } =
      await import("../platform/crypto.js");
    expect(
      decryptSecret(
        masterKeyBytes(e.env.config.masterKeyHex),
        secret.secret_enc,
      ),
    ).toBe("old"); // the new value was not written
  });

  it("enabling without the declared secrets is a 409 missing_secrets", async () => {
    await seedIntegration("hubspot", { mcp: { url: "https://api.hubapi.com/guild-mcp" } }, false);
    const rows = JSON.parse(
      (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
    ) as {
      items: { id: string; name: string }[];
    };
    const id = rows.items.find((r) => r.name === "hubspot")!.id;
    const res = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}`,
      e.adminToken,
      { enabled: true },
    );
    expect(res.statusCode).toBe(409);
    expect(JSON.parse(res.body).error.code).toBe("missing_secrets");
  });

  it("refuses enabling a PostHog MCP row without a configured URL", async () => {
    const id = await seedIntegration("posthog", {}, false);
    const res = await call("PUT", `/api/v1/admin/integrations/${id}`, e.adminToken, { enabled: true });
    expect(res.statusCode).toBe(400);
    expect(JSON.parse(res.body).error.message).toBe("mcp plugin needs an mcp.url before enabling");
  });

  it("a settings save never touches the tools curation map (the PUT tools endpoint is its only writer)", async () => {
    const mcp = {
      url: new URL("/langfuse-tools", mcpUrl()).href,
      headers: { "X-Langfuse-MCP-Caller": "{caller_token}" },
      envelope: false,
    };
    const id = await seedIntegration(
      "langfuse",
      {
        mcp,
        tools: { getObservation: { enabled: false, approval: "always_ask" } },
      },
      false,
      { caller_token: "fixture-token" },
    );
    const res = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}`,
      e.adminToken,
      {
        config: {
          mcp,
          tools: { getObservation: { enabled: true, approval: "default" } },
        },
        enabled: true,
      },
    );
    expect(res.statusCode).toBe(200);
    const row = (
      await e.env.db.query("SELECT config FROM integrations WHERE id = $1", [
        id,
      ])
    ).rows[0]!;
    expect(row.config.tools.getObservation).toEqual({
      enabled: false,
      approval: "always_ask",
    }); // the stored selection rode through
    const options = await call("GET", "/api/v1/integrations/langfuse/tools", e.memberToken);
    expect(options.statusCode).toBe(200);
    expect(JSON.parse(options.body).tools).toEqual([
      expect.objectContaining({ name: "langfuse_listObservations", class: "read" }),
    ]);
    const read = await call("POST", "/api/v1/integrations/langfuse/tools/listObservations", e.memberToken, { text: "fixture" });
    expect(read.statusCode).toBe(200);
    expect(JSON.parse(read.body)).toMatchObject({ ok: true, content: "echo:fixture" });
    expect(mcpLastHeaders["x-langfuse-mcp-caller"]).toBe("fixture-token");
  });

  it("the tools curation listing reads the connector declarations with classes", async () => {
    await seedIntegration(
      "gitlab",
      {},
      false,
      { token: "t" },
    );
    const rows = JSON.parse(
      (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
    ) as {
      items: { id: string; name: string }[];
    };
    const id = rows.items.find((r) => r.name === "gitlab")!.id;
    const res = await call(
      "GET",
      `/api/v1/admin/integrations/${id}/tools`,
      e.adminToken,
    );
    expect(res.statusCode).toBe(200);
    const parsed = JSON.parse(res.body) as {
      resolved: boolean;
      kind: string;
      tools: {
        name: string;
        tool: string;
        class: string;
        enabled: boolean;
        approval: string;
      }[];
    };
    expect(parsed.resolved).toBe(true);
    expect(parsed.kind).toBe("connector");
    const names = parsed.tools.map((t) => t.name);
    expect(names).toContain("list_projects");
    expect(names).toContain("api");
    expect(parsed.tools.find((t) => t.name === "api")!.class).toBe("write");
    expect(parsed.tools.find((t) => t.name === "list_projects")!.tool).toBe(
      "gitlab_list_projects",
    );
    expect(parsed.tools.find((t) => t.name === "list_projects")!.approval).toBe(
      "default",
    );
  });
});

// ---------- MCP plugin rows (live discovery over the minimal client) ----------

describe("MCP plugin rows", () => {
  it("installing a v2 MCP plugin creates the row; the admin tools listing connects live and merges discovered tools with the stored curation", async () => {
    await installMcpPlugin("test-mcp-m7", mcpUrl());
    const rows = JSON.parse(
      (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
    ) as {
      items: { id: string; name: string }[];
    };
    const id = rows.items.find((r) => r.name === "test-mcp-m7")!.id;
    // Disabled (fresh install) → not resolved, no connection.
    const disabled = await call(
      "GET",
      `/api/v1/admin/integrations/${id}/tools`,
      e.adminToken,
    );
    expect(disabled.statusCode).toBe(200);
    expect(JSON.parse(disabled.body)).toEqual({
      resolved: false,
      kind: "mcp",
      reason: "integration disabled",
      tools: [],
    });
    // Enable: the save gate runs the full pool connect + tools/list
    // handshake with the would-be secrets before persisting.
    const enable = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}`,
      e.adminToken,
      {
        enabled: true,
        secrets: { api_key: "mcp-key" },
      },
    );
    expect(enable.statusCode).toBe(200);
    const row = (
      await e.env.db.query("SELECT enabled FROM integrations WHERE id = $1", [
        id,
      ])
    ).rows[0]!;
    expect(row.enabled).toBe(true);
    // Live listing: every discovered remote tool carries the stored
    // curation — absent = enabled; classes from the manifest.
    const listing = await call(
      "GET",
      `/api/v1/admin/integrations/${id}/tools`,
      e.adminToken,
    );
    expect(listing.statusCode).toBe(200);
    const parsed = JSON.parse(listing.body) as {
      resolved: boolean;
      kind: string;
      tools: {
        name: string;
        tool: string;
        class: string;
        enabled: boolean;
        approval: string;
      }[];
    };
    expect(parsed.resolved).toBe(true);
    expect(parsed.kind).toBe("mcp");
    expect(parsed.tools.find((t) => t.name === "echo")!.enabled).toBe(true);
    expect(parsed.tools.find((t) => t.name === "echo")!.tool).toBe(
      "test-mcp-m7_echo",
    );
    const uncurated = parsed.tools.find((t) => t.name === "write_thing")!;
    expect(uncurated.enabled).toBe(true);
    expect(uncurated.class).toBe("write"); // the manifest declares it; the listing is unfiltered
    // Curation sets a discovered tool's approval.
    await call(
      "PUT",
      `/api/v1/admin/integrations/${id}/tools/echo`,
      e.adminToken,
      {
        enabled: true,
        approval: "always_ask",
      },
    );
    const curated = JSON.parse(
      (
        await call(
          "GET",
          `/api/v1/admin/integrations/${id}/tools`,
          e.adminToken,
        )
      ).body,
    ) as {
      tools: { name: string; enabled: boolean; approval: string }[];
    };
    const echoCurated = curated.tools.find((t) => t.name === "echo")!;
    expect(echoCurated.enabled).toBe(true);
    expect(echoCurated.approval).toBe("always_ask");
  });

  it("an unreachable MCP backend fails the save gate with the Rust error text", async () => {
    await installMcpPlugin("test-mcp-down", "http://127.0.0.1:1/mcp");
    const rows = JSON.parse(
      (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
    ) as {
      items: { id: string; name: string }[];
    };
    const id = rows.items.find((r) => r.name === "test-mcp-down")!.id;
    const res = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}`,
      e.adminToken,
      {
        enabled: true,
        secrets: { api_key: "k" },
      },
    );
    expect(res.statusCode).toBe(400);
    const message = JSON.parse(res.body).error.message as string;
    expect(message).toContain("MCP server unreachable");
    expect(message).toContain("mcp"); // the transport/handshake cause rides along
    const row = (
      await e.env.db.query("SELECT enabled FROM integrations WHERE id = $1", [
        id,
      ])
    ).rows[0]!;
    expect(row.enabled).toBe(false); // a broken connection is never stored
  });

  it("an MCP row without an approved registry manifest answers the Rust 400 (no registry manifest)", async () => {
    const id = await seedIntegration(
      "rogue_mcp",
      { mcp: { url: "http://127.0.0.1:1/mcp" } },
      true,
    );
    const listing = await call(
      "GET",
      `/api/v1/admin/integrations/${id}/tools`,
      e.adminToken,
    );
    expect(listing.statusCode).toBe(400);
    expect(JSON.parse(listing.body).error.message).toContain(
      "no registry manifest",
    );
  });

  it("the script API resolves an MCP row through live discovery and serves the policy-filtered catalog", async () => {
    await installMcpPlugin("test-mcp-m7b", new URL("/prefixed-tool", mcpUrl()).href);
    const rows = JSON.parse(
      (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
    ) as {
      items: { id: string; name: string }[];
    };
    const id = rows.items.find((r) => r.name === "test-mcp-m7b")!.id;
    await call("PUT", `/api/v1/admin/integrations/${id}`, e.adminToken, {
      enabled: true,
      secrets: { api_key: "k" },
    });
    // Curate: echo on, write_thing (write class) admin-only by class.
    await call(
      "PUT",
      `/api/v1/admin/integrations/${id}/tools/test-mcp-m7b_echo`,
      e.adminToken,
      {
        enabled: true,
        approval: "default",
      },
    );
    const admin = await call(
      "GET",
      "/api/v1/integrations/test-mcp-m7b/tools",
      e.adminToken,
    );
    expect(admin.statusCode).toBe(200);
    const tools = JSON.parse(admin.body).tools as {
      name: string;
      class: string;
    }[];
    // Discovered tools are on unless an admin turned them off.
    expect(tools.map((t) => t.name)).toEqual([
      "test-mcp-m7b_test-mcp-m7b_echo",
      "test-mcp-m7b_write_thing",
    ]);
    const closed = await call(
      "GET",
      "/api/v1/integrations/test-mcp-m7b/tools",
      e.memberToken,
    );
    expect(JSON.parse(closed.body).tools).toEqual([]);
    await openToMembers("test-mcp-m7b");
    const member = await call(
      "GET",
      "/api/v1/integrations/test-mcp-m7b/tools",
      e.memberToken,
    );
    expect(
      JSON.parse(member.body).tools.map((t: { name: string }) => t.name),
    ).toEqual(["test-mcp-m7b_test-mcp-m7b_echo"]);
    const list = await call("GET", "/api/v1/integrations", e.memberToken);
    const item = (
      JSON.parse(list.body).items as { slug: string; tool_count: number }[]
    ).find((i) => i.slug === "test-mcp-m7b");
    expect(item!.tool_count).toBe(1);
    // Execute: the runtime dispatches through the MCP peer with the
    // identity envelope; the fake server echoes the arguments.
    for (const tool of ["test-mcp-m7b_echo", "test-mcp-m7b_test-mcp-m7b_echo", "int_test-mcp-m7b_test-mcp-m7b_echo"]) {
      const exec = await call("POST", `/api/v1/integrations/test-mcp-m7b/tools/${tool}`, e.adminToken, { text: "hi" });
      expect(exec.statusCode).toBe(200);
      expect(JSON.parse(exec.body)).toMatchObject({ ok: true, content: "echo:hi", meta: null });
    }
  });
});

describe("org MCP servers added from the admin UI", () => {
  const authUrl = (): string =>
    `http://127.0.0.1:${(mcpServer.address() as AddressInfo).port}/auth-mcp`;
  const headers = [{ name: "Authorization", value: "Bearer s3cret" }];

  it("the probe reaches the server with the configured header and suggests a class per tool", async () => {
    const refused = await call(
      "POST",
      "/api/v1/admin/integrations/mcp/probe",
      e.adminToken,
      { url: authUrl() },
    );
    expect(refused.statusCode).toBe(400);
    expect(JSON.parse(refused.body).error.message).toMatch(/401/);
    const res = await call(
      "POST",
      "/api/v1/admin/integrations/mcp/probe",
      e.adminToken,
      { url: authUrl(), headers },
    );
    expect(res.statusCode).toBe(200);
    expect(JSON.parse(res.body).tools).toEqual([
      { name: "echo", description: "Echo the input.", class: "read" },
      { name: "write_thing", description: "Write something.", class: "write" },
    ]);
    const member = await call(
      "POST",
      "/api/v1/admin/integrations/mcp/probe",
      e.memberToken,
      {
        url: authUrl(),
        headers,
      },
    );
    expect(member.statusCode).toBe(403);
  });

  it("create publishes an approved manifest, stores the enabled row, and the runtime calls through the header", async () => {
    const res = await call(
      "POST",
      "/api/v1/admin/integrations/mcp",
      e.adminToken,
      {
        slug: "corp-mcp",
        title: "Corp MCP",
        description: "Internal tools.",
        url: authUrl(),
        headers,
        envelope: false,
        tools: [{ name: "write_thing", enabled: false }],
      },
    );
    expect(res.statusCode).toBe(200);
    const id = JSON.parse(res.body).id as string;

    const shop = JSON.parse(
      (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
    ) as {
      items: {
        name: string;
        configured: boolean;
        enabled: boolean;
        secret_names: string[];
        categories: string[];
      }[];
    };
    const entry = shop.items.find((i) => i.name === "corp-mcp")!;
    expect(entry).toMatchObject({
      configured: true,
      enabled: true,
      secret_names: ["authorization"],
      categories: ["mcp"],
    });
    const registry = JSON.parse(
      (await call("GET", "/api/v1/registry/integration", e.adminToken)).body,
    ) as {
      items: { slug: string; review_status: string }[];
    };
    expect(
      registry.items.find((i) => i.slug === "corp-mcp")!.review_status,
    ).toBe("approved");
    const secretRow = (
      await e.env.db.query(
        "SELECT secret_enc FROM integration_secrets WHERE org_id = $1 AND integration = 'corp-mcp' AND name = 'authorization'",
        [e.orgId],
      )
    ).rows[0]!;
    expect(secretRow.secret_enc).not.toContain("s3cret");

    await openToMembers("corp-mcp");
    const member = await call(
      "GET",
      "/api/v1/integrations/corp-mcp/tools",
      e.memberToken,
    );
    expect(
      JSON.parse(member.body).tools.map((t: { name: string }) => t.name),
    ).toEqual(["corp-mcp_echo"]);
    const exec = await call(
      "POST",
      "/api/v1/integrations/corp-mcp/tools/echo",
      e.memberToken,
      { text: "hi" },
    );
    expect(JSON.parse(exec.body)).toMatchObject({
      ok: true,
      content: "echo:hi",
    });
    expect(mcpLastHeaders["authorization"]).toBe("Bearer s3cret");
    expect(
      Object.keys(mcpLastHeaders).filter((h) => h.startsWith("x-guild-")),
    ).toEqual([]);

    // The admin reclassifies echo as write: the member's read-only default
    // no longer reaches it.
    const put = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}/tools/echo`,
      e.adminToken,
      {
        enabled: true,
        approval: "default",
        class: "write",
      },
    );
    expect(put.statusCode).toBe(200);
    const after = await call(
      "GET",
      "/api/v1/integrations/corp-mcp/tools",
      e.memberToken,
    );
    expect(JSON.parse(after.body).tools).toEqual([]);
    const listing = JSON.parse(
      (
        await call(
          "GET",
          `/api/v1/admin/integrations/${id}/tools`,
          e.adminToken,
        )
      ).body,
    ) as {
      tools: { name: string; class: string; enabled: boolean }[];
    };
    expect(listing.tools.map((t) => [t.name, t.class, t.enabled])).toEqual([
      ["echo", "write", true],
      ["write_thing", "write", false],
    ]);
    // A curation write without a class keeps the stored one.
    await call(
      "PUT",
      `/api/v1/admin/integrations/${id}/tools/echo`,
      e.adminToken,
      {
        enabled: true,
        approval: "always_ask",
      },
    );
    const kept = JSON.parse(
      (
        await call(
          "GET",
          `/api/v1/admin/integrations/${id}/tools`,
          e.adminToken,
        )
      ).body,
    ) as {
      tools: { name: string; class: string }[];
    };
    expect(kept.tools.find((t) => t.name === "echo")!.class).toBe("write");
  });

  it("refuses a taken slug and a built-in slug, and curates a built-in row's class", async () => {
    const dup = await call(
      "POST",
      "/api/v1/admin/integrations/mcp",
      e.adminToken,
      {
        slug: "corp-mcp",
        url: authUrl(),
        headers,
      },
    );
    expect(dup.statusCode).toBe(409);
    const builtin = await call(
      "POST",
      "/api/v1/admin/integrations/mcp",
      e.adminToken,
      {
        slug: "github",
        url: authUrl(),
        headers,
      },
    );
    expect(builtin.statusCode).toBe(409);
    const id = await seedIntegration(
      "searxng",
      searchConfig(),
      true,
      searchSecrets,
    );
    const cls = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}/tools/web_search`,
      e.adminToken,
      {
        enabled: true,
        class: "write",
      },
    );
    expect(cls.statusCode).toBe(200);
    const listed = await call(
      "GET",
      `/api/v1/admin/integrations/${id}/tools`,
      e.adminToken,
    );
    const listedTools = (
      JSON.parse(listed.body as string) as {
        tools: { name: string; class: string }[];
      }
    ).tools;
    expect(listedTools.find((t) => t.name === "web_search")!.class).toBe("write");
  });
});

describe("several instances of one integration kind", () => {
  const authUrl = (): string =>
    `http://127.0.0.1:${(mcpServer.address() as AddressInfo).port}/auth-mcp`;
  const headers = [{ name: "Authorization", value: "Bearer s3cret" }];

  it("adds a second instance of an approved MCP kind, lists both, and renames one", async () => {
    const first = await call(
      "POST",
      "/api/v1/admin/integrations/mcp",
      e.adminToken,
      { slug: "multi-mcp", title: "Multi MCP", url: authUrl(), headers },
    );
    expect(first.statusCode).toBe(200);

    const second = await call(
      "POST",
      "/api/v1/admin/integrations/mcp",
      e.adminToken,
      {
        slug: "multi-mcp-eu",
        kind: "multi-mcp",
        label: "Multi MCP EU",
        url: authUrl(),
        headers,
      },
    );
    expect(second.statusCode).toBe(200);
    const secondId = JSON.parse(second.body).id as string;

    const listed = async (): Promise<
      { name: string; kind: string; label: string; configured: boolean }[]
    > =>
      (
        JSON.parse(
          (await call("GET", "/api/v1/admin/integrations", e.adminToken)).body,
        ) as {
          items: {
            name: string;
            kind: string;
            label: string;
            configured: boolean;
          }[];
        }
      ).items;
    const both = (await listed()).filter((i) => i.kind === "multi-mcp");
    expect(both.map((i) => i.name).sort()).toEqual([
      "multi-mcp",
      "multi-mcp-eu",
    ]);
    expect(both.every((i) => i.configured)).toBe(true);
    expect(both.find((i) => i.name === "multi-mcp-eu")!.label).toBe(
      "Multi MCP EU",
    );

    // The slug is the secret key and the tool namespace: renaming moves
    // both.
    const renamed = await call(
      "PUT",
      `/api/v1/admin/integrations/${secondId}`,
      e.adminToken,
      { name: "multi-mcp-us", label: "Multi MCP US" },
    );
    expect(renamed.statusCode).toBe(200);
    const after = (await listed()).find((i) => i.name === "multi-mcp-us")!;
    expect(after).toMatchObject({ kind: "multi-mcp", label: "Multi MCP US" });
    expect((await listed()).some((i) => i.name === "multi-mcp-eu")).toBe(false);
    const secrets = await e.env.db.query(
      "SELECT integration FROM integration_secrets WHERE org_id = $1 ORDER BY integration",
      [e.orgId],
    );
    const holders = secrets.rows.map((r) => r.integration as string);
    expect(holders).toContain("multi-mcp-us");
    expect(holders).not.toContain("multi-mcp-eu");
  });

  it("leaves an agent's tool allowlist untouched when an instance is renamed", async () => {
    // An Agent reaches an Integration by row id; its allowlist holds built-in
    // and Trait tools only, and several of those contain underscores.
    const agentId = crypto.randomUUID();
    const owner = await e.env.db.query("SELECT id FROM users WHERE org_id = $1 AND role = 'admin' LIMIT 1", [
      e.orgId,
    ]);
    const tools = ["web_search", "read_file", "multi-mcp_echo"];
    await e.env.db.query(
      "INSERT INTO agents (id, org_id, owner_user_id, name, model, tools_mode, tools) " +
        "VALUES ($1, $2, $3, 'Renamed under', 'trace-model', 'selected', $4::jsonb)",
      [agentId, e.orgId, owner.rows[0]!.id, JSON.stringify(tools)],
    );
    const row = await e.env.db.query("SELECT id FROM integrations WHERE org_id = $1 AND name = $2", [
      e.orgId,
      "multi-mcp",
    ]);
    const renamed = await call("PUT", `/api/v1/admin/integrations/${row.rows[0]!.id}`, e.adminToken, {
      name: "multi-mcp-main",
    });
    expect(renamed.statusCode).toBe(200);
    const stored = await e.env.db.query("SELECT tools FROM agents WHERE id = $1", [agentId]);
    expect(stored.rows[0]!.tools).toEqual(tools);
  });

  it("refuses a rename onto a slug another instance holds", async () => {
    const row = await e.env.db.query("SELECT id FROM integrations WHERE org_id = $1 AND name = $2", [
      e.orgId,
      "multi-mcp-main",
    ]);
    const clash = await call("PUT", `/api/v1/admin/integrations/${row.rows[0]!.id}`, e.adminToken, {
      name: "multi-mcp-us",
    });
    expect(clash.statusCode).toBe(409);
    expect(JSON.parse(clash.body).error.code).toBe("already_configured");

    const read = async () => ({
      row: (await e.env.db.query("SELECT name, label, config, enabled FROM integrations WHERE id = $1", [
        row.rows[0]!.id,
      ])).rows,
      secrets: (await e.env.db.query(
        "SELECT name, secret_enc FROM integration_secrets WHERE org_id = $1 AND integration = $2 ORDER BY name",
        [e.orgId, "multi-mcp-main"],
      )).rows,
    });
    const before = await read();
    const combined = await call("PUT", `/api/v1/admin/integrations/${row.rows[0]!.id}`, e.adminToken, {
      name: "multi-mcp-us", label: "Attempted rename", enabled: false, secrets: { probe: "submitted" },
    });
    expect(combined.statusCode).toBe(409);
    expect(await read()).toEqual(before);
  });

  it("keeps the selected Trait provider when an instance is renamed", async () => {
    const id = await seedIntegration("searx-selected", searchConfig(), true, searchSecrets, "searxng");
    const path = "/api/v1/admin/integrations/traits";
    const bind = (provider: string | null) => call("PUT", `${path}/web_search`, e.adminToken, { provider });
    try {
      expect((await bind("searx-selected")).statusCode).toBe(200);
      const renamed = await call("PUT", `/api/v1/admin/integrations/${id}`, e.adminToken, {
        name: "searx-renamed", label: "Selected search",
      });
      expect(renamed.statusCode).toBe(200);
      const traits = JSON.parse((await call("GET", path, e.adminToken)).body).traits;
      expect(traits).toContainEqual(expect.objectContaining({
        name: "web_search", provider: "searx-renamed", active: "searx-renamed",
      }));
    } finally {
      await bind(null);
      await e.env.db.query("DELETE FROM integrations WHERE id = $1", [id]);
    }
  });

  it("refuses a reserved page segment as an instance slug, on create and on rename", async () => {
    const created = await call("POST", "/api/v1/admin/integrations", e.adminToken, {
      kind: "multi-mcp",
      name: "catalog",
      url: authUrl(),
      headers,
    });
    expect(created.statusCode).toBe(409);

    const row = await e.env.db.query("SELECT id FROM integrations WHERE org_id = $1 AND name = $2", [
      e.orgId,
      "multi-mcp-main",
    ]);
    const renamed = await call("PUT", `/api/v1/admin/integrations/${row.rows[0]!.id}`, e.adminToken, {
      name: "sources",
    });
    expect(renamed.statusCode).toBe(409);
  });

  it("refuses an instance whose headers do not match the kind's credential contract", async () => {
    const other = await call("POST", "/api/v1/admin/integrations/mcp", e.adminToken, {
      slug: "multi-mcp-apac",
      kind: "multi-mcp",
      url: authUrl(),
      headers: [{ name: "X-Api-Key", value: "s3cret" }],
    });
    expect(other.statusCode).toBe(400);
    expect(JSON.parse(other.body).error.message).toContain("authorization");
  });

  it("names each instance's tools after its own slug", async () => {
    const listed = JSON.parse((await call("GET", "/api/v1/admin/integrations", e.adminToken)).body) as {
      items: { id: string; name: string }[];
    };
    const toolsOf = async (name: string): Promise<string[]> => {
      const id = listed.items.find((i) => i.name === name)!.id;
      const body = JSON.parse((await call("GET", `/api/v1/admin/integrations/${id}/tools`, e.adminToken)).body) as {
        tools: { tool: string }[];
      };
      return body.tools.map((t) => t.tool);
    };
    expect(await toolsOf("multi-mcp-main")).toContain("multi-mcp-main_echo");
    expect(await toolsOf("multi-mcp-us")).toContain("multi-mcp-us_echo");
  });

  it("refuses an instance slug another instance of the kind already holds", async () => {
    const dup = await call(
      "POST",
      "/api/v1/admin/integrations/mcp",
      e.adminToken,
      {
        slug: "multi-mcp-main",
        kind: "multi-mcp",
        url: authUrl(),
        headers,
      },
    );
    expect(dup.statusCode).toBe(409);
  });
});

describe("a built-in MCP plugin's connection test and enable", () => {
  const authUrl = (): string =>
    `http://127.0.0.1:${(mcpServer.address() as AddressInfo).port}/auth-mcp`;

  it("tests the form's unsaved key without storing it, and enables without the optional secret", async () => {
    expect(
      (
        await call("POST", "/api/v1/admin/integrations", e.adminToken, {
          name: "stripe",
        })
      ).statusCode,
    ).toBe(200);
    const row = await e.env.db.query(
      "SELECT id, config FROM integrations WHERE org_id = $1 AND name = 'stripe'",
      [e.orgId],
    );
    const id = row.rows[0].id as string;
    await e.env.db.query(
      "UPDATE integrations SET config = jsonb_set(config, '{mcp,url}', $2) WHERE id = $1",
      [id, JSON.stringify(authUrl())],
    );

    const bare = await call(
      "POST",
      `/api/v1/admin/integrations/${id}/test`,
      e.adminToken,
      {},
    );
    expect(JSON.parse(bare.body)).toEqual({
      ok: false,
      error: "missing secrets: Agent API key",
    });

    const wrong = await call(
      "POST",
      `/api/v1/admin/integrations/${id}/test`,
      e.adminToken,
      {
        secrets: { stripe_key: "nope" },
      },
    );
    expect(JSON.parse(wrong.body)).toMatchObject({
      ok: false,
      error: expect.stringMatching(/401/),
    });

    const draft = await call(
      "POST",
      `/api/v1/admin/integrations/${id}/test`,
      e.adminToken,
      {
        secrets: { stripe_key: "s3cret" },
      },
    );
    expect(JSON.parse(draft.body)).toMatchObject({ ok: true });
    expect(mcpLastHeaders["authorization"]).toBe("Bearer s3cret");
    expect(mcpLastHeaders["stripe-account"]).toBeUndefined();
    expect(
      Object.keys(mcpLastHeaders).filter((h) => h.startsWith("x-guild-")),
    ).toEqual([]);
    const stored = await e.env.db.query(
      "SELECT name FROM integration_secrets WHERE org_id = $1 AND integration = 'stripe'",
      [e.orgId],
    );
    expect(stored.rows).toEqual([]);

    const save = await call(
      "PUT",
      `/api/v1/admin/integrations/${id}`,
      e.adminToken,
      {
        enabled: true,
        secrets: { stripe_key: "s3cret" },
      },
    );
    expect(save.statusCode).toBe(200);
    const saved = await call(
      "POST",
      `/api/v1/admin/integrations/${id}/test`,
      e.adminToken,
      {},
    );
    expect(JSON.parse(saved.body)).toMatchObject({ ok: true });

    // The optional connected-account secret stays empty; the tools still list.
    const tools = await call(
      "GET",
      `/api/v1/admin/integrations/${id}/tools`,
      e.adminToken,
    );
    expect(tools.statusCode).toBe(200);
    expect(
      (JSON.parse(tools.body) as { tools: { name: string }[] }).tools.map(
        (t) => t.name,
      ),
    ).toEqual(expect.arrayContaining(["echo", "write_thing"]));
  });
});

// ---------- /api/v1/me/approval ----------

describe("GET/PUT /api/v1/me/approval", () => {
  it("GET returns null before any save (the server default governs) — like the Rust capture", async () => {
    const res = await call("GET", "/api/v1/me/approval", e.memberToken);
    expect(res.statusCode).toBe(200);
    expect(JSON.parse(res.body)).toEqual(
      JSON.parse(CAPTURE.approval_get_empty.body),
    );
  });

  it("PUT accepts the wrapped, bare and null shapes and persists per user", async () => {
    const wrapped = await call("PUT", "/api/v1/me/approval", e.memberToken, {
      approval: { default: "ask", overrides: { web_search: "never" } },
    });
    expect(wrapped.statusCode).toBe(200);
    expect(JSON.parse(wrapped.body)).toEqual(
      JSON.parse(CAPTURE.approval_put_valid.body),
    );
    const stored = (
      await e.env.db.query(
        "SELECT approval FROM users WHERE email LIKE 'm7-member-%'",
      )
    ).rows[0]!;
    expect(stored.approval).toEqual({
      default: "ask",
      overrides: { web_search: "never" },
    });

    const bare = await call("PUT", "/api/v1/me/approval", e.adminToken, {
      default: "allow",
    });
    expect(bare.statusCode).toBe(200);
    expect(JSON.parse(bare.body)).toEqual(
      JSON.parse(CAPTURE.approval_put_bare.body),
    );

    const clear = await call("PUT", "/api/v1/me/approval", e.memberToken, {
      approval: null,
    });
    expect(clear.statusCode).toBe(200);
    expect(JSON.parse(clear.body)).toEqual(
      JSON.parse(CAPTURE.approval_put_clear.body),
    );
    const cleared = (
      await e.env.db.query(
        "SELECT approval FROM users WHERE email LIKE 'm7-member-%'",
      )
    ).rows[0]!;
    expect(cleared.approval).toBeNull();
  });

  it("invalid policies are rejected with the captured serde texts", async () => {
    const badVariant = await call("PUT", "/api/v1/me/approval", e.memberToken, {
      default: "sometimes",
    });
    expect(badVariant.statusCode).toBe(400);
    expect(JSON.parse(badVariant.body)).toEqual(
      JSON.parse(CAPTURE.approval_put_bad_variant.body),
    );

    const badType = await call("PUT", "/api/v1/me/approval", e.memberToken, {
      default: 5,
    });
    expect(badType.statusCode).toBe(400);
    expect(JSON.parse(badType.body)).toEqual(
      JSON.parse(CAPTURE.approval_put_bad_type.body),
    );

    const badOverrides = await call(
      "PUT",
      "/api/v1/me/approval",
      e.memberToken,
      { overrides: [] },
    );
    expect(badOverrides.statusCode).toBe(400);
    expect(JSON.parse(badOverrides.body)).toEqual(
      JSON.parse(CAPTURE.approval_put_bad_overrides.body),
    );
  });
});

describe("Apps: data functions run as the viewer", () => {
  let appId: string;
  let memberId: string;
  const pageHtml =
    "<!doctype html><html><head><title>Search</title></head><body>hi</body></html>";

  beforeAll(async () => {
    await seedIntegration("searxng", searchConfig(), true, searchSecrets);
    // Earlier suites enable other web_search providers; searxng answers it here.
    await e.env.db.query(
      "INSERT INTO org_kv (org_id, key, value) VALUES ($1, 'integration_trait_bindings', $2) " +
        "ON CONFLICT (org_id, key) DO UPDATE SET value = EXCLUDED.value",
      [e.orgId, JSON.stringify({ web_search: "searxng" })],
    );
    const member = await e.env.db.query(
      "SELECT id FROM users WHERE org_id = $1 AND role = 'member'",
      [e.orgId],
    );
    memberId = member.rows[0]!.id as string;
    const app = await new AppStore(e.env.db).publish({
      orgId: e.orgId,
      ownerUserId: memberId,
      agentId: null,
      chatId: null,
      name: "Search board",
      description: "Web results",
      html: pageHtml,
      functions: parseAppFunctions([
        {
          name: "search",
          description: "Search the web",
          integration: "searxng",
          tool: "web_search",
          args: { query: { $param: "q" }, count: 1 },
          params: { q: { type: "string", required: true, max_length: 100 } },
        },
      ]),
    });
    appId = app.id;
  });

  it("lists a private App for its owner and for an admin", async () => {
    const mine = JSON.parse(
      (await call("GET", "/api/v1/apps", e.memberToken)).body,
    ) as {
      items: { id: string; can_edit: boolean }[];
    };
    expect(mine.items.find((item) => item.id === appId)).toMatchObject({
      can_edit: true,
    });
    // An admin reads every App of the org, and manages it.
    const theirs = JSON.parse(
      (await call("GET", "/api/v1/apps", e.adminToken)).body,
    ) as {
      items: { id: string; can_edit: boolean }[];
    };
    expect(theirs.items.find((item) => item.id === appId)).toMatchObject({
      can_edit: true,
    });
    expect(
      (await call("GET", `/api/v1/apps/${appId}`, e.adminToken)).statusCode,
    ).toBe(200);
  });

  it("shows each function as the viewer may call it", async () => {
    const res = await call("GET", `/api/v1/apps/${appId}`, e.memberToken);
    const body = JSON.parse(res.body) as {
      functions: { name: string; available: boolean; confirm: boolean }[];
    };
    expect(body.functions).toEqual([
      expect.objectContaining({
        name: "search",
        available: true,
        confirm: false,
        class: "read",
      }),
    ]);
  });

  it("calls the tool with the bound arguments and audits the call as the App's", async () => {
    const res = await call(
      "POST",
      `/api/v1/apps/${appId}/functions/search`,
      e.memberToken,
      { params: { q: "guild" } },
    );
    expect(res.statusCode, res.body).toBe(200);
    const body = JSON.parse(res.body) as { ok: boolean; content: string };
    expect(body.ok).toBe(true);
    expect(body.content).toContain("First result");
    const audit = await e.env.db.query(
      "SELECT payload FROM events WHERE kind = 'integration.tool_called' AND payload->>'app_id' = $1",
      [appId],
    );
    expect(audit.rows[0]!.payload).toMatchObject({
      via: "app",
      function: "search",
      caller: memberId,
      ok: true,
    });
  });

  it("refuses parameters the manifest does not allow", async () => {
    const missing = await call(
      "POST",
      `/api/v1/apps/${appId}/functions/search`,
      e.memberToken,
      { params: {} },
    );
    expect(missing.statusCode).toBe(400);
    const extra = await call(
      "POST",
      `/api/v1/apps/${appId}/functions/search`,
      e.memberToken,
      {
        params: { q: "x", tool: "other" },
      },
    );
    expect(extra.statusCode).toBe(400);
    const unknown = await call(
      "POST",
      `/api/v1/apps/${appId}/functions/nope`,
      e.memberToken,
      { params: {} },
    );
    expect(unknown.statusCode).toBe(404);
  });

  it("serves the page from a signed link under the App policy, bridge first", async () => {
    const link = JSON.parse(
      (await call("GET", `/api/v1/apps/${appId}/page_link`, e.memberToken))
        .body,
    ) as {
      path: string;
    };
    const page = await call("GET", link.path);
    expect(page.statusCode).toBe(200);
    expect(page.headers["content-security-policy"]).toBe(APP_CSP);
    expect(
      page.body.startsWith(`<!doctype html><html><head>${APP_BRIDGE}<title>`),
    ).toBe(true);
    const forged = await call(
      "GET",
      link.path.replace(/sig=\d+\./, "sig=9999999999."),
    );
    expect(forged.statusCode).toBe(401);
  });

  it("a shared App reaches every member and runs as each viewer", async () => {
    const shared = await call(
      "PUT",
      `/api/v1/access/app/${appId}`,
      e.memberToken,
      {
        entries: [{ subject_kind: "org", subject_id: null, level: "read" }],
      },
    );
    expect(shared.statusCode, shared.body).toBe(200);
    expect(JSON.parse(shared.body)).toMatchObject({
      can_edit: true,
      entries: [
        expect.objectContaining({ subject_kind: "org", level: "read" }),
      ],
    });
    const theirs = JSON.parse(
      (await call("GET", "/api/v1/apps", e.adminToken)).body,
    ) as { items: { id: string }[] };
    expect(theirs.items.map((item) => item.id)).toContain(appId);
    const res = await call(
      "POST",
      `/api/v1/apps/${appId}/functions/search`,
      e.adminToken,
      { params: { q: "x" } },
    );
    expect(JSON.parse(res.body)).toMatchObject({ ok: true });
    // The org entry is read: it never hands out management.
    const widened = await call(
      "PUT",
      `/api/v1/access/app/${appId}`,
      e.memberToken,
      {
        entries: [{ subject_kind: "org", subject_id: null, level: "edit" }],
      },
    );
    expect(widened.statusCode).toBe(400);
    const back = await call(
      "PUT",
      `/api/v1/access/app/${appId}`,
      e.memberToken,
      { entries: [] },
    );
    expect(JSON.parse(back.body)).toMatchObject({ entries: [] });
  });

  it("an always-ask function needs a yes; always allow holds for this version until cleared", async () => {
    await seedIntegration(
      "searxng",
      {
        ...searchConfig(),
        tools: { web_search: { enabled: true, approval: "always_ask" } },
      },
      true,
      searchSecrets,
    );
    const fn = `/api/v1/apps/${appId}/functions/search`;
    const ask = async (body: Record<string, unknown>) =>
      (await call("POST", fn, e.memberToken, { params: { q: "x" }, ...body }))
        .statusCode;
    expect(await ask({})).toBe(409);
    expect(await ask({ confirmed: true })).toBe(200);
    expect(await ask({})).toBe(409);
    expect(await ask({ confirmed: true, remember: true })).toBe(200);
    expect(await ask({})).toBe(200);
    const detail = JSON.parse(
      (await call("GET", `/api/v1/apps/${appId}`, e.memberToken)).body,
    ) as {
      functions: { confirm: boolean; granted: boolean; args: unknown }[];
    };
    expect(detail.functions[0]).toMatchObject({
      confirm: true,
      granted: true,
      args: { count: 1 },
    });
    // Another viewer's grants are their own.
    expect(
      (await call("POST", fn, e.adminToken, { params: { q: "x" } })).statusCode,
    ).toBe(409);
    // A new version asks again.
    const current = await new AppStore(e.env.db).getVisible(e.orgId, appId, {
      id: memberId,
      role: "member",
    });
    await new AppStore(e.env.db).publish({
      orgId: e.orgId,
      ownerUserId: memberId,
      agentId: null,
      chatId: null,
      appId,
      name: current.name,
      description: current.description,
      html: pageHtml,
      functions: current.functions,
    });
    expect(await ask({})).toBe(409);
    expect(await ask({ confirmed: true, remember: true })).toBe(200);
    expect(
      (await call("DELETE", `/api/v1/apps/${appId}/grants`, e.memberToken))
        .statusCode,
    ).toBe(200);
    expect(await ask({})).toBe(409);
    await seedIntegration("searxng", searchConfig(), true, searchSecrets);
  });

  it("the owner deletes it", async () => {
    expect(
      (await call("DELETE", `/api/v1/apps/${appId}`, e.memberToken)).statusCode,
    ).toBe(200);
    expect(
      (await call("GET", `/api/v1/apps/${appId}`, e.memberToken)).statusCode,
    ).toBe(404);
  });
});
