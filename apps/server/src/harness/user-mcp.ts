// The turn snapshot contains personal MCP tool declarations and optional server
// guidance. Code Mode discloses the guidance when a script opens a namespace.

import type { Context } from "@earendil-works/chord";
import type {
  Extension,
  Registry,
  ToolExecutionApi,
  ToolExecutionResult,
  ToolRegistration,
} from "@earendil-works/pi-durable";
import { toolSchema } from "./tool-schema.js";
import { namespacedTool } from "../platform/domain/mcp.js";
import type { Logger } from "pino";
import type { JsonObject } from "../integrations/shared.js";
import type { UserMcpStore } from "../platform/store/user-mcp.js";
import type { TurnPreparation } from "./integrations.js";
import type { ToolGroup } from "./codemode-namespaces.js";

interface ResolvedTool {
  serverId: string;
  serverName: string;
  toolName: string;
  description: string;
  inputSchema: unknown;
}

interface TurnSnapshot {
  orgId: string;
  chatId: string;
  userId: string;
  /** Enabled connections and their server-provided discovery metadata. */
  servers: { id: string; name: string; description?: string; instructions?: string }[];
  tools: ResolvedTool[];
}

export interface UserMcpRuntimeDeps {
  store: UserMcpStore;
  masterKey(): Buffer;
  log: Logger;
  chatOwnerOf(chatId: string): Promise<{ org_id: string; user_id: string } | null>;
}

export class UserMcpRuntime {
  private readonly snapshots = new Map<number, TurnSnapshot>();

  constructor(
    private readonly deps: UserMcpRuntimeDeps,
    private readonly registry: Registry<ToolRegistration>,
  ) {}

  extensionName(userId: string, conversationId?: number): string {
    return `guild-user-mcp:${userId}${conversationId === undefined ? "" : `:${conversationId}`}`;
  }

  forget(conversationId: number): void {
    const snapshot = this.snapshots.get(conversationId);
    if (snapshot) {
      const extension = this.registry.snapshot().extension(this.extensionName(snapshot.userId, conversationId));
      if (extension) this.registry.uninstall(extension);
    }
    this.snapshots.delete(conversationId);
  }

  private warn(message: string): void {
    this.deps.log.warn(message);
  }

  /** Turn start: resolve the chat owner's enabled servers, discover their
   *  tools live, cache the snapshot for the turn's calls, install the
   *  per-conversation extension, and return the tool registrations the model may
   *  call. A server that fails to connect or list contributes zero tools
   *  and one diagnostic line — the turn never fails over one bad server. */
  async prepareTurn(
    conversationId: number,
    chatId: string,
    orgId: string,
    signal?: AbortSignal,
    reservedNames?: ReadonlySet<string>,
  ): Promise<TurnPreparation> {
    const snapshot = await this.resolveSnapshot(chatId, orgId, signal, reservedNames);
    this.snapshots.set(conversationId, snapshot);
    if (snapshot.servers.length === 0) {
      return { extensions: [], tools: [] };
    }
    const extension = this.installUserExtension(snapshot, conversationId);
    const tools = extension.tools ?? [];
    return { extensions: [extension], tools };
  }

  /** Resolves the turn snapshot: the chat owner's enabled servers, live
   *  tool discovery, and the prompt-index lines. Unreachable servers keep
   *  their row (call time re-checks) but contribute no tools. */
  private async resolveSnapshot(
    chatId: string,
    orgId: string,
    signal?: AbortSignal,
    reservedNames?: ReadonlySet<string>,
  ): Promise<TurnSnapshot> {
    const base: TurnSnapshot = { orgId, chatId, userId: "", servers: [], tools: [] };
    let owner: { org_id: string; user_id: string } | null;
    try {
      owner = await this.deps.chatOwnerOf(chatId);
    } catch (error) {
      this.warn(`user-mcp chat owner resolution failed: ${(error as Error).message}`);
      throw error;
    }
    if (owner === null) return base;
    base.userId = owner.user_id;
    let rows: Awaited<ReturnType<UserMcpStore["listEnabled"]>> = [];
    try {
      rows = await this.deps.store.listEnabled(orgId, owner.user_id);
    } catch (error) {
      this.warn(`user-mcp server resolution failed: ${(error as Error).message}`);
      throw error;
    }
    const masterKey = this.deps.masterKey();
    const deadline = AbortSignal.any([AbortSignal.timeout(20_000), ...(signal ? [signal] : [])]);
    let next = 0;
    const resolved = await Promise.all(
      Array.from({ length: Math.min(4, rows.length) }, async () => {
        const results: {
          index: number;
          server: TurnSnapshot["servers"][number];
          tools: ResolvedTool[];
        }[] = [];
        for (;;) {
          const index = next++;
          const row = rows[index];
          if (!row) break;
          const tools: ResolvedTool[] = [];
          const server: TurnSnapshot["servers"][number] = { id: row.id, name: row.name };

          try {
            const peer = await this.deps.store.connect(row, masterKey, deadline);
            server.description = peer.description;
            server.instructions = peer.instructions;
            const listed = await peer.listTools();
            for (const tool of listed) {
              toolSchema(tool.inputSchema);
              tools.push({
                serverId: row.id,
                serverName: row.name,
                toolName: tool.name,
                description: tool.description,
                inputSchema: tool.inputSchema,
              });
            }
          } catch {
            tools.length = 0;
            this.deps.log.warn({ connectionId: row.id }, "personal MCP tool discovery failed");
          }
          results.push({ index, server, tools });
        }
        return results;
      }),
    );
    const used = new Set(reservedNames);
    for (const result of resolved.flat().sort((a, b) => a.index - b.index)) {
      base.servers.push(result.server);
      const tools = result.tools.filter((tool) => {
        const name = namespacedTool(tool.serverName, tool.toolName);
        if (used.has(name)) {
          this.deps.log.warn(
            { chatId, tool: name, connectionId: tool.serverId },
            "personal MCP tool name already in use",
          );
          return false;
        }
        used.add(name);
        return true;
      });
      base.tools.push(...tools);
    }
    signal?.throwIfAborted();
    return base;
  }

  private installUserExtension(snapshot: TurnSnapshot, conversationId: number): Extension<ToolRegistration> {
    const tools = snapshot.tools.map((t) => this.toolRegistration(t));
    const extension: Extension<ToolRegistration> = {
      name: this.extensionName(snapshot.userId, conversationId),
      tools,
    };
    this.registry.install(extension);
    return extension;
  }

  /** The conversation's codemode namespaces: one per reachable server of
   *  the chat owner, holding that server's tools. */
  async toolGroups(conversationId: number): Promise<ToolGroup[]> {
    const snapshot = this.snapshots.get(conversationId);
    if (snapshot === undefined) return [];
    const servers = new Map(snapshot.servers.map((server) => [server.id, server]));
    const groups = new Map<string, ToolGroup & { tools: string[] }>();
    for (const tool of snapshot.tools) {
      let group = groups.get(tool.serverId);
      if (group === undefined) {
        const server = servers.get(tool.serverId);
        const guidance = [server?.description, server?.instructions].filter(Boolean).join("\n\n");
        group = {
          name: tool.serverName,
          description: "Personal MCP connection.",
          ...(guidance ? { instructions: guidance } : {}),
          tools: [],
        };
        groups.set(tool.serverId, group);
      }
      group.tools.push(namespacedTool(tool.serverName, tool.toolName));
    }
    return [...groups.values()];
  }

  /** One MCP tool as a declared registration: the JSON-schema input passes
   *  through; the call re-decrypts the stored headers at call time. */
  private toolRegistration(tool: ResolvedTool): ToolRegistration {
    const wireName = namespacedTool(tool.serverName, tool.toolName);
    const runtime = this;
    const registration = {
      name: wireName,
      description: tool.description,
      parameters: toolSchema(tool.inputSchema),
      callers: ["tools"] as const,
      replay: "unsafe" as const,
      async execute(args: unknown, api: ToolExecutionApi, context: Context): Promise<ToolExecutionResult> {
        context.abortSignal?.throwIfAborted();
        const outcome = await runtime.executeToolCall(
          Number(api.conversationId),
          wireName,
          tool,
          (args ?? {}) as JsonObject,
          context.abortSignal,
        );
        context.abortSignal?.throwIfAborted();
        return {
          isError: outcome.isError,
          output: [{ type: "text", text: outcome.content }],
        };
      },
    } satisfies ToolRegistration;
    return registration;
  }

  /** The approval-gate classification of one call: a declared user-MCP
   *  tool flows without a card (the user owns the server and enabled it —
   *  there is no org curation layer to force one); anything else is not a
   *  user-MCP tool (the generic policy applies). */
  async gateDecision(conversationId: number, callName: string): Promise<"skip" | undefined> {
    return this.hasTool(conversationId, callName) ? "skip" : undefined;
  }

  hasTool(conversationId: number, callName: string): boolean {
    return (
      this.snapshots
        .get(conversationId)
        ?.tools.some((tool) => namespacedTool(tool.serverName, tool.toolName) === callName) ?? false
    );
  }

  /** Executes one user-MCP tool call: the server row is re-read fresh (a
   *  server deleted or disabled mid-turn stops answering), the headers
   *  re-decrypt at call time, and the result maps per the MCP contract
   *  (text blocks joined with \n; isError surfaces as an error result,
   *  never a thrown transport error). */
  private async executeToolCall(
    conversationId: number,
    wireName: string,
    declared: ResolvedTool,
    args: JsonObject,
    signal?: AbortSignal,
  ): Promise<{ content: string; isError: boolean }> {
    const snapshot = this.snapshots.get(conversationId);
    const server = snapshot?.servers.find((s) => s.id === declared.serverId);
    if (snapshot === undefined || server === undefined) {
      return { content: `unknown server tool ${wireName}`, isError: true };
    }
    const owner = await this.deps.chatOwnerOf(snapshot.chatId).catch(() => null);
    if (owner === null) {
      return { content: `unknown server tool ${wireName}`, isError: true };
    }
    const row = await this.deps.store.get(owner.org_id, owner.user_id, server.id).catch(() => null);
    if (row === null || !row.enabled) {
      return { content: `MCP server ${server.name} is no longer enabled`, isError: true };
    }
    try {
      const peer = await this.deps.store.connect(row, this.deps.masterKey(), signal);
      const result = await peer.callTool(declared.toolName, args);
      return { content: result.content, isError: result.isError };
    } catch (error) {
      return { content: `mcp tool call failed: ${(error as Error).message}`, isError: true };
    }
  }
}
