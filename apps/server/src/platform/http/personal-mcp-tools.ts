import { createHash } from "node:crypto";
import type { FastifyInstance } from "fastify";
import { z } from "zod";
import { mcpConnect } from "../../integrations/mcp.js";
import { oauthPost } from "../../integrations/mcp-oauth.js";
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
  ctx: Pick<IdentityCtx, "config" | "identity" | "userMcp" | "masterKey"> & Pick<ChatsCtx, "chats">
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
    server.registerTool("personal_mcp_describe_connection", {
      description: "Describe the tools on one enabled personal MCP connection.",
      inputSchema: { connection: z.string().min(1).max(64) },
      annotations: { readOnlyHint: true },
    }, async ({ connection }, { signal }) => {
      const scope = await memberScope();
      if (!scope) return unavailable;
      const row = (await ctx.userMcp.listEnabled(scope.org_id, scope.user_id)).find(({ name }) => name === connection);
      if (!row) return text("No enabled personal connection with that name.", true);
      const route = (endpoint: string) => gatewayRoute(gateway, endpoint);
      const requestToken: typeof oauthPost = (endpoint, body, requestSignal) =>
        oauthPost(endpoint, body, requestSignal, route);
      const bounded = AbortSignal.any([signal, AbortSignal.timeout(20_000)]);
      try {
        const key = ctx.masterKey();
        const address = route(row.url);
        const open = (headers: Record<string, string>) => mcpConnect(address, connectorHeaders(headers), bounded, "error");
        const headers = await ctx.userMcp.connectionHeaders(row, key, requestToken, bounded);
        const peer = await open(headers).catch(async (error: unknown) => {
          if (!row.oauth_enc || !(error instanceof Error) || error.cause !== 401) throw error;
          const renewed = await ctx.userMcp.connectionHeaders(row, key, requestToken, bounded, headers.Authorization);
          return open(renewed);
        });
        return text({ instructions: peer.instructions, tools: await peer.listTools() });
      } catch {
        return text("The gateway could not describe this personal connection.", true);
      }
    });
  });
}
