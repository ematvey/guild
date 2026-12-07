import { hostedFilesOriginFor } from "../../config.js";
import { createHash, timingSafeEqual } from "node:crypto";
import { basename } from "node:path";
import type { FastifyInstance } from "fastify";
import { z } from "zod";
import type { AgentStore } from "../../agents/store.js";
import { mcpEndpoint } from "../../integrations/mcp-gateway.js";
import { runMemberTool } from "../../integrations/member-tools.js";
import { resolveIntegrations, type IntegrationTurn } from "../../integrations/plugins.js";
import { toolOffered } from "../../integrations/policy.js";
import { sortedJson } from "../domain/json.js";
import type { ChatsCtx, GatewayCtx, IdentityCtx, InfraContext } from "../route-contexts.js";
import { HOSTED_FILE_HEADERS, hostedFileUrl } from "../store/attachments.js";
import { IntegrationAccessStore } from "../store/integration-access.js";
import { stageHostedAttachment } from "./attachments.js";
import { activeActorMember, actorAuthenticator, mcpText as text, registerActorMcp } from "./actor-mcp.js";

function integrationRef(turn: IntegrationTurn): string {
  return createHash("sha256").update(JSON.stringify(sortedJson([turn.identityKey, turn.rowConfig]))).digest("hex");
}

export function registerOrgMcpTools(
  app: FastifyInstance,
  ctx: GatewayCtx & Pick<IdentityCtx, "config" | "identity" | "events" | "attachments" | "idpRecheck"> & Pick<InfraContext, "objects">
    & Pick<ChatsCtx, "chats" | "threads"> & { agents: Pick<AgentStore, "requireAccess"> },
  access: Pick<IntegrationAccessStore, "chatAgentReach"> = new IntegrationAccessStore(ctx.integrations.pool),
): void {
  if (!ctx.config.mcpGateway) return;
  const scopeFor = async (actor: Parameters<typeof activeActorMember>[1]) => {
    const current = await activeActorMember(ctx, actor);
    if (!current) return undefined;
    const reach = await access.chatAgentReach(current.scope.chat_id);
    if (!reach) return undefined;
    return { ...current, ceilings: new Map(reach.entries.map(({ slug, ceiling }) => [slug, ceiling])) };
  };
  const lookup = async (actor: Parameters<typeof activeActorMember>[1], slug: string) => {
    const current = await scopeFor(actor);
    const ceiling = current?.ceilings.get(slug);
    if (!current || !ceiling) return undefined;
    const [turn] = await resolveIntegrations(ctx, current.scope.org_id, undefined, slug);
    if (!turn) return undefined;
    const tools = turn.tools.filter((info) => toolOffered(turn, info, ceiling, current.member.role, !current.agent.is_personal));
    return { ...current, turn, tools };
  };
  const slug = z.string().min(1).max(64);
  const authenticate = actorAuthenticator(app, ctx.config.kagent.url, "guild-shared-mcp");
  const sharedCall = z.object({
    integration: slug,
    tool: z.string().min(1).max(256),
    args: z.record(z.string(), z.unknown()),
  }).strict();
  app.post("/api/v1/internal/org-mcp/authorize", { bodyLimit: 32 * 1024 }, async (req, reply) => {
    const actor = await authenticate(req.headers.authorization);
    if (!actor) return reply.code(401).send();
    const parsed = sharedCall.safeParse(req.body);
    if (!parsed.success) return reply.code(400).send();
    const { integration, tool, args } = parsed.data;
    const resolved = await lookup(actor, integration);
    const offered = resolved?.tools.find(({ spec }) => spec.name === tool);
    if (!resolved || !offered || !resolved.member.email) return reply.code(403).send();
    const { scope, member } = resolved;
    const approved = await ctx.threads.claimKagentDispatch(
      scope.chat_id, scope.task_id, "org_mcp_call", JSON.stringify(sortedJson(args)), offered.spec.name,
    );
    if (!approved) return reply.code(403).send();
    return reply.header("cache-control", "no-store").send({ acting_as: member.email, command_id: scope.command_id });
  });

  const issuer = ctx.config.oidc?.issuer;
  if (issuer) {
    const authenticateCorporateActor = actorAuthenticator(app, ctx.config.kagent.url, "guild-corporate-mcp");
    const exchange = ctx.config.oidc?.mcpExchange;
    if (exchange?.gatewayKey) {
      const gatewayKey = Buffer.from(exchange.gatewayKey);
      app.post("/api/v1/internal/org-mcp/exchange", { bodyLimit: 1024 }, async (req, reply) => {
        reply.header("cache-control", "no-store");
        const supplied = req.headers["x-guild-mcp-gateway"];
        if (typeof supplied !== "string" || Buffer.byteLength(supplied) !== gatewayKey.length ||
            !timingSafeEqual(Buffer.from(supplied), gatewayKey)) return reply.code(401).send();
        const actor = await authenticateCorporateActor(req.headers.authorization);
        if (!actor) return reply.code(401).send();
        const current = await activeActorMember(ctx, actor);
        if (!current) return reply.code(403).send();
        const token = await ctx.idpRecheck.exchangeMcpToken(current.member);
        if (!token) return reply.code(503).send();
        return reply.send({ access_token: token });
      });
    }
    const corporateIdentity = z.object({ issuer: z.literal(issuer), subject: z.string().min(1).max(255) }).strict();
    app.post("/api/v1/internal/org-mcp/actor-identity", { bodyLimit: 4 * 1024 }, async (req, reply) => {
      const actor = await authenticateCorporateActor(req.headers.authorization);
      if (!actor) return reply.code(401).send();
      const principal = corporateIdentity.safeParse(req.body);
      if (!principal.success) return reply.code(403).send();
      const current = await activeActorMember(ctx, actor);
      if (!current) return reply.code(403).send();
      const member = await ctx.identity.findByOidcSubject(current.scope.org_id, issuer, principal.data.subject);
      if (!member || member.id !== current.member.id) return reply.code(403).send();
      return reply.header("cache-control", "no-store").send({
        actor_session_id: actor.sessionId,
        actor_agent_namespace: actor.agent.namespace,
        actor_agent_name: actor.agent.name,
        member_id: member.id,
      });
    });
  }

  registerActorMcp(app, {
    controllerUrl: ctx.config.kagent.url,
    audience: "guild-org-mcp",
    path: "/api/v1/internal/org-mcp",
    name: "guild-org-mcp",
    bodyLimit: 32 * 1024,
  }, (server, actor, traceparent) => {
    const unavailable = text("No authorized organization connection is available.", true);
    server.registerTool("org_mcp_list_connections", {
      description: "List enabled organization MCP connections granted to this Agent.",
      annotations: { readOnlyHint: true },
    }, async () => {
      const current = await scopeFor(actor);
      if (!current) return unavailable;
      const rows = await ctx.integrations.listEnabled(current.scope.org_id);
      return text(rows.filter((row) => current.ceilings.has(row.name) && mcpEndpoint(row.config) !== undefined)
        .map(({ name }) => name));
    });
    server.registerTool("org_mcp_describe_connection", {
      description: "Describe the tools this Agent can use on one organization MCP connection and return its current integration_ref.",
      inputSchema: { integration: slug },
      annotations: { readOnlyHint: true },
    }, async ({ integration }) => {
      const resolved = await lookup(actor, integration);
      if (!resolved) return unavailable;
      return text({
        integration_ref: integrationRef(resolved.turn),
        tools: resolved.tools.map(({ raw, spec }) => ({ name: raw, description: spec.description, inputSchema: spec.parameters })),
      });
    });
    server.registerTool("org_mcp_call", {
      description: "Invoke a tool on an organization MCP connection after Member approval of the exact call. File results include a download_url and the headers to send when hosted file access is configured.",
      inputSchema: {
        integration: slug,
        integration_ref: z.string().regex(/^[0-9a-f]{64}$/),
        tool: z.string().min(1).max(256),
        args: z.record(z.string(), z.unknown()),
      },
      annotations: { readOnlyHint: false, destructiveHint: true, idempotentHint: false },
    }, async (input, { signal }) => {
      const resolved = await lookup(actor, input.integration);
      if (!resolved?.tools.some(({ raw }) => raw === input.tool) || input.integration_ref !== integrationRef(resolved.turn)) {
        return unavailable;
      }
      const { member, scope, turn } = resolved;
      signal.throwIfAborted();
      if (!await ctx.threads.claimKagentDispatch(scope.chat_id, scope.task_id, "org_mcp_call", JSON.stringify(sortedJson(input)))) {
        return text("This organization tool call requires a new approval for the exact connection, tool and arguments.", true);
      }
      const result = await runMemberTool(ctx, ctx.events, {
        org: scope.org_id, userId: member.id, email: member.email, role: member.role,
      }, turn, input.tool, input.args, member.email, { via: "hosted" }, AbortSignal.any([signal, AbortSignal.timeout(20_000)]), traceparent,
      async ({ path, bytes, contentType }) => {
        const attachment = await stageHostedAttachment(ctx, scope, basename(path.replaceAll("\\", "/")),
          contentType ?? "application/octet-stream", bytes);
        const origin = hostedFilesOriginFor(ctx.config.kagent, `${actor.agent.namespace}/${actor.agent.name}`);
        return JSON.stringify({
          attachment_id: attachment.id,
          filename: attachment.filename,
          requested_path: path,
          ...(origin ? { download_url: hostedFileUrl(origin, attachment.id), headers: HOSTED_FILE_HEADERS } : {}),
        });
      });
      return result.ok ? text(result.content.slice(0, 32_768)) : text("The organization tool outcome could not be confirmed.", true);
    });
  });
}
