import { createHash } from "node:crypto";
import type { FastifyInstance } from "fastify";
import { z } from "zod";
import { mcpConnect } from "../../integrations/mcp.js";
import { oauthPost } from "../../integrations/mcp-oauth.js";
import type { UserMcpRow } from "../store/user-mcp.js";
import { sortedJson } from "../domain/json.js";
import type { AgentStore } from "../../agents/store.js";
import type { ChatsCtx, IdentityCtx } from "../route-contexts.js";
import { registerActorMcp } from "./actor-mcp.js";

function text(value: unknown, isError = false) {
  return { isError, content: [{ type: "text" as const, text: typeof value === "string" ? value : JSON.stringify(value) }] };
}

function gatewayRoute(gateway: string, endpoint: string): string {
  const url = new URL(endpoint);
  if (!["http:", "https:"].includes(url.protocol) || url.username || url.password || url.hash || url.search) {
    throw new Error("Invalid personal MCP endpoint");
  }
  const id = createHash("sha256").update(url.href).digest("hex");
  return `${gateway}/personal-mcp/${id}`;
}

const reservedHeaders = new Set([
  "host", "connection", "content-length", "transfer-encoding", "proxy-authorization", "forwarded", "upgrade",
  "te", "trailer", "keep-alive", "accept", "content-type", "mcp-session-id", "mcp-protocol-version",
]);

function connectorHeaders(headers: Record<string, string>): Record<string, string> {
  return Object.fromEntries(Object.entries(headers).filter(([name]) => {
    const lower = name.trim().toLowerCase();
    return !reservedHeaders.has(lower) && !lower.startsWith("x-forwarded-") && !lower.startsWith("x-envoy-");
  }));
}

export function registerPersonalMcpTools(
  app: FastifyInstance,
  ctx: Pick<IdentityCtx, "config" | "identity" | "userMcp" | "masterKey"> & Pick<ChatsCtx, "chats" | "threads">
    & { agents: Pick<AgentStore, "requireAccess"> },
): void {
  const gateway = ctx.config.personalMcpGateway;
  registerActorMcp(app, {
    controllerUrl: ctx.config.kagent.url,
    audience: "guild-personal-mcp",
    path: "/api/v1/internal/personal-mcp",
    name: "guild-personal-mcp",
    bodyLimit: 32 * 1024,
  }, (server, actor) => {
    const memberScope = async () => {
      const scope = await ctx.chats.activeMemberForSession(actor.sessionId, actor.agent.namespace, actor.agent.name);
      if (!scope) return undefined;
      try {
        const member = await ctx.identity.getUser(scope.user_id);
        const { agent } = await ctx.agents.requireAccess(member, scope.agent_id, "use");
        return agent.status === "active" ? scope : undefined;
      } catch {
        return undefined;
      }
    };
    const unavailable = text("No active Member Thread is available.", true);
    server.registerTool("personal_mcp_list_connections", {
      description: "List the current Member's enabled personal MCP connections by name.",
      annotations: { readOnlyHint: true },
    }, async () => {
      const scope = await memberScope();
      if (!scope) return unavailable;
      return text((await ctx.userMcp.listEnabled(scope.org_id, scope.user_id)).map(({ name }) => name));
    });
    if (!gateway) return;
    const route = (endpoint: string) => gatewayRoute(gateway, endpoint);
    const requestToken: typeof oauthPost = (endpoint, body, requestSignal) =>
      oauthPost(endpoint, body, requestSignal, route);
    const openConnection = async (row: UserMcpRow, signal: AbortSignal) => {
      const key = ctx.masterKey();
      const address = route(row.url);
      const open = (headers: Record<string, string>) => mcpConnect(address, connectorHeaders(headers), signal, "error");
      const headers = await ctx.userMcp.connectionHeaders(row, key, requestToken, signal);
      try {
        return await open(headers);
      } catch (error) {
        if (!row.oauth_enc || !(error instanceof Error) || error.cause !== 401) throw error;
        const renewed = await ctx.userMcp.connectionHeaders(row, key, requestToken, signal, headers.Authorization);
        return open(renewed);
      }
    };
    const connectionRef = (row: UserMcpRow) => createHash("sha256")
      .update(JSON.stringify([row.id, row.url, row.updated_at])).digest("hex");

    const lookup = async (name: string) => {
      const scope = await memberScope();
      if (!scope) return { ok: false, error: unavailable } as const;
      const row = (await ctx.userMcp.listEnabled(scope.org_id, scope.user_id)).find((entry) => entry.name === name);
      if (!row) return { ok: false, error: text("No enabled personal connection with that name.", true) } as const;
      return { ok: true, scope, row } as const;
    };
    const connectionName = z.string().min(1).max(64);
    server.registerTool("personal_mcp_describe_connection", {
      description: "Describe the tools on one enabled personal MCP connection. Use its returned connection_ref when requesting a call.",
      inputSchema: { connection: connectionName },
      annotations: { readOnlyHint: true },
    }, async ({ connection }, { signal }) => {
      const resolved = await lookup(connection);
      if (!resolved.ok) return resolved.error;
      try {
        const peer = await openConnection(resolved.row, AbortSignal.any([signal, AbortSignal.timeout(20_000)]));
        return text({ connection_ref: connectionRef(resolved.row), instructions: peer.instructions, tools: await peer.listTools() });
      } catch {
        return text("The gateway could not describe this personal connection.", true);
      }
    });
    server.registerTool("personal_mcp_call", {
      description: "Invoke one tool on a personal MCP connection after Member approval of this exact call.",
      inputSchema: {
        connection: connectionName,
        connection_ref: z.string().regex(/^[0-9a-f]{64}$/),
        tool: z.string().min(1).max(256),
        args: z.record(z.string(), z.unknown()),
      },
      annotations: { readOnlyHint: false, destructiveHint: true, idempotentHint: false },
    }, async (input, { signal }) => {
      const resolved = await lookup(input.connection);
      if (!resolved.ok) return resolved.error;
      const { scope, row } = resolved;
      if (connectionRef(row) !== input.connection_ref) return text("Describe the current connection before requesting a call.", true);
      signal.throwIfAborted();
      const approved = await ctx.threads.claimKagentDispatch(
        scope.chat_id, scope.task_id, "personal_mcp_call", JSON.stringify(sortedJson(input)),
      );
      if (!approved) return text("This connector call requires a new approval for the exact connection, tool and arguments.", true);
      const bounded = AbortSignal.any([signal, AbortSignal.timeout(20_000)]);
      try {
        const peer = await openConnection(row, bounded);
        const result = await peer.callTool(input.tool, input.args);
        return text(result.content.slice(0, 32_768), result.isError);
      } catch {
        return text("The connector result could not be confirmed. Check its outcome before requesting another call.", true);
      }
    });
  });
}
