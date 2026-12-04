import { Client, credentials, Metadata } from "@grpc/grpc-js";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { WebStandardStreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/webStandardStreamableHttp.js";
import type { FastifyInstance } from "fastify";
import protobuf from "protobufjs";
import type { AgentStore } from "../../agents/store.js";
import type { ChatsCtx, IdentityCtx } from "../route-contexts.js";
import { isUuid } from "../time.js";

const resolveIdentity = "/kagent.api.v1.AgentIdentityService/ResolveAgentIdentity";

// Fields used from kagent.api.v1.ResolveAgentIdentityResponse. Protobuf
// deliberately skips unneeded fields such as the Agent's labels.
const identityResponse = protobuf.parse(`
  syntax = "proto3";
  message AgentIdentity {
    string namespace = 1;
    string name = 2;
  }
  message ResolveAgentIdentityResponse {
    AgentIdentity agent = 1;
    string session_id = 2;
  }
`).root.lookupType("ResolveAgentIdentityResponse");

interface ActorIdentity {
  sessionId: string;
  agent: { namespace: string; name: string };
}

export async function activeActorMember(
  ctx: Pick<ChatsCtx, "chats"> & Pick<IdentityCtx, "identity"> & { agents: Pick<AgentStore, "requireAccess"> },
  actor: ActorIdentity,
) {
  const scope = await ctx.chats.activeMemberForSession(actor.sessionId, actor.agent.namespace, actor.agent.name);
  if (!scope) return undefined;
  try {
    const member = await ctx.identity.getUser(scope.user_id);
    const { agent } = await ctx.agents.requireAccess(member, scope.agent_id, "use");
    return agent.status === "active" ? { scope, member, agent } : undefined;
  } catch {
    return undefined;
  }
}

export function mcpText(value: unknown, isError = false) {
  return { isError, content: [{ type: "text" as const, text: typeof value === "string" ? value : JSON.stringify(value) }] };
}

async function authenticateActor(client: Client, audience: string, authorization: string | undefined): Promise<ActorIdentity | null> {
  if (!authorization?.startsWith("Bearer ") || authorization.length > 8192) return null;
  try {
    const payload = authorization.slice(7).split(".")[1];
    if (!payload) return null;
    const { aud } = JSON.parse(Buffer.from(payload, "base64url").toString("utf8")) as { aud: unknown };
    if (aud !== audience && !(Array.isArray(aud) && aud.includes(audience))) return null;
    const metadata = new Metadata();
    metadata.set("authorization", authorization);
    // The controller verifies the complete credential and resolves its live
    // Agent and Session. The decoded audience alone authorizes nothing.
    const actor = await new Promise<ActorIdentity | undefined>((resolve) => {
      client.makeUnaryRequest<null, ActorIdentity>(
        resolveIdentity, () => Buffer.alloc(0),
        (body) => identityResponse.decode(body) as unknown as ActorIdentity,
        null, metadata, { deadline: Date.now() + 4_000 },
        (error, response) => resolve(error ? undefined : response),
      );
    });
    return actor?.agent?.namespace && actor.agent.name && isUuid(actor.sessionId) ? actor : null;
  } catch {
    return null;
  }
}

export function actorAuthenticator(app: FastifyInstance, controllerUrl: string, audience: string) {
  const controller = new URL(controllerUrl);
  const grpc = new Client(
    controller.host,
    controller.protocol === "https:" ? credentials.createSsl() : credentials.createInsecure(),
  );
  app.addHook("onClose", async () => grpc.close());
  return (authorization: string | undefined) => authenticateActor(grpc, audience, authorization);
}

export function registerActorMcp(
  app: FastifyInstance,
  options: { controllerUrl: string; audience: string; path: string; name: string; bodyLimit: number },
  configure: (server: McpServer, actor: ActorIdentity, traceparent?: string) => void,
): void {
  const { controllerUrl, audience, path, name, bodyLimit } = options;
  const authenticate = actorAuthenticator(app, controllerUrl, audience);
  app.post(path, { bodyLimit }, async (req, reply) => {
    const actor = await authenticate(req.headers.authorization);
    if (actor === null) return reply.code(401).send({ error: "Actor identity required" });
    const server = new McpServer({ name, version: "1.0.0" });
    const transport = new WebStandardStreamableHTTPServerTransport({ enableJsonResponse: true });
    try {
      const traceparent = req.headers.traceparent;
      configure(server, actor, typeof traceparent === "string"
        && /^00-(?!0{32}-)[a-f0-9]{32}-(?!0{16}-)[a-f0-9]{16}-[a-f0-9]{2}$/.test(traceparent)
        ? traceparent : undefined);
      await server.connect(transport);
      const response = await transport.handleRequest(new Request(
        `http://guild${path}`,
        { method: "POST", headers: new Headers(req.headers as Record<string, string>) },
      ), { parsedBody: req.body });
      for (const [key, value] of response.headers) reply.header(key, value);
      return reply.code(response.status).send(response.body === null ? undefined : await response.text());
    } finally {
      await server.close();
    }
  });
}
