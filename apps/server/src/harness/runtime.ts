import type { Logger } from "pino";
import type { AgentStore } from "../agents/store.js";
import { ThreadBinding } from "../agents/thread-binding.js";
import type { GenerationStreamSink } from "../chats/bridge.js";
import { noticeEventOf } from "../chats/notice.js";
import type { QueuedInput } from "@guild/wire/types";
import type { LiveHub } from "../hub/index.js";
import type { Config } from "../config.js";
import type { PlatformPool } from "../platform/db.js";
import { ApiError } from "../platform/errors.js";
import type { PlatformStores } from "../platform/stores.js";
import type { UserRow } from "../platform/store/identity.js";
import { KagentTurns } from "./kagent-turns.js";
import { SkillRuntime } from "./skills.js";
import type { SubmitTurnInput } from "./turn-backend.js";

export { ThreadAgentLocked } from "../agents/thread-binding.js";
export type { SubmitTurnInput } from "./turn-backend.js";

interface RuntimeDeps {
  config: Config;
  pool: PlatformPool;
  log: Logger;
  stores: PlatformStores;
  agents: AgentStore;
  hub: LiveHub;
}

export class GuildRuntime {
  readonly agents: AgentStore;
  readonly skillsRuntime: SkillRuntime;
  private readonly turns: KagentTurns;
  private readonly binding: ThreadBinding;

  constructor(private readonly deps: RuntimeDeps) {
    const { config, pool, log, stores, agents, hub } = deps;
    this.agents = agents;
    this.binding = new ThreadBinding(pool, agents, {
      maxDepth: config.agentMaxDepth,
      maxChildrenPerNode: config.agentMaxChildrenPerNode,
    });
    this.turns = new KagentTurns(
      process.env.GUILD_KAGENT_URL ?? "http://kagent-controller.kagent.svc.cluster.local:8083",
      pool, stores, log, process.env.GUILD_HINDSIGHT_URL,
    );
    this.skillsRuntime = new SkillRuntime({
      log,
      registry: stores.registry,
      skills: stores.skills,
      machines: stores.machines,
      machineOnline: (id) => hub.machineOnline(id),
      machineRequest: ({ machineId, orgId, op, payload }) =>
        hub.machineRequest(machineId, orgId, op, payload, 10_000),
      selfBaseUrl: config.selfBaseUrl,
    });
  }

  start(): Promise<void> { return this.turns.recover(); }
  close(): Promise<void> { return this.turns.close(); }

  async submitTurn(chatId: string, orgId: string, input: SubmitTurnInput): Promise<number> {
    // Routines and delegated Runs enter the same product command admission
    // as member messages, under the Run's stable id.
    const owner = await this.deps.stores.chats.ownerOf(chatId);
    if (!owner || owner.org_id !== orgId) throw ApiError.notFound("no such thread");
    if (!await this.deps.stores.turnCommands.byId(input.requestId, chatId)) {
      const request = { content: input.content, model: input.model, source: input.entry?.kind };
      await this.deps.stores.turnCommands.accept(input.requestId, orgId, owner.user_id, chatId, request, request);
    }
    return this.turns.submit(chatId, orgId, input);
  }

  async discardUnsent(chatId: string, requestId: string): Promise<number | null> {
    await this.deps.stores.turnCommands.discardUnsubmitted(requestId);
    await this.deps.stores.chats.reconcileGenerating(await this.deps.stores.chats.requireOrgOf(chatId), chatId);
    return null;
  }

  adoptChatAgent(chatId: string, orgId: string, userId: string, title: string) {
    return this.binding.adopt(chatId, orgId, userId, title);
  }

  bindChatAgent(chatId: string, userId: string, agentId: string, title: string, user: UserRow) {
    return this.binding.bind(chatId, userId, agentId, title, user);
  }

  chatAgent(chatId: string) { return this.binding.agentOf(chatId); }
  agentSwitchAllowed(chatId: string) { return this.binding.switchAllowed(chatId); }
  closeChatSubtree(chatId: string) { return this.binding.closeSubtree(chatId); }

  async writeEntry(chatId: string, entry: Parameters<typeof noticeEventOf>[0]): Promise<void> {
    const event = noticeEventOf(entry);
    if (event) await this.deps.stores.threads.appendEvent(chatId, event);
  }

  async chatQueue(_chatId: string): Promise<QueuedInput[]> { return []; }
  async steerQueued(_chatId: string, _submissionId: number): Promise<boolean> { return false; }
  async withdrawQueued(_chatId: string, _submissionId: number): Promise<string> { return "not_found"; }
  async compactChat(_chatId: string): Promise<number | null> { return null; }
  canStopChat(_chatId: string): boolean { return true; }

  stopChat(chatId: string): Promise<void> { return this.turns.stop(chatId); }
  resolveKagentApproval(chatId: string, callId: string): Promise<void> {
    return this.turns.approval(chatId, callId);
  }

  liveBuffers(chatId: string) { return this.turns.buffers(chatId); }
  setStreamSink(sink: GenerationStreamSink | null): void { this.turns.sink = sink; }
  setTurnEnded(hook: (chatId: string, failed: boolean) => Promise<void>): void { this.turns.ended = hook; }
}
