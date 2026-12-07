import type { FastifyInstance } from "fastify";
import { z } from "zod";
import { evaluateExecute, execPolicy } from "../../execpolicy/matcher.js";
import type { AgentStore } from "../../agents/store.js";
import type { ChatsCtx, IdentityCtx } from "../route-contexts.js";
import { sortedJson } from "../domain/json.js";
import { RECALL_MEMORY_DESCRIPTION, RECALL_MEMORY_TOOL, recallAgentMemory } from "../../harness/memory.js";
import { activeActorMember, mcpText, registerActorMcp } from "./actor-mcp.js";

const AUDIENCE = "guild-machine-tools";
export function registerMachineTools(
  app: FastifyInstance,
  ctx: Pick<IdentityCtx, "config" | "identity"> & Pick<ChatsCtx, "chats" | "machineDispatch" | "threads">
    & { agents: Pick<AgentStore, "requireAccess"> },
): void {
  const policy = ctx.config.allowShellTools ? execPolicy(ctx.config.execPolicyRulesPath ?? undefined) : null;

  registerActorMcp(app, {
    controllerUrl: ctx.config.kagent.url,
    audience: AUDIENCE,
    path: "/api/v1/internal/machine-tools",
    name: "guild-machine",
    bodyLimit: 512 * 1024,
  }, (server, actor) => {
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
        if (!project.write_bound || !await ctx.threads.claimKagentDispatch(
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
    server.registerTool(RECALL_MEMORY_TOOL, {
      description: RECALL_MEMORY_DESCRIPTION,
      inputSchema: { query: z.string().trim().min(1).max(4000) },
      annotations: { readOnlyHint: true, destructiveHint: false, idempotentHint: true },
    }, async ({ query }, { signal }) => {
      const memory = ctx.config.hindsight;
      if (!memory) return mcpText("Memory is unavailable.", true);
      const current = await activeActorMember(ctx, actor);
      if (!current) return mcpText("No active Guild Thread for this Actor.", true);
      const { scope, member } = current;
      return mcpText(await recallAgentMemory(memory,
        { orgId: scope.org_id, agentId: scope.agent_id, memberId: member.id }, query, signal));
    });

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
  });
}
