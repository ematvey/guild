import { Client, credentials, Metadata } from "@grpc/grpc-js";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { WebStandardStreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/webStandardStreamableHttp.js";
import type { FastifyInstance } from "fastify";
import protobuf from "protobufjs";
import { z } from "zod";
import { evaluateExecute, execPolicy } from "../../execpolicy/matcher.js";
import type { AgentStore } from "../../agents/store.js";
import type { ChatsCtx, IdentityCtx } from "../route-contexts.js";
import { sortedJson } from "../domain/json.js";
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
  ctx: Pick<IdentityCtx, "config" | "identity"> & Pick<ChatsCtx, "chats" | "machineDispatch" | "threads">
    & { agents: Pick<AgentStore, "requireAccess"> },
): void {
  const controller = new URL(ctx.config.kagent.url);
  const grpc = new Client(
    controller.host,
    controller.protocol === "https:" ? credentials.createSsl() : credentials.createInsecure(),
  );
  app.addHook("onClose", async () => grpc.close());
  const policy = ctx.config.allowShellTools ? execPolicy(ctx.config.execPolicyRulesPath ?? undefined) : null;

  app.post("/api/v1/internal/machine-tools", { bodyLimit: 512 * 1024 }, async (req, reply) => {
    const actor = await authenticateActor(grpc, req.headers.authorization);
    if (actor === null) return reply.code(401).send({ error: "Actor identity required" });
    const server = new McpServer({ name: "guild-machine", version: "1.0.0" });
    const transport = new WebStandardStreamableHTTPServerTransport({ enableJsonResponse: true });
    const response = (text: string, isError = false) => ({
      content: [{ type: "text" as const, text }],
      isError,
    });
    const dispatch = async (
      name: "fs.stat_v1" | "fs.read_project_v1" | "fs.write_project_v1" | "execute",
      args: Record<string, string>,
      signal: AbortSignal,
    ): Promise<{ error: string } | { value: unknown }> => {
      const project = await ctx.chats.machineProjectForSession(actor.sessionId, actor.agent.namespace, actor.agent.name);
      if (!project) return { error: "No active machine Project is available for this Thread." };
      try {
        const member = await ctx.identity.getUser(project.user_id);
        const { agent } = await ctx.agents.requireAccess(member, project.agent_id, "use");
        if (agent.status !== "active") return { error: "The Agent is inactive." };
      } catch {
        return { error: "The Thread no longer has Agent access." };
      }
      if (name === "execute") {
        if (!policy) return { error: "Paired-machine execution is disabled for this deployment." };
        const decision = evaluateExecute(policy, args);
        if (decision.kind === "deny") return { error: decision.reason };
      }
      if (name === "fs.write_project_v1" || name === "execute") {
        signal.throwIfAborted();
        const tool = name === "execute" ? "project_execute" : "project_write_text";
        if (!project.write_bound || !await ctx.threads.claimMachineDispatch(
          project.chat_id, project.task_id, tool, JSON.stringify(sortedJson(args)),
        )) return { error: "This operation needs a new approval for this Project and these arguments." };
      }
      const outcome = await ctx.machineDispatch.dispatch({
        machineId: project.machine_id,
        orgId: project.org_id,
        chatId: project.chat_id,
        name,
        args: name === "execute" ? { ...args, timeout_ms: 10_000 } : args,
        workdir: project.folder,
        timeoutMs: name === "execute" ? 12_000 : 8_000,
      }, signal);
      if (outcome.is_error) return { error: "The paired machine could not complete this Project request." };
      if (name === "execute") return { value: outcome.content.slice(0, 32_768) };
      try {
        return { value: JSON.parse(outcome.content) as unknown };
      } catch {
        return { error: "The paired machine returned an invalid result." };
      }
    };
    const readOnly = { readOnlyHint: true, destructiveHint: false, idempotentHint: true };
    server.registerTool("project_status", {
      description: "Check whether the Project folder bound to this Thread is available on the paired machine.",
      annotations: readOnly,
    }, async ({ signal }) => {
      const result = await dispatch("fs.stat_v1", { path: "." }, signal);
      if ("error" in result) return response(result.error, true);
      const stat = z.object({ exists: z.boolean(), kind: z.string().optional() }).safeParse(result.value);
      if (!stat.success) return response("The paired machine returned an invalid Project status.", true);
      return response(stat.data.exists && stat.data.kind === "directory"
        ? "Project folder available on the paired machine."
        : "Project folder unavailable on the paired machine.");
    });
    const projectPath = z.string().min(1).max(1024).refine((path) =>
      !/[:\0]/.test(path) && path.split(/[\\/]/).every((part) => part !== "" && part !== ".."),
      "Expected a path relative to the Project folder");
    server.registerTool("project_read_text", {
      description: "Read a UTF-8 file of at most 64 KiB in the Project folder on the paired machine.",
      inputSchema: { path: projectPath },
      annotations: readOnly,
    }, async ({ path }, { signal }) => {
      const result = await dispatch("fs.read_project_v1", { path }, signal);
      if ("error" in result) return response(result.error, true);
      const data = z.object({ data_b64: z.base64().max(87_384) }).safeParse(result.value);
      if (!data.success) return response("The paired machine returned an invalid file.", true);
      const bytes = Buffer.from(data.data.data_b64, "base64");
      if (bytes.length > 64 * 1024 || bytes.includes(0)) return response("This file exceeds the text read limits.", true);
      try {
        return response(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
      } catch {
        return response("This file is not valid UTF-8.", true);
      }
    });
    server.registerTool("project_write_text", {
      description: "Write up to 64 KiB of UTF-8 text to a Project file on the paired machine after approval.",
      inputSchema: { path: projectPath, content: z.string().max(64 * 1024).refine(
        (text) => Buffer.byteLength(text) <= 64 * 1024 && !text.includes("\0"),
        "Expected at most 64 KiB of text",
      ) },
      annotations: { readOnlyHint: false, destructiveHint: true, idempotentHint: false },
    }, async ({ path, content }, { signal }) => {
      const result = await dispatch("fs.write_project_v1", { path, content }, signal);
      if ("error" in result) return response(result.error, true);
      return response("Project file written.");
    });
    if (policy) {
      server.registerTool("project_execute", {
        description: "Run an approved command using the Project folder as the working directory on the paired machine. The command runs under the machine account and has a ten-second limit.",
        inputSchema: { command: z.string().min(1).max(4096).refine(
          (command) => command.trim().length > 0 && !command.includes("\0"), "Expected a nonempty command",
        ) },
        annotations: { readOnlyHint: false, destructiveHint: true, idempotentHint: false },
      }, async ({ command }, { signal }) => {
        const result = await dispatch("execute", { command }, signal);
        return "error" in result ? response(result.error, true) : response(String(result.value));
      });
    }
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
