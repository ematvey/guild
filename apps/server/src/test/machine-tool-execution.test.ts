import { createHash } from "node:crypto";
import { Readable } from "node:stream";
import { Server, ServerCredentials, type ServerUnaryCall, type sendUnaryData } from "@grpc/grpc-js";
import Fastify from "fastify";
import protobuf from "protobufjs";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { installErrorHandling } from "../platform/http/error.js";
import { registerMachineTools } from "../platform/http/machine-tools.js";
import { registerPersonalMcpTools } from "../platform/http/personal-mcp-tools.js";
import { registerHostedAttachmentRoutes } from "../platform/http/attachments.js";
import { registerOrgMcpTools } from "../platform/http/org-mcp-tools.js";
import * as plugins from "../integrations/plugins.js";

const sessionId = "00000000-0000-4000-8000-000000000001";
const audience = Buffer.from(JSON.stringify({ aud: ["guild-machine-tools"] })).toString("base64url");
const authorization = `Bearer test.${audience}.credential`;
const personalAudience = Buffer.from(JSON.stringify({ aud: "guild-personal-mcp" })).toString("base64url");
const personalAuthorization = `Bearer test.${personalAudience}.credential`;
const orgAudience = Buffer.from(JSON.stringify({ aud: "guild-org-mcp" })).toString("base64url");
const orgAuthorization = `Bearer test.${orgAudience}.credential`;
const sharedAudience = Buffer.from(JSON.stringify({ aud: "guild-shared-mcp" })).toString("base64url");
const sharedAuthorization = `Bearer test.${sharedAudience}.credential`;
const corporateAudience = Buffer.from(JSON.stringify({ aud: "guild-corporate-mcp" })).toString("base64url");
const corporateAuthorization = `Bearer test.${corporateAudience}.credential`;
const issuer = "https://oidc.example.test";
const gatewayKey = "f".repeat(43);

const fileAudience = Buffer.from(JSON.stringify({ aud: "guild-hosted-files" })).toString("base64url");
const fileAuthorization = `Bearer test.${fileAudience}.credential`;
const identity = protobuf.parse(`
  syntax = "proto3";
  message Agent { string namespace = 1; string name = 2; }
  message Identity { Agent agent = 1; string session_id = 2; }
`).root.lookupType("Identity");

describe("paired Project execution", () => {
  const grpc = new Server();
  const app = Fastify();
  installErrorHandling(app);
  const dispatch = vi.fn(async () => ({ content: "/fixture/project", is_error: false, meta: null, images: [] }));
  const claim = vi.fn<(...args: unknown[]) => Promise<boolean>>();
  const activeMember = vi.fn();
  const bySubject = vi.fn();
  const exchangeMcpToken = vi.fn();
  const requireAccess = vi.fn();
  const listConnections = vi.fn();
  const connectionHeaders = vi.fn();
  const orgReach = vi.fn();
  const audit = vi.fn();
  const putAttachment = vi.fn(async () => {});
  const createAgentFile = vi.fn(async (input: { id: string; filename: string }, persist: () => Promise<void>) => {
    await persist();
    return input;
  });
  let port: number;

  beforeAll(async () => {
    grpc.addService({
      resolve: {
        path: "/kagent.api.v1.AgentIdentityService/ResolveAgentIdentity",
        requestStream: false,
        responseStream: false,
        requestSerialize: () => Buffer.alloc(0),
        requestDeserialize: () => ({}),
        responseSerialize: (value: object) => Buffer.from(identity.encode(value).finish()),
        responseDeserialize: (bytes: Buffer) => identity.decode(bytes),
      },
    }, {
      resolve: (call: ServerUnaryCall<object, object>, callback: sendUnaryData<object>) => {
        if (![authorization, personalAuthorization, orgAuthorization, sharedAuthorization, corporateAuthorization, fileAuthorization].includes(String(call.metadata.get("authorization")[0]))) {
          callback({ code: 16 });
          return;
        }
        callback(null, { agent: { namespace: "kagent", name: "fixture" }, sessionId });
      },
    });
    port = await new Promise((resolve, reject) => {
      grpc.bindAsync("127.0.0.1:0", ServerCredentials.createInsecure(), (error, boundPort) =>
        error ? reject(error) : resolve(boundPort));
    });
    registerHostedAttachmentRoutes(app, {
      config: { kagent: { url: `http://127.0.0.1:${port}` } },
      identity: { getUser: async (userId: string) => ({ id: userId }) },
      agents: { requireAccess },
      chats: { activeMemberForSession: activeMember },
      attachments: { get: async () => ({
        id: sessionId, org_id: "org", chat_id: "chat", filename: "fixture.bin",
      }) },
      objects: { getStream: async () => Readable.from([Buffer.from([255, 0, 42])]) },
    } as unknown as Parameters<typeof registerHostedAttachmentRoutes>[1]);
    registerMachineTools(app, {
      config: { allowShellTools: true, execPolicyRulesPath: null, kagent: { url: `http://127.0.0.1:${port}` } },
      identity: { getUser: async () => ({ id: "member" }) },
      agents: { requireAccess: async () => ({ agent: { status: "active" } }) },
      chats: {
        machineProjectForSession: async (id: string, namespace: string, agent: string) => {
          if (id !== sessionId || namespace !== "kagent" || agent !== "fixture") return undefined;
          return {
            chat_id: "chat", user_id: "member", org_id: "org", agent_id: "agent",
            machine_id: "machine", folder: "/fixture/project", task_id: "task", write_bound: true,
          };
        },
      },
      threads: { claimKagentDispatch: claim },
      machineDispatch: { dispatch },
    } as unknown as Parameters<typeof registerMachineTools>[1]);
    registerPersonalMcpTools(app, {
      config: { mcpGateway: "http://gateway.example.test", kagent: { url: `http://127.0.0.1:${port}` } },
      masterKey: () => Buffer.alloc(32),
      identity: { getUser: async (userId: string) => ({ id: userId }) },
      agents: { requireAccess },
      chats: { activeMemberForSession: activeMember },
      userMcp: { listEnabled: listConnections, connectionHeaders },
      threads: { claimKagentDispatch: claim },
    } as unknown as Parameters<typeof registerPersonalMcpTools>[1]);
    registerOrgMcpTools(app, {
      config: { oidc: { issuer, mcpExchange: { audience: "fixture-mcp", gatewayKey } }, mcpGateway: "http://gateway.example.test", kagent: { url: `http://127.0.0.1:${port}`, hostedFilesOrigin: "http://files.example.test" } },
      masterKey: () => Buffer.alloc(32),
      idpRecheck: { exchangeMcpToken },
      identity: { findByOidcSubject: bySubject, getUser: async (userId: string) => ({ id: userId, role: "member", email: "user@example.test" }) },
      agents: { requireAccess },
      chats: { activeMemberForSession: activeMember },
      threads: { claimKagentDispatch: claim },
      events: { emit: audit },
      attachments: { createAgentFile },
      objects: { put: putAttachment },
      integrationSecrets: { resolve: async () => [] },
    } as unknown as Parameters<typeof registerOrgMcpTools>[1], { chatAgentReach: orgReach });

  });

  afterAll(async () => {
    await app.close();
    grpc.forceShutdown();
  });

  async function execute(command: string, token = authorization) {
    return app.inject({
      method: "POST",
      url: "/api/v1/internal/machine-tools",
      headers: { authorization: token, accept: "application/json, text/event-stream" },
      payload: {
        jsonrpc: "2.0", id: 1, method: "tools/call", params: { name: "project_execute", arguments: { command } },
      },
    });
  }

  it("downloads original attachment bytes only for the verified Actor of the same active Thread", async () => {
    requireAccess.mockResolvedValue({ agent: { status: "active" } });
    const fetchAttachment = (token: string) => app.inject({
      method: "GET", url: `/api/v1/internal/hosted-files/${sessionId}`, headers: { authorization: token },
    });
    activeMember.mockResolvedValue({ user_id: "member", org_id: "org", agent_id: "agent", chat_id: "other" });
    expect((await fetchAttachment(personalAuthorization)).statusCode).toBe(401);
    expect((await fetchAttachment(fileAuthorization)).statusCode).toBe(404);
    activeMember.mockResolvedValue({ user_id: "member", org_id: "org", agent_id: "agent", chat_id: "chat" });
    const downloaded = await fetchAttachment(fileAuthorization);
    expect(downloaded.statusCode).toBe(200);
    expect(downloaded.rawPayload).toEqual(Buffer.from([255, 0, 42]));
    expect(downloaded.headers["cache-control"]).toBe("no-store");
    activeMember.mockReset();
    requireAccess.mockReset();
  });

  it("binds the corporate principal to the verified Actor's active Member", async () => {
    const bind = (authorization: string, subject = "member-subject", corporateIssuer = issuer) => app.inject({
      method: "POST", url: "/api/v1/internal/org-mcp/actor-identity",
      headers: { authorization }, payload: { issuer: corporateIssuer, subject },
    });
    try {
      expect((await bind(sharedAuthorization)).statusCode).toBe(401);
      expect((await bind(corporateAuthorization.replace("credential", "untrusted"))).statusCode).toBe(401);
      expect((await bind(corporateAuthorization, "member-subject", "https://other.example.test")).statusCode).toBe(403);
      activeMember.mockResolvedValue(undefined);
      expect((await bind(corporateAuthorization)).statusCode).toBe(403);
      activeMember.mockResolvedValue({ user_id: "member", org_id: "org", agent_id: "agent", task_id: "task" });
      requireAccess.mockResolvedValue({ agent: { status: "active" } });
      bySubject.mockResolvedValueOnce({ id: "different-member" }).mockResolvedValueOnce(null).mockResolvedValueOnce({ id: "member" });
      expect((await bind(corporateAuthorization, "wrong-member-subject")).statusCode).toBe(403);
      expect((await bind(corporateAuthorization, "unbound-subject")).statusCode).toBe(403);
      const accepted = await bind(corporateAuthorization);
      expect(accepted.statusCode).toBe(200);
      expect(accepted.headers["cache-control"]).toBe("no-store");
      expect(accepted.json()).toEqual({
        actor_session_id: sessionId, actor_agent_namespace: "kagent", actor_agent_name: "fixture", member_id: "member",
      });
      expect(bySubject).toHaveBeenLastCalledWith("org", issuer, "member-subject");
    } finally {
      bySubject.mockReset();
      activeMember.mockReset();
      requireAccess.mockReset();
    }
  });

  it("exchanges only for the trusted gateway and live Actor", async () => {
    const exchange = (authorization: string, key?: string) => app.inject({
      method: "POST", url: "/api/v1/internal/org-mcp/exchange",
      headers: { authorization, ...(key ? { "x-guild-mcp-gateway": key } : {}) },
    });
    try {
      expect((await exchange(corporateAuthorization)).statusCode).toBe(401);
      expect((await exchange(corporateAuthorization, "x".repeat(43))).statusCode).toBe(401);
      expect((await exchange(sharedAuthorization, gatewayKey)).statusCode).toBe(401);
      activeMember.mockResolvedValue(undefined);
      expect((await exchange(corporateAuthorization, gatewayKey)).statusCode).toBe(403);
      expect(exchangeMcpToken).not.toHaveBeenCalled();
      activeMember.mockResolvedValue({ user_id: "member", org_id: "org", agent_id: "agent", task_id: "task" });
      requireAccess.mockResolvedValue({ agent: { status: "active" } });
      exchangeMcpToken.mockResolvedValueOnce(undefined).mockResolvedValueOnce("fixture-access-token");
      expect((await exchange(corporateAuthorization, gatewayKey)).statusCode).toBe(503);
      const response = await exchange(corporateAuthorization, gatewayKey);
      expect(response.statusCode).toBe(200);
      expect(response.headers["cache-control"]).toBe("no-store");
      expect(response.json()).toEqual({ access_token: "fixture-access-token" });
      expect(exchangeMcpToken).toHaveBeenLastCalledWith(expect.objectContaining({id:"member"}));
    } finally {
      exchangeMcpToken.mockReset();
      activeMember.mockReset();
      requireAccess.mockReset();
    }
  });

  it("checks static policy and consumes the exact approval before dispatch", async () => {
    expect((await execute("pwd", "Bearer member-token")).statusCode).toBe(401);
    const denied = await execute("shutdown");
    expect(denied.statusCode, denied.body).toBe(200);
    expect(denied.json()).toMatchObject({ result: { isError: true } });
    expect(claim).not.toHaveBeenCalled();
    expect(dispatch).not.toHaveBeenCalled();

    claim.mockResolvedValueOnce(true).mockResolvedValue(false);
    const accepted = await execute("pwd");
    expect(accepted.json().result).toMatchObject({ isError: false, content: [{ text: "/fixture/project" }] });
    expect(claim).toHaveBeenCalledWith("chat", "task", "project_execute", '{"command":"pwd"}');
    expect(dispatch).toHaveBeenCalledWith(expect.objectContaining({
      name: "execute", machineId: "machine", workdir: "/fixture/project",
      args: { command: "pwd", timeout_ms: 10_000 },
    }), expect.any(AbortSignal));

    expect((await execute("pwd")).json().result.isError).toBe(true);
    expect(dispatch).toHaveBeenCalledTimes(1);
  });

  it("exposes only enabled connection names to the Thread's current Member", async () => {
    const list = (token: string) => app.inject({
      method: "POST",
      url: "/api/v1/internal/personal-mcp",
      headers: { authorization: token, accept: "application/json, text/event-stream" },
      payload: {
        jsonrpc: "2.0", id: 1, method: "tools/call",
        params: { name: "personal_mcp_list_connections", arguments: {} },
      },
    });
    expect((await list(authorization)).statusCode).toBe(401);
    expect(activeMember).not.toHaveBeenCalled();

    activeMember.mockResolvedValueOnce(undefined).mockResolvedValue({
      org_id: "org", user_id: "member", agent_id: "agent",
    });
    expect((await list(personalAuthorization)).json().result.isError).toBe(true);
    requireAccess.mockRejectedValueOnce(new Error("revoked")).mockResolvedValue({ agent: { status: "active" } });
    expect((await list(personalAuthorization)).json().result.isError).toBe(true);
    expect(listConnections).not.toHaveBeenCalled();

    listConnections.mockResolvedValue([{ name: "fixture", url: "https://example.test/mcp", headers_enc: "fixture secret" }]);
    const allowed = await list(personalAuthorization);
    expect(allowed.json().result).toMatchObject({ content: [{ text: '["fixture"]' }] });
    expect(allowed.body).not.toContain("example.test");
    expect(allowed.body).not.toContain("fixture secret");
    expect(activeMember).toHaveBeenCalledWith(sessionId, "kagent", "fixture");
    expect(requireAccess).toHaveBeenCalledWith({ id: "member" }, "agent", "use");
    expect(listConnections).toHaveBeenCalledExactlyOnceWith("org", "member");
  });

  it("describes and calls a Member connection through its exact gateway route", async () => {
    const endpoint = "https://connector.example.test/mcp";
    const route = "http://gateway.example.test/connectors/" + createHash("sha256").update(endpoint).digest("hex");
    activeMember.mockResolvedValue({ chat_id: "chat", task_id: "task", org_id: "org", user_id: "member", agent_id: "agent" });
    claim.mockClear().mockResolvedValue(false);
    requireAccess.mockResolvedValue({ agent: { status: "active" } });
    listConnections.mockResolvedValue([{ id: "fixture", name: "fixture", url: endpoint, oauth_enc: null, updated_at: "first" }]);
    const calls: unknown[] = [];
    connectionHeaders.mockResolvedValue({ authorization: "Bearer fixture", Host: "override.example.test" });
    const upstream = vi.spyOn(globalThis, "fetch").mockImplementation(async (url, opts) => {
      expect(url).toBe(route);
      expect(opts?.redirect).toBe("error");
      const headers = new Headers(opts?.headers);
      expect(headers.get("authorization")).toBe("Bearer fixture");
      expect(headers.has("host")).toBe(false);
      const { method, id, params } = JSON.parse(String(opts?.body));
      if (method === "tools/call") {
        calls.push(params);
        return Response.json({ jsonrpc: "2.0", id, result: { content: [{ type: "text", text: "Fixture result" }] } });
      }
      if (method === "notifications/initialized") return new Response(null, { status: 202 });
      const result = method === "initialize"
        ? { serverInfo: { name: "fixture" }, instructions: "Fixture usage guide" }
        : { tools: [{ name: "sample", inputSchema: { type: "object" } }] };
      return Response.json({ jsonrpc: "2.0", id, result });
    });
    const tool = (name: string, args: Record<string, unknown>) => app.inject({
      method: "POST",
      url: "/api/v1/internal/personal-mcp",
      headers: { authorization: personalAuthorization, accept: "application/json, text/event-stream" },
      payload: {
        jsonrpc: "2.0", id: 1, method: "tools/call",
        params: { name, arguments: args },
      },
    });
    const describe = (connection: string) => tool("personal_mcp_describe_connection", { connection });
    try {
      expect((await describe("unknown")).json().result.isError).toBe(true);
      expect(upstream).not.toHaveBeenCalled();
      const result = (await describe("fixture")).json().result;
      expect(result.isError).toBe(false);
      expect(JSON.parse(result.content[0].text)).toMatchObject({
        instructions: "Fixture usage guide", tools: [{ name: "sample" }],
      });
      expect(upstream).toHaveBeenCalledTimes(3);
      const input = { connection: "fixture", connection_ref: JSON.parse(result.content[0].text).connection_ref, tool: "sample", args: { b: 2, a: 1 } };
      const invoke = (ref: string) => tool("personal_mcp_call", { ...input, connection_ref: ref });
      expect((await invoke("0".repeat(64))).json().result.isError).toBe(true);
      expect(claim).not.toHaveBeenCalled();
      expect((await invoke(input.connection_ref)).json().result.isError).toBe(true);
      expect(upstream).toHaveBeenCalledTimes(3);

      claim.mockResolvedValueOnce(true);
      expect((await invoke(input.connection_ref)).json().result).toMatchObject({
        isError: false, content: [{ text: "Fixture result" }],
      });
      expect(claim).toHaveBeenLastCalledWith("chat", "task", "personal_mcp_call",
        JSON.stringify({ args: { a: 1, b: 2 }, connection: "fixture", connection_ref: input.connection_ref, tool: "sample" }));
      expect((await invoke(input.connection_ref)).json().result.isError).toBe(true);
      expect(calls).toEqual([{ name: "sample", arguments: { a: 1, b: 2 } }]);
    } finally {
      upstream.mockRestore();
    }
  });

  it("honors hosted Agent integration ceilings, impersonation policy, and exact approval", async () => {
    const turn: plugins.IntegrationTurn = {
      slug: "fixture", kind: "fixture", description: "Fixture", guide: null,
      rowConfig: { mcp: { url: "https://connector.example.test/mcp" } }, secretNames: [], identityKey: "email",
      tools: [
        { raw: "read", class: "read", spec: { name: "fixture_read", description: "", parameters: {} } },
        { raw: "write", class: "write", spec: { name: "fixture_write", description: "", parameters: {} } },
        { raw: "manage", class: "admin", spec: { name: "fixture_manage", description: "", parameters: {} } },
      ],
    };
    activeMember.mockResolvedValue({ chat_id: "chat", task_id: "task", org_id: "org", user_id: "member", agent_id: "agent" });
    requireAccess.mockResolvedValue({ agent: { status: "active", is_personal: false } });
    orgReach.mockResolvedValue({ entries: [{ slug: "fixture", ceiling: "read" }] });
    claim.mockClear().mockResolvedValue(false);
    const discover = vi.spyOn(plugins, "resolveIntegrations").mockResolvedValue([turn]);
    const traceparent = "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01";
    const upstream = vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, opts) => {
      expect(new Headers(opts?.headers).get("x-guild-acting-as")).toBe("user@example.test");
      expect(new Headers(opts?.headers).get("traceparent")).toBe(traceparent);
      const { method, id } = JSON.parse(String(opts?.body));
      if (method === "notifications/initialized") return new Response(null, { status: 202 });
      const result = method === "initialize" ? { serverInfo: { name: "fixture" } }
        : { content: [{ type: "text", text: "organization result" }] };
      return Response.json({ jsonrpc: "2.0", id, result });
    });
    const invoke = (name: string, args: Record<string, unknown>, authorization = orgAuthorization) => app.inject({
      method: "POST",
      url: "/api/v1/internal/org-mcp",
      headers: { authorization, traceparent, accept: "application/json, text/event-stream" },
      payload: { jsonrpc: "2.0", id: 1, method: "tools/call", params: { name, arguments: args } },
    });
    try {
      expect((await invoke("org_mcp_describe_connection", { integration: "fixture" }, personalAuthorization)).statusCode).toBe(401);
      expect((await invoke("org_mcp_describe_connection", { integration: "denied" })).json().result.isError).toBe(true);
      expect(discover).not.toHaveBeenCalled();
      const described = (await invoke("org_mcp_describe_connection", { integration: "fixture" })).json().result;
      const descriptor = JSON.parse(described.content[0].text);
      expect(descriptor.tools.map((tool: { name: string }) => tool.name)).toEqual(["read"]);
      const input = { integration: "fixture", integration_ref: descriptor.integration_ref, tool: "read", args: {} };
      expect((await invoke("org_mcp_call", { ...input, tool: "write" })).json().result.isError).toBe(true);
      discover.mockResolvedValueOnce([{ ...turn, impersonated: true }]);
      expect((await invoke("org_mcp_call", input)).json().result.isError).toBe(true);
      expect(claim).not.toHaveBeenCalled();
      expect((await invoke("org_mcp_call", input)).json().result.isError).toBe(true);
      expect(upstream).not.toHaveBeenCalled();

      claim.mockResolvedValueOnce(true);
      expect((await invoke("org_mcp_call", input)).json().result).toMatchObject({
        isError: false, content: [{ text: "organization result" }],
      });
      expect(claim).toHaveBeenLastCalledWith("chat", "task", "org_mcp_call",
        JSON.stringify({ args: {}, integration: "fixture", integration_ref: descriptor.integration_ref, tool: "read" }));
      expect(audit).toHaveBeenCalledWith("org", "integration.tool_called", expect.objectContaining({ via: "hosted", ok: true }));
      activeMember.mockResolvedValue({
        chat_id: "chat", task_id: "task", org_id: "org", user_id: "member", agent_id: "agent", command_id: sessionId,
      });
      const bytes = Buffer.from([255, 0, 42]);
      upstream.mockImplementation(async (_url, opts) => {
        const { method, id } = JSON.parse(String(opts?.body));
        if (method === "notifications/initialized") return new Response(null, { status: 202 });
        const result = method === "initialize" ? { serverInfo: { name: "fixture" } } : { content: [{
          type: "resource", resource: { uri: "file:///reports/fixture.bin", blob: bytes.toString("base64"), mimeType: "application/octet-stream" },
        }] };
        return Response.json({ jsonrpc: "2.0", id, result });
      });
      expect((await invoke("org_mcp_call", input)).json().result.isError).toBe(true);
      expect(createAgentFile).not.toHaveBeenCalled();
      claim.mockResolvedValueOnce(true);
      const file = (await invoke("org_mcp_call", input)).json().result;
      const result = JSON.parse(file.content[0].text);
      expect(result).toMatchObject({ filename: "fixture.bin", requested_path: "fixture.bin" });
      expect(result.download_url).toBe("http://files.example.test/api/v1/internal/hosted-files/" + result.attachment_id);
      expect(createAgentFile).toHaveBeenCalledWith(expect.objectContaining({
        id: result.attachment_id, chatId: "chat", orgId: "org", authorId: "agent", commandId: sessionId, sizeBytes: 3,
      }), expect.any(Function));
      expect(putAttachment).toHaveBeenCalledWith("attachments/org/" + result.attachment_id + "/fixture.bin", bytes, expect.any(AbortSignal));

      const authorize = (tool: string, token = sharedAuthorization, integration = "fixture") => app.inject({
        method: "POST", url: "/api/v1/internal/org-mcp/authorize", headers: { authorization: token },
        payload: { integration, tool, args: { z: 1, a: 2 } },
      });
      upstream.mockClear();
      claim.mockClear();
      expect((await authorize("fixture_read", orgAuthorization)).statusCode).toBe(401);
      expect((await authorize("fixture_read", sharedAuthorization, "denied")).statusCode).toBe(403);
      expect((await authorize("fixture_write")).statusCode).toBe(403);
      expect(claim).not.toHaveBeenCalled();
      expect((await authorize("fixture_read")).statusCode).toBe(403);
      claim.mockResolvedValueOnce(true);
      const decision = await authorize("fixture_read");
      expect(decision.statusCode).toBe(200);
      expect(decision.json()).toEqual({ acting_as: "user@example.test", command_id: sessionId });
      expect(decision.headers["cache-control"]).toBe("no-store");
      expect(claim).toHaveBeenLastCalledWith("chat", "task", "org_mcp_call", '{"a":2,"z":1}', "fixture_read");
      expect(upstream).not.toHaveBeenCalled();
    } finally {
      upstream.mockRestore();
      discover.mockRestore();
    }
  });

});
