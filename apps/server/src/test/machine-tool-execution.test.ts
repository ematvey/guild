import { Readable } from "node:stream";
import { Server, ServerCredentials, type ServerUnaryCall, type sendUnaryData } from "@grpc/grpc-js";
import Fastify from "fastify";
import protobuf from "protobufjs";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { installErrorHandling } from "../platform/http/error.js";
import { registerMachineTools } from "../platform/http/machine-tools.js";
import { registerHostedAttachmentRoutes } from "../platform/http/attachments.js";

const sessionId = "00000000-0000-4000-8000-000000000001";
const audience = Buffer.from(JSON.stringify({ aud: ["guild-machine-tools"] })).toString("base64url");
const authorization = `Bearer test.${audience}.credential`;
const otherAudience = Buffer.from(JSON.stringify({ aud: "other-mcp" })).toString("base64url");
const otherAuthorization = `Bearer test.${otherAudience}.credential`;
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
  const requireAccess = vi.fn();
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
        if (![authorization, otherAuthorization, fileAuthorization].includes(String(call.metadata.get("authorization")[0]))) {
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
    expect((await fetchAttachment(otherAuthorization)).statusCode).toBe(401);
    expect((await fetchAttachment(fileAuthorization)).statusCode).toBe(404);
    activeMember.mockResolvedValue({ user_id: "member", org_id: "org", agent_id: "agent", chat_id: "chat" });
    const downloaded = await fetchAttachment(fileAuthorization);
    expect(downloaded.statusCode).toBe(200);
    expect(downloaded.rawPayload).toEqual(Buffer.from([255, 0, 42]));
    expect(downloaded.headers["cache-control"]).toBe("no-store");
    activeMember.mockReset();
    requireAccess.mockReset();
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
});
