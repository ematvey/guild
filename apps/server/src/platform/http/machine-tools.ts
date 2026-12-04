import { Client, credentials, Metadata } from "@grpc/grpc-js";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { WebStandardStreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/webStandardStreamableHttp.js";
import type { FastifyInstance } from "fastify";
import protobuf from "protobufjs";
import type { AgentStore } from "../../agents/store.js";
import type { ChatsCtx, IdentityCtx } from "../route-contexts.js";
import { isUuid } from "../time.js";

const AUDIENCE = "guild-machine-tools";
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

async function authenticateActor(client: Client, authorization: string | undefined): Promise<ActorIdentity | null> {
  if (!authorization?.startsWith("Bearer ") || authorization.length > 8192) return null;
  try {
    const payload = authorization.slice(7).split(".")[1];
    if (!payload) return null;
    const { aud } = JSON.parse(Buffer.from(payload, "base64url").toString("utf8")) as { aud: unknown };
    if (aud !== AUDIENCE && !(Array.isArray(aud) && aud.includes(AUDIENCE))) return null;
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

export function registerMachineTools(
  app: FastifyInstance,
  ctx: Pick<IdentityCtx, "config" | "identity"> & Pick<ChatsCtx, "chats" | "machineDispatch">
    & { agents: Pick<AgentStore, "requireAccess"> },
): void {
  const controller = new URL(ctx.config.kagent.url);
  const grpc = new Client(
    controller.host,
    controller.protocol === "https:" ? credentials.createSsl() : credentials.createInsecure(),
  );
  app.addHook("onClose", async () => grpc.close());

  app.post("/api/v1/internal/machine-tools", { bodyLimit: 32_768 }, async (req, reply) => {
    const actor = await authenticateActor(grpc, req.headers.authorization);
    if (actor === null) return reply.code(401).send({ error: "Actor identity required" });
    const server = new McpServer({ name: "guild-machine", version: "1.0.0" });
    const transport = new WebStandardStreamableHTTPServerTransport({ enableJsonResponse: true });
    server.registerTool("project_status", {
      description: "Check whether the Project folder bound to this Thread is available on the paired machine.",
      annotations: { readOnlyHint: true, destructiveHint: false, idempotentHint: true },
    }, async () => {
      const project = await ctx.chats.machineProjectForSession(actor.sessionId, actor.agent.namespace, actor.agent.name);
      const response = (text: string, isError = false) => ({
        content: [{ type: "text" as const, text }],
        isError,
      });
      if (!project) return response("No active machine Project is available for this Thread.", true);
      let active = false;
      try {
        const member = await ctx.identity.getUser(project.user_id);
        const { agent } = await ctx.agents.requireAccess(member, project.agent_id, "use");
        active = agent.status === "active";
      } catch {
        return response("The Thread no longer has Agent access.", true);
      }
      if (!active) return response("The Agent is inactive.", true);

      const outcome = await ctx.machineDispatch.dispatch({
        machineId: project.machine_id,
        orgId: project.org_id,
        chatId: project.chat_id,
        name: "fs.stat_v1",
        args: { path: "." },
        workdir: project.folder,
        timeoutMs: 8_000,
      });
      if (outcome.is_error) return response("The paired machine could not check the Project folder.", true);
      let stat: { exists?: boolean; kind?: string };
      try {
        stat = JSON.parse(outcome.content) ?? {};
      } catch {
        return response("The paired machine returned an invalid Project status.", true);
      }
      return response(stat.exists === true && stat.kind === "directory"
        ? "Project folder available on the paired machine."
        : "Project folder unavailable on the paired machine.");
    });
    try {
      await server.connect(transport);
      const response = await transport.handleRequest(new Request(
        "http://guild/api/v1/internal/machine-tools",
        { method: "POST", headers: new Headers(req.headers as Record<string, string>) },
      ), { parsedBody: req.body });
      for (const [key, value] of response.headers) reply.header(key, value);
      return reply.code(response.status).send(response.body === null ? undefined : await response.text());
    } finally {
      await server.close();
    }
  });
}
