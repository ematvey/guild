// Member-owned MCP connection storage, settings routes and OAuth with fixture servers.

import { createHash } from "node:crypto";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import type { Server } from "node:http";
import { startMcpFixtureServer } from "./fixtures/mcp-server.mjs";
import { setupGatewayStack, TEST_PASSWORD, type GatewayStack } from "./support/gateway-stack.js";
import { UserMcpStore } from "../platform/store/user-mcp.js";
import { encryptSecret, masterKeyBytes } from "../platform/crypto.js";

let stack: GatewayStack;
let fixture: Server;
let fixtureBase = "";
let port: number;
let orgId: string;
let memberToken: string;
let member2Token = "";
let member2Id = "";
const sandboxRoot = mkdtempSync(path.join(tmpdir(), "guild-mcp-sandbox-"));
const dataDir = mkdtempSync(path.join(tmpdir(), "guild-mcp-data-"));

let store: UserMcpStore;
let master: Buffer;

beforeAll(async () => {
  // The fixture MCP server on an ephemeral port.
  fixture = await startMcpFixtureServer(0, "127.0.0.1");
  fixtureBase = `http://127.0.0.1:${(fixture.address() as AddressInfo).port}`;

  const probe = createServer();
  await new Promise<void>((resolve) => probe.listen(0, "127.0.0.1", resolve));
  port = (probe.address() as AddressInfo).port;
  await new Promise<void>((resolve, reject) =>
    probe.close((error) => (error === undefined ? resolve() : reject(error))),
  );
  stack = await setupGatewayStack(
    {
      GUILD_API_URL: "https://guild.example.test",
      GUILD_SELF_BASE_URL: `http://127.0.0.1:${port}`,
      GUILD_SANDBOX_ROOT: sandboxRoot,
      GUILD_DATA_DIR: dataDir,
      GUILD_ALLOW_SHELL_TOOLS: "1",
      GUILD_CLIENT_TOOL_TIMEOUT_MS: "8000",
    },
    { dbPrefix: "guild_user_mcp_test", logLevel: process.env.MCP_TEST_LOG ?? "error" },
  );
  await stack.env.app.listen({ port, host: "127.0.0.1" });
  await stack.routeModel("GLM-Test-Model");
  orgId = stack.orgId;
  memberToken = stack.memberToken;

  // A second member (cross-user isolation).
  const { hashPassword } = await import("../platform/crypto.js");
  const member2IdRow = crypto.randomUUID();
  member2Id = member2IdRow;
  await stack.env.db.query(
    "INSERT INTO users (id, org_id, email, password_hash, role, identity_type) VALUES ($1, $2, $3, $4, 'member', 'managed')",
    [member2Id, orgId, `mcp-member2-${crypto.randomUUID()}@example.test`, await hashPassword(TEST_PASSWORD)],
  );
  const loginRes = await stack.env.app.inject({
    method: "POST",
    url: "/api/v1/auth/login",
    headers: { "content-type": "application/json" },
    payload: {
      email: (await stack.env.db.query("SELECT email FROM users WHERE id = $1", [member2Id])).rows[0]!.email,
      password: TEST_PASSWORD,
    },
  });
  member2Token = (JSON.parse(loginRes.body) as { token: string }).token;

  store = new UserMcpStore(stack.env.db);
  master = masterKeyBytes(stack.env.config.masterKeyHex);
}, 60_000);

afterAll(async () => {
  await stack.close();
  await new Promise<void>((resolve) => fixture.close(() => resolve()));
}, 30_000);

const auth = (token = memberToken): Record<string, string> => ({
  authorization: `Bearer ${token}`,
  "content-type": "application/json",
});

const authNoBody = (token = memberToken): Record<string, string> => ({
  authorization: `Bearer ${token}`,
});

/** Seeds one user_mcp_servers row directly (bypasses the route validation:
 *  the probe tests use 127.0.0.1 fixture URLs, with the guard opened by
 *  GUILD_MCP_ALLOW_PRIVATE). */
async function seedServer(opts: {
  name: string;
  url: string;
  userId?: string;
  enabled?: boolean;
  headers?: Record<string, string>;
}): Promise<string> {
  const id = crypto.randomUUID();
  const headersEnc =
    opts.headers !== undefined ? Buffer.from(encryptSecret(master, JSON.stringify(opts.headers)), "utf8") : null;
  await stack.env.db.query(
    "INSERT INTO user_mcp_servers (id, org_id, user_id, name, url, headers_enc, enabled) VALUES ($1, $2, $3, $4, $5, $6, $7)",
    [id, orgId, opts.userId ?? stack.memberId, opts.name, opts.url, headersEnc, opts.enabled ?? true],
  );
  return id;
}

// ---------- store ----------

describe("user mcp store", () => {
  it("creates, lists, gets, updates, deletes rows scoped to the user", async () => {
    const created = await store.create(
      orgId,
      stack.memberId,
      "storetest",
      "https://mcp.example.test/sse",
      { authorization: "Bearer abc" },
      true,
      master,
    );
    expect(created.name).toBe("storetest");
    expect(created.url).toBe("https://mcp.example.test/sse");
    expect(created.enabled).toBe(true);

    const listed = await store.list(orgId, stack.memberId);
    expect(listed.some((r) => r.id === created.id)).toBe(true);
    // Another user in the same org sees nothing.
    expect((await store.list(orgId, member2Id)).some((r) => r.id === created.id)).toBe(false);

    const updated = await store.update(orgId, stack.memberId, created.id, { enabled: false }, master);
    expect(updated?.enabled).toBe(false);
    expect((await store.listEnabled(orgId, stack.memberId)).some((r) => r.id === created.id)).toBe(false);

    expect(await store.delete(orgId, stack.memberId, created.id)).toBe(true);
    expect(await store.get(orgId, stack.memberId, created.id)).toBeNull();
  });

  it("enforces unique names per user", async () => {
    await store.create(orgId, stack.memberId, "dupname", "https://a.example.test", undefined, true, master);
    await expect(
      store.create(orgId, stack.memberId, "dupname", "https://b.example.test", undefined, true, master),
    ).rejects.toThrow();
    // A different user may reuse the name.
    const other = await store.create(orgId, member2Id, "dupname", "https://b.example.test", undefined, true, master);
    await store.delete(orgId, member2Id, other.id);
    const mine = (await store.list(orgId, stack.memberId)).find((r) => r.name === "dupname")!;
    await store.delete(orgId, stack.memberId, mine.id);
  });

  it("round-trips encrypted headers and masks the previews", async () => {
    const created = await store.create(
      orgId,
      stack.memberId,
      "hdrtest",
      "https://mcp.example.test",
      { authorization: "Bearer verysecrettoken9", "x-api-key": "plainkey1234567890" },
      true,
      master,
    );
    expect(store.resolveHeaders(created.headers_enc, master)).toEqual({
      authorization: "Bearer verysecrettoken9",
      "x-api-key": "plainkey1234567890",
    });
    // Wrong key never decrypts (GCM auth failure) — degraded to empty.
    const wrongKey = masterKeyBytes("33".repeat(32));
    expect(store.resolveHeaders(created.headers_enc, wrongKey)).toEqual({});
    const previews = store.previews(created.headers_enc, master);
    expect(previews).toEqual([
      { name: "authorization", masked: "Bearer ••••••••••••••••" },
      { name: "x-api-key", masked: "••••••••••••••••••" },
    ]);
    await store.delete(orgId, stack.memberId, created.id);
  });
});

// ---------- routes ----------

describe("user mcp routes", () => {
  it("discovers OAuth, consumes the callback once, and refreshes the member credential", async () => {
    const resource = "https://tools.example.test/mcp";
    const issuer = "https://auth.example.test/provider";
    const tokenEndpoint = `${issuer}/token`;
    const registrationEndpoint = `${issuer}/clients`;
    let pkce = "";
    let refreshes = 0;
    let rejectInitial = false;
    let failProbe = true;
    let exchanges = 0;
    const originalFetch = globalThis.fetch;
    const mockedFetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === resource) {
        const sent = new Headers(init?.headers).get("authorization");
        const rpc = JSON.parse(String(init?.body));
        if (sent === "Bearer initial-token" && rpc.method === "tools/list") {
          if (failProbe) {
            failProbe = false;
            return new Response(null, { status: 503 });
          }
          if (rejectInitial) return new Response(null, { status: 401 });
        }
        if (sent === "Bearer initial-token" || sent === "Bearer renewed-token") {
          if (rpc.method === "notifications/initialized") return new Response(null, { status: 202 });
          return Response.json({
            jsonrpc: "2.0",
            id: rpc.id,
            result:
              rpc.method === "tools/list"
                ? { tools: [{ name: "sample", description: "A sample tool", inputSchema: { type: "object" } }] }
                : { serverInfo: { name: "OAuth Test", version: "1.0" } },
          });
        }
        return new Response(null, {
          status: 401,
          headers: {
            "www-authenticate": 'Bearer resource_metadata="https://tools.example.test/resource"',
          },
        });
      }
      if (url === "https://tools.example.test/resource") {
        return Response.json({ resource, authorization_servers: [issuer] });
      }
      if (url === "https://auth.example.test/.well-known/oauth-authorization-server/provider") {
        return Response.json({
          issuer,
          token_endpoint: tokenEndpoint,
          registration_endpoint: registrationEndpoint,
          authorization_endpoint: `${issuer}/authorize`,
          code_challenge_methods_supported: ["S256"],
        });
      }
      if (url === registrationEndpoint) {
        expect(JSON.parse(String(init?.body)).redirect_uris).toEqual([
          "https://guild.example.test/api/v1/mcp/oauth/callback",
        ]);
        return Response.json({ client_id: "client" });
      }
      if (url === tokenEndpoint) {
        const form = new URLSearchParams(String(init?.body));
        expect(form.get("resource")).toBe(resource);
        if (form.get("grant_type") === "authorization_code") {
          exchanges++;
          expect(createHash("sha256").update(form.get("code_verifier")!).digest("base64url")).toBe(pkce);
          return Response.json({
            token_type: "Bearer",
            access_token: "initial-token",
            refresh_token: "refresh",
          });
        }
        expect(form.get("refresh_token")).toBe("refresh");
        refreshes++;
        return Response.json({ token_type: "Bearer", access_token: "renewed-token", expires_in: 3600 });
      }
      return originalFetch(input, init);
    });

    try {
      const start = await stack.env.app.inject({
        method: "POST",
        url: "/api/v1/mcp/oauth/start",
        headers: auth(),
        payload: { url: resource },
      });
      expect(start.statusCode, start.body).toBe(200);
      const authorization = new URL(start.json().authorizationUrl);
      expect(authorization.origin).toBe("https://auth.example.test");
      expect(authorization.searchParams.get("resource")).toBe(resource);
      pkce = authorization.searchParams.get("code_challenge")!;
      const callback = `/api/v1/mcp/oauth/callback?code=demo-code&state=${authorization.searchParams.get("state")}`;
      const consent = await stack.env.app.inject(callback);
      expect(consent.statusCode).toBe(200);
      const completion = consent.body.trim().split("\n").at(-1);
      expect((await store.list(orgId, stack.memberId)).some((server) => server.name === "oauth-test")).toBe(false);
      const complete = {
        method: "POST" as const,
        url: "/api/v1/mcp/oauth/complete",
        headers: auth(),
        payload: { completion },
      };
      expect(
        (await stack.env.app.inject({ ...complete, headers: { ...auth(), authorization: `Bearer ${member2Token}` } }))
          .statusCode,
      ).toBe(400);
      expect((await stack.env.app.inject(complete)).statusCode).toBe(400);
      const connected = await stack.env.app.inject(complete);
      expect(exchanges).toBe(1);
      expect(connected.statusCode, connected.body).toBe(200);
      expect(connected.json().server.name).toBe("oauth-test");
      expect(connected.json().probe.tools[0].name).toBe("sample");
      expect((await stack.env.app.inject(complete)).statusCode).toBe(400);
      expect((await stack.env.app.inject(callback)).statusCode).toBe(400);
      const row = (await store.list(orgId, stack.memberId)).find((server) => server.name === "oauth-test")!;
      expect(await store.get(orgId, member2Id, row.id)).toBeNull();
      expect(row.oauth_enc?.toString()).not.toContain("initial-token");
      rejectInitial = true;
      const probe = () => stack.env.app.inject({
        method: "GET", url: `/api/v1/mcp/servers/${row.id}/tools`, headers: auth(),
      });
      for (const response of await Promise.all([probe(), probe()])) {
        expect(response.statusCode).toBe(200);
        expect(response.json()).toMatchObject({ ok: true, tools: [{ name: "sample" }] });
      }
      expect(refreshes).toBe(1);
      await store.delete(orgId, stack.memberId, row.id);
    } finally {
      mockedFetch.mockRestore();
    }
  });

  it("requires a session", async () => {
    const res = await stack.env.app.inject({ method: "GET", url: "/api/v1/mcp/servers" });
    expect(res.statusCode).toBe(401);
  });

  it("creates, lists with masked headers, updates, deletes", async () => {
    const create = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/mcp/servers",
      headers: auth(),
      payload: {
        name: "routetest",
        url: "https://mcp.example.test/mcp",
        headers: { authorization: "Bearer sekritvalue9" },
      },
    });
    expect(create.statusCode).toBe(200);
    const created = (JSON.parse(create.body) as { server: { id: string; headers: { name: string; masked: string }[] } })
      .server;
    expect(created.headers).toEqual([{ name: "authorization", masked: "Bearer ••••••••••••" }]);
    expect(create.body).not.toContain("sekritvalue9");

    const list = await stack.env.app.inject({ method: "GET", url: "/api/v1/mcp/servers", headers: auth() });
    expect((JSON.parse(list.body) as { servers: { id: string }[] }).servers.some((s) => s.id === created.id)).toBe(
      true,
    );

    const patch = await stack.env.app.inject({
      method: "PATCH",
      url: `/api/v1/mcp/servers/${created.id}`,
      headers: auth(),
      payload: { enabled: false },
    });
    expect(patch.statusCode).toBe(200);
    expect((JSON.parse(patch.body) as { server: { enabled: boolean } }).server.enabled).toBe(false);

    const otherGet = await stack.env.app.inject({
      method: "PATCH",
      url: `/api/v1/mcp/servers/${created.id}`,
      headers: auth(member2Token),
      payload: { enabled: true },
    });
    expect(otherGet.statusCode).toBe(404);

    const del = await stack.env.app.inject({
      method: "DELETE",
      url: `/api/v1/mcp/servers/${created.id}`,
      headers: authNoBody(),
    });
    expect(del.statusCode).toBe(200);
    const del2 = await stack.env.app.inject({
      method: "DELETE",
      url: `/api/v1/mcp/servers/${created.id}`,
      headers: authNoBody(),
    });
    expect(del2.statusCode).toBe(404);
  });

  it("validates names, urls, and the reserved namespaces", async () => {
    for (const name of [
      "Bad-Name",
      "-lead",
      "a".repeat(65),
      "bash",
      "read",
      "write",
      "edit",
      "codemode",
      "read_skill",
      "search_skills",
      "push_skill",
      "tool_search",
      "int_foo",
    ]) {
      const res = await stack.env.app.inject({
        method: "POST",
        url: "/api/v1/mcp/servers",
        headers: auth(),
        payload: { name, url: "https://mcp.example.test" },
      });
      expect(res.statusCode, `name ${name}`).toBe(400);
    }
    for (const url of [
      "not-a-url",
      "ftp://mcp.example.test",
      "http://127.0.0.1:9000",
      "http://10.1.2.3",
      "http://172.16.0.9",
      "http://10.0.0.4",
      "http://169.254.169.254",
      "http://[::1]:9000",
      "http://[fe80::1]",
      "http://localhost:9000",
    ]) {
      const res = await stack.env.app.inject({
        method: "POST",
        url: "/api/v1/mcp/servers",
        headers: auth(),
        payload: { name: "urltest", url },
      });
      expect(res.statusCode, `url ${url}`).toBe(400);
    }
    // Names are resolved: a hostname that points at a private address is
    // refused, while the allowlisted compose name passes.
    const named = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/mcp/servers",
      headers: auth(),
      payload: { name: "hostname-ok", url: "http://host.docker.internal:8765/mcp" },
    });
    expect(named.statusCode).toBe(200);
    const id = (JSON.parse(named.body) as { server: { id: string } }).server.id;
    await stack.env.app.inject({ method: "DELETE", url: `/api/v1/mcp/servers/${id}`, headers: authNoBody() });
  });

  it("rejects duplicate names with 409", async () => {
    const first = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/mcp/servers",
      headers: auth(),
      payload: { name: "conflicttest", url: "https://a.example.test" },
    });
    expect(first.statusCode).toBe(200);
    const second = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/mcp/servers",
      headers: auth(),
      payload: { name: "conflicttest", url: "https://b.example.test" },
    });
    expect(second.statusCode).toBe(409);
    const other = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/mcp/servers",
      headers: auth(member2Token),
      payload: { name: "conflicttest", url: "https://b.example.test" },
    });
    expect(other.statusCode).toBe(200);
  });

  it("allows private literals only with GUILD_MCP_ALLOW_PRIVATE=1", async () => {
    process.env.GUILD_MCP_ALLOW_PRIVATE = "1";
    try {
      const res = await stack.env.app.inject({
        method: "POST",
        url: "/api/v1/mcp/servers",
        headers: auth(),
        payload: { name: "private-ok", url: "http://127.0.0.1:9000/mcp" },
      });
      expect(res.statusCode).toBe(200);
      const id = (JSON.parse(res.body) as { server: { id: string } }).server.id;
      await stack.env.app.inject({ method: "DELETE", url: `/api/v1/mcp/servers/${id}`, headers: authNoBody() });
    } finally {
      delete process.env.GUILD_MCP_ALLOW_PRIVATE;
    }
  });

  it("probes the fixture server (ok) and a dead port (ok:false, HTTP 200)", async () => {
    const okId = await seedServer({ name: "probeok", url: fixtureBase, headers: { "x-test": "v" } });
    const ok = await stack.env.app.inject({
      method: "POST",
      url: `/api/v1/mcp/servers/${okId}/probe`,
      headers: auth(),
      payload: {},
    });
    expect(ok.statusCode).toBe(200);
    const okBody = JSON.parse(ok.body) as { ok: boolean; tools: { name: string; call_name: string }[]; error?: string };
    expect(okBody.ok).toBe(true);
    expect(okBody.tools.map((t) => t.name).sort()).toEqual(["add", "echo"]);
    expect(okBody.tools.map((t) => t.call_name).sort()).toEqual(["probeok_add", "probeok_echo"]);
    const listed = await stack.env.app.inject({
      method: "GET",
      url: `/api/v1/mcp/servers/${okId}/tools`,
      headers: authNoBody(),
    });
    expect(JSON.parse(listed.body).tools).toEqual(okBody.tools);

    // The dead-port row needs a private literal URL — seeded directly, so
    // the route probe path runs against it without the guard's blessing.
    process.env.GUILD_MCP_ALLOW_PRIVATE = "1";
    try {
      const deadId = await seedServer({ name: "probedead", url: `http://127.0.0.1:9/mcp` });
      const dead = await stack.env.app.inject({
        method: "POST",
        url: `/api/v1/mcp/servers/${deadId}/probe`,
        headers: auth(),
        payload: {},
      });
      expect(dead.statusCode).toBe(200);
      const deadBody = JSON.parse(dead.body) as { ok: boolean; error: string };
      expect(deadBody.ok).toBe(false);
      expect(deadBody.error).toContain("mcp handshake failed");
      await stack.env.app.inject({ method: "DELETE", url: `/api/v1/mcp/servers/${deadId}`, headers: authNoBody() });
    } finally {
      delete process.env.GUILD_MCP_ALLOW_PRIVATE;
    }

    // The tools listing rides the same probe path.
    const tools = await stack.env.app.inject({
      method: "GET",
      url: `/api/v1/mcp/servers/${okId}/tools`,
      headers: auth(),
    });
    expect((JSON.parse(tools.body) as { ok: boolean }).ok).toBe(true);
    await stack.env.app.inject({ method: "DELETE", url: `/api/v1/mcp/servers/${okId}`, headers: authNoBody() });
  });

  it("names URL-only connections from the MCP handshake and allows renaming", async () => {
    process.env.GUILD_MCP_ALLOW_PRIVATE = "1";
    const ids: string[] = [];
    try {
      for (const name of ["guild-fixture-mcp", "guild-fixture-mcp-2"]) {
        const added = await stack.env.app.inject({
          method: "POST",
          url: "/api/v1/mcp/servers",
          headers: auth(),
          payload: { url: fixtureBase },
        });
        expect(added.statusCode, added.body).toBe(200);
        ids.push(added.json().server.id);
        expect(added.json().server.name).toBe(name);
      }
      const renamed = await stack.env.app.inject({
        method: "PATCH",
        url: `/api/v1/mcp/servers/${ids[0]}`,
        headers: auth(),
        payload: { name: "renamed-fixture" },
      });
      expect(renamed.json().server.name).toBe("renamed-fixture");
    } finally {
      for (const id of ids) await store.delete(orgId, stack.memberId, id);
      delete process.env.GUILD_MCP_ALLOW_PRIVATE;
    }
  });

  it("probes a validated draft without creating or enabling a server", async () => {
    const before = await store.list(orgId, stack.memberId);
    const payload = { name: "draft", url: fixtureBase, headers: { "x-probe": "probe-only-header" } };
    const url = "/api/v1/mcp/probe";
    expect((await stack.env.app.inject({ method: "POST", url, headers: auth(), payload })).statusCode).toBe(400);
    process.env.GUILD_MCP_ALLOW_PRIVATE = "1";
    try {
      const result = await stack.env.app.inject({ method: "POST", url, headers: auth(), payload });
      expect(result.statusCode).toBe(200);
      const body = JSON.parse(result.body);
      expect(body.ok).toBe(true);
      expect(body.tools.map((t: { call_name: string }) => t.call_name).sort()).toEqual(["draft_add", "draft_echo"]);
      expect(result.body).not.toContain("probe-only-header");
      const withoutHeaders = await stack.env.app.inject({
        method: "POST",
        url,
        headers: auth(),
        payload: { name: "draft", url: fixtureBase },
      });
      expect(JSON.parse(withoutHeaders.body).ok).toBe(true);
      expect(await store.list(orgId, stack.memberId)).toEqual(before);
      expect((await stack.env.app.inject({ method: "POST", url, payload })).statusCode).toBe(401);
    } finally {
      delete process.env.GUILD_MCP_ALLOW_PRIVATE;
    }
  });
});

// ---------- chat runtime ----------
