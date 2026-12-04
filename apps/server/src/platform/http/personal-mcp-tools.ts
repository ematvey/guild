import type { FastifyInstance } from "fastify";
import type { AgentStore } from "../../agents/store.js";
import type { ChatsCtx, IdentityCtx } from "../route-contexts.js";
import { registerActorMcp } from "./actor-mcp.js";

export function registerPersonalMcpTools(
  app: FastifyInstance,
  ctx: Pick<IdentityCtx, "config" | "identity" | "userMcp"> & Pick<ChatsCtx, "chats">
    & { agents: Pick<AgentStore, "requireAccess"> },
): void {
  registerActorMcp(app, {
    controllerUrl: ctx.config.kagent.url,
    audience: "guild-personal-mcp",
    path: "/api/v1/internal/personal-mcp",
    name: "guild-personal-mcp",
    bodyLimit: 32 * 1024,
  }, (server, actor) => {
    server.registerTool("personal_mcp_list_connections", {
      description: "List the current Member's enabled personal MCP connections by name.",
      annotations: { readOnlyHint: true },
    }, async () => {
      const scope = await ctx.chats.activeMemberForSession(actor.sessionId, actor.agent.namespace, actor.agent.name);
      const unavailable = { isError: true, content: [{ type: "text" as const, text: "No active Member Thread is available." }] };
      if (!scope) return unavailable;
      try {
        const member = await ctx.identity.getUser(scope.user_id);
        const { agent } = await ctx.agents.requireAccess(member, scope.agent_id, "use");
        if (agent.status !== "active") return unavailable;
      } catch {
        return unavailable;
      }
      const rows = await ctx.userMcp.listEnabled(scope.org_id, scope.user_id);
      return { content: [{ type: "text" as const, text: JSON.stringify(rows.map(({ name }) => name)) }] };
    });
  });
}
