import type { Logger } from "pino";
import type { AgentStore } from "../agents/store.js";
import { ThreadBinding } from "../agents/thread-binding.js";
import type { GenerationStreamSink } from "../chats/bridge.js";
import type { LiveHub } from "../hub/index.js";
import type { Config } from "../config.js";
import type { PlatformPool } from "../platform/db.js";
import type { IdpRecheck } from "../platform/idp-recheck.js";
import type { PlatformStores } from "../platform/stores.js";
import type { UserRow } from "../platform/store/identity.js";
import { execPolicy } from "../execpolicy/matcher.js";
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
  idpRecheck: Pick<IdpRecheck, "exchangeMcpToken">;
}

export class GuildRuntime {
  readonly agents: AgentStore;
  readonly skillsRuntime: SkillRuntime;
  private readonly turns: KagentTurns;
  private readonly binding: ThreadBinding;

  constructor(deps: RuntimeDeps) {
    const { config, pool, log, stores, agents, hub } = deps;
    this.agents = agents;
    this.binding = new ThreadBinding(pool, agents, {
      maxDepth: config.agentMaxDepth,
      maxChildrenPerNode: config.agentMaxChildrenPerNode,
    });
    this.turns = new KagentTurns(
      config.kagent, pool, stores, agents, log, config.hindsight, config.oidc, deps.idpRecheck,
      config.allowShellTools ? execPolicy(config.execPolicyRulesPath ?? undefined) : null,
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
    return this.turns.submit(chatId, orgId, input);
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

  syncThreadTitle(chatId: string): void { this.turns.syncTitle(chatId); }

  stopChat(chatId: string): Promise<void> { return this.turns.stop(chatId); }
  recordKagentApproval(chatId: string, callId: string, approved: boolean): Promise<void> {
    return this.turns.recordApprovalDecision(chatId, callId, approved);
  }
  resolveKagentApproval(chatId: string, callId: string): Promise<void> {
    return this.turns.approval(chatId, callId);
  }

  answerKagentQuestion(chatId: string, requestId: string, answers: unknown): Promise<void> {
    return this.turns.answerQuestion(chatId, requestId, answers);
  }

  liveBuffers(chatId: string) { return this.turns.buffers(chatId); }
  setStreamSink(sink: GenerationStreamSink | null): void { this.turns.sink = sink; }
  setTurnEnded(hook: (chatId: string, failed: boolean) => Promise<void>): void { this.turns.ended = hook; }
}
