// Agent and skill state on the member socket: the agent list, the
// Integrations a member may attach, one run, one agent's routines, one
// user's threads with an agent, and the skill catalog.
// Each frame is scoped to the users allowed to read it — an agent's run and
// routines reach only members who may see that agent, thread lists follow the
// admin-or-owner read scope, and agent lists are filtered per member — and carries the whole current
// value, so the client replaces (or, for a run, upserts) and never re-fetches.
// Table triggers NOTIFY every write (migrations/0101_agent_notify.sql, and
// 0102 for an agent rename, which moves its threads' chat trees); each
// key's pushes run on one chain, so a snapshot read before a write never
// lands after the one read after it. The org-wide lists coalesce a write
// burst into one re-read. A whole-value frame reaches a socket
// only when it differs from the one that socket holds: a write another member
// cannot see sends that member nothing.

import type {
  AgentGrants,
  AgentRunStore,
  AgentStore,
  AgentThreadStore,
} from "../agents/store.js";
import { coordinationSnapshot } from "../agents/store/coordination.js";
import type { PlatformPool } from "../platform/db.js";
import { wireThread } from "../agents/store.js";
import type {
  Agent as StoreAgent,
  AgentRoutine as StoreRoutine,
  AgentRun as StoreRun,
} from "../agents/types.js";
import { ACTIVITY_CONVERSATION_PAGE, type ActivityConversationRow, type Agent, type AgentRoutine, type AgentRun } from "@guild/wire/rest";
import { ApiError } from "../platform/errors.js";
import type { OrgPayload } from "../platform/notify.js";
import { canReadOwned, ownerScope, readsWholeOrg } from "../platform/domain/access.js";
import { withConversationTotals, type ConversationHistoryStore } from "../platform/store/conversation-history.js";
import type { IdentityStore } from "../platform/store/identity.js";
import type { SkillStore } from "../platform/store/skills.js";
import type { AppStore } from "../platform/store/apps.js";
import type { TraceStore } from "../platform/trace.js";
import { runStepsWire } from "../agents/store/runs.js";
import type { SocketSink } from "./sink.js";
import type { UserRow } from "../platform/store/identity.js";
import type { LiveHub } from "./live.js";
import type { WsServerMsg } from "./protocol.js";
import { sendChanged } from "./sent-frames.js";
import { KeyedChain, type ChainFailure } from "./keyed-chain.js";
import type { IntegrationAccessStore } from "../platform/store/integration-access.js";
import {
  agentIntegrations,
  agentWarnings,
  type AccessContext,
  type IntegrationDisplay,
} from "../platform/domain/integration-access.js";

/** The reads the agent and skill frames take. */
export interface AgentStateDeps {
  readonly hub: Pick<LiveHub, "memberUsers" | "memberUsersOfOrg" | "memberSinksOfUser">;
  /** The process's one agent store. */
  readonly agents: Pick<AgentStore, "ensurePersonalAgent" | "listForOrg" | "fetchInOrg"> & {
    readonly grants: Pick<AgentGrants, "visibleUserIds" | "visibleAgentIds">;
    readonly runs: Pick<AgentRunStore, "getRun" | "listRoutines" | "runSteps">;
    readonly threads: Pick<AgentThreadStore, "displayThreads">;
  };
  readonly identity: Pick<IdentityStore, "getUsers">;
  readonly conversationHistory: Pick<ConversationHistoryStore, "list" | "detail" | "runCounts" | "threadOfRun" | "watchedChatsOwnedBy">;
  readonly skills: Pick<SkillStore, "catalog" | "installsForUsers">;
  /** The Apps each member sees. */
  readonly apps: Pick<AppStore, "listVisible">;
  readonly trace: Pick<TraceStore, "callCounts" | "sessionTotals">;
  /** Integration audiences: each Agent's warnings and each member's
   *  attachable Integrations. */
  readonly integrationAccess: Pick<
    IntegrationAccessStore,
    "context" | "attachable"
  >;
  /** Installed Integrations' titles and summaries, keyed by slug. */
  integrationDisplay(orgId: string): Promise<Map<string, IntegrationDisplay>>;
}

/** How long a finished run's frame waits for its call counts. */
const COUNTS_TIMEOUT_MS = 2_000;

/** An org-wide list (agents, skill catalog) re-reads once per write burst:
 *  the push waits for a quiet window after the latest notify, and never
 *  longer than the cap after the first. One skill publish writes several
 *  rows in separate statements; its notifies become one frame per user. */
export const BURST_QUIET_MS = 50;
export const BURST_MAX_MS = 250;

/** An agent row on the wire: every joined field is always present, an
 *  `all`-tools Agent carries its derived Integration list, and the
 *  Integration warnings are computed against the org's audiences. */
export function agentWire(agent: StoreAgent, access: AccessContext): Agent {
  const integrations = agentIntegrations(agent, access);
  return {
    ...agent,
    integrations,
    owner_label: agent.owner_label ?? null,
    owner_email: agent.owner_email ?? null,
    owner_avatar_url: agent.owner_avatar_url ?? null,
    model_alias: agent.model_alias ?? null,
    team_ids: agent.team_ids ?? [],
    integration_warnings: agentWarnings({ ...agent, integrations }, access),
  };
}

/** A run row on the wire: the joined display names are always present. */
export function runWire(run: StoreRun): AgentRun {
  return {
    ...run,
    agent_name: run.agent_name ?? null,
    routine_name: run.routine_name ?? null,
  };
}

function routineWire(routine: StoreRoutine): AgentRoutine {
  return {
    ...routine,
    last_run: routine.last_run ? runWire(routine.last_run) : null,
  };
}

export class AgentStateFeed {
  private readonly chains: KeyedChain;
  private readonly bursts = new Map<
    string,
    { first: number; timer: NodeJS.Timeout }
  >();
  private stopped = false;

  constructor(
    private readonly ctx: AgentStateDeps,
    failed: ChainFailure,
  ) {
    this.chains = new KeyedChain(failed);
  }

  private get store(): AgentStateDeps["agents"] {
    return this.ctx.agents;
  }

  stop(): void {
    this.stopped = true;
    this.chains.stop();
    for (const burst of this.bursts.values()) clearTimeout(burst.timer);
    this.bursts.clear();
  }

  /** Resolves once no push is queued or running; FeedForwarder.idle(). */
  idle(): Promise<void> {
    return this.chains.idle();
  }

  /** True while a push is queued or running. */
  pushing(): boolean {
    return this.chains.active;
  }

  /** True while a write burst waits for its quiet window. */
  coalescing(): boolean {
    return this.bursts.size > 0;
  }

  /** Runs `push` once per write burst on `key` (BURST_QUIET_MS after the
   *  latest call, at most BURST_MAX_MS after the first). */
  private coalesce(key: string, push: () => Promise<void>): void {
    if (this.stopped) return;
    const now = Date.now();
    const burst = this.bursts.get(key);
    const first = burst?.first ?? now;
    if (burst !== undefined) clearTimeout(burst.timer);
    const delay = Math.max(
      0,
      Math.min(BURST_QUIET_MS, first + BURST_MAX_MS - now),
    );
    const timer = setTimeout(() => {
      this.bursts.delete(key);
      void push();
    }, delay);
    this.bursts.set(key, { first, timer });
  }

  /** `guild_agents`: an agent row moved; every member's list re-reads. */
  agents({ org_id: orgId }: OrgPayload): void {
    this.coalesce(`agents:${orgId}`, () =>
      this.chains.run(`agents:${orgId}`, "guild_agents", () =>
        this.sendAgentLists(orgId, this.ctx.hub.memberUsersOfOrg(orgId), false),
      ),
    );
  }

  /** `guild_skills`: the org's catalog or a member's installs moved. */
  skills({ org_id: orgId }: OrgPayload): void {
    this.coalesce(`skills:${orgId}`, () =>
      this.chains.run(`skills:${orgId}`, "guild_skills", () =>
        this.sendSkillCatalogs(orgId, this.ctx.hub.memberUsersOfOrg(orgId)),
      ),
    );
  }

  /** `guild_apps`: an App was published, shared, unshared or deleted;
   *  every member's list re-reads. */
  apps({ org_id: orgId }: OrgPayload): void {
    this.coalesce(`apps:${orgId}`, () =>
      this.chains.run(`apps:${orgId}`, "guild_apps", () =>
        this.sendAppLists(orgId, this.ctx.hub.memberUsersOfOrg(orgId)),
      ),
    );
  }

  /** `guild_agent_runs`: one run row moved. */
  run({ org_id: orgId, agent_id: agentId, run_id: runId }: OrgPayload): void {
    if (agentId === null || runId === null) return;
    void this.chains.run(`agent:${agentId}`, "guild_agent_runs", () =>
      this.sendRun(orgId, agentId, runId),
    );
  }

  /** `guild_agent_routines`: one agent's routines moved. */
  routines({ org_id: orgId, agent_id: agentId }: OrgPayload): void {
    if (agentId === null) return;
    void this.chains.run(`agent:${agentId}`, "guild_agent_routines", () =>
      this.sendRoutines(orgId, agentId),
    );
  }

  /** `guild_agent_threads`: one user's threads with one agent moved. */
  threads({ org_id: orgId, agent_id: agentId, user_id: ownerId }: OrgPayload): void {
    if (agentId === null || ownerId === null) return;
    void this.chains.run(`threads:${agentId}`, "guild_agent_threads", async () => {
      const users = this.ctx.hub.memberUsersOfOrg(orgId);
      const members = await this.ctx.identity.getUsers(users);
      const readers = members.filter((member) => member.org_id === orgId && canReadOwned(member, ownerId));
      const visible = new Set(await this.store.grants.visibleUserIds(agentId, readers.map((reader) => reader.id)));
      await Promise.all(readers.filter((reader) => visible.has(reader.id)).map((reader) => this.sendThreads(reader, agentId)));
    });
  }

  async syncCoordination(pool: PlatformPool, orgId: string, userId: string, sink: SocketSink, seed = false): Promise<void> {
    const agents = sink.coordinationAgent === null ? sink.legacyCoordinationAgents : [sink.coordinationAgent];
    await Promise.all([...agents].map((agentId) => this.sendCoordination(pool, orgId, userId, sink, agentId, seed)));
  }

  private async sendCoordination(
    pool: PlatformPool, orgId: string, userId: string, sink: SocketSink, agentId: string, seed = false,
  ): Promise<void> {
    return this.chains.run(`coordination:${agentId}`, "sync_coordination", async () => {
      const watching = sink.coordinationAgent === agentId;
      const legacy = sink.coordinationAgent === null && !sink.features.has("coordination_watch");
      if (!watching && !legacy) return;
      const key = `agent_coordination:${agentId}`;
      try {
        const member = (await this.ctx.identity.getUsers([userId]))[0];
        const viewers = member?.org_id === orgId ? await this.store.grants.visibleUserIds(agentId, [userId]) : [];
        if (viewers.length === 0 && legacy && !sink.legacyCoordinationAgents.has(agentId)) return;
        const snapshot = viewers.length === 0 || !member
          ? { paused: false, outcomes: [] }
          : await coordinationSnapshot(pool, agentId, userId, readsWholeOrg(member));
        if (watching && sink.coordinationAgent !== agentId) return;
        if (legacy) sink.legacyCoordinationAgents.add(agentId);
        sendChanged(sink, key, { type: "agent_coordination", agent_id: agentId, snapshot }, seed);
      } catch (error) {
        if (sink.coordinationAgent === agentId) {
          sendChanged(sink, key, {
            type: "agent_coordination", agent_id: agentId,
            snapshot: { paused: false, outcomes: [], unavailable: true },
          }, seed);
        }
        throw error;
      }
    });
  }

  async coordination({ org_id: orgId, agent_id: agentId, user_id: ownerId }: OrgPayload, pool: PlatformPool): Promise<void> {
    if (agentId === null) return;
    const users = this.ctx.hub.memberUsersOfOrg(orgId).filter((id) =>
      this.ctx.hub.memberSinksOfUser(id).some((sink) =>
        sink.coordinationAgent === agentId || (sink.coordinationAgent === null && !sink.features.has("coordination_watch")),
      ),
    );
    const members = await this.ctx.identity.getUsers(users);
    await Promise.all(members
      .filter((user) => ownerId === null || user.id === ownerId || readsWholeOrg(user))
      .flatMap((user) => this.ctx.hub.memberSinksOfUser(user.id)
        .map((sink) => this.sendCoordination(pool, orgId, user.id, sink, agentId))));
  }

  /** A new member socket's first paint: the member's agent list (their
   *  personal agent exists from here on), the skill catalog and the Apps. */
  connect(orgId: string, userId: string): Promise<void> {
    return Promise.all([
      this.chains.run(`agents:${orgId}`, "connect", () =>
        this.sendAgentLists(orgId, [userId], true),
      ),
      this.chains.run(`skills:${orgId}`, "connect", () =>
        this.sendSkillCatalogs(orgId, [userId]),
      ),
      this.chains.run(`apps:${orgId}`, "connect", () =>
        this.sendAppLists(orgId, [userId]),
      ),
    ]).then(() => {});
  }

  /** Each connected member's filtered agent list. The member rows, the
   *  members' visible agent ids and the org's agent rows load in one read
   *  each, whatever the member count; each list keeps the org rows' order.
   *  A member who left the org or was deleted gets nothing. */
  private async sendAgentLists(
    orgId: string,
    userIds: string[],
    ensurePersonal: boolean,
  ): Promise<void> {
    const connected = userIds.filter((userId) => this.connected(userId));
    if (connected.length === 0) return;
    const members = (await this.ctx.identity.getUsers(connected)).filter(
      (user) => user.org_id === orgId,
    );
    if (members.length === 0) return;
    if (ensurePersonal) {
      for (const user of members) await this.store.ensurePersonalAgent(user);
    }
    const memberIds = members.map((user) => user.id);
    const [visible, rows, access, display] = await Promise.all([
      this.store.grants.visibleAgentIds(orgId, memberIds),
      this.store.listForOrg(orgId, { includeArchived: true }),
      this.ctx.integrationAccess.context(orgId),
      this.ctx.integrationDisplay(orgId),
    ]);
    const attachable = await this.ctx.integrationAccess.attachable(
      orgId,
      memberIds,
      (slug) => display.get(slug),
    );
    const wire = rows.map((row) => agentWire(row, access));
    for (const user of members) {
      if (!this.connected(user.id)) continue;
      const levels = visible.get(user.id);
      const agents =
        levels === undefined
          ? []
          : wire
              .filter((agent) => levels.has(agent.id))
              .map((agent) => ({
                ...agent,
                can_manage: levels.get(agent.id) === "edit",
              }));
      this.sendKeyed(user.id, "agent_list", { type: "agent_list", agents });
      this.sendKeyed(user.id, "integration_access", {
        type: "integration_access",
        integrations: attachable.get(user.id) ?? [],
      });
    }
  }

  /** Seed only the selected socket, ordered with changes for the same Agent. */
  async syncRun(orgId: string, userId: string, sink: SocketSink, runId: string, seed = true): Promise<void> {
    const unavailable = () => {
      if (sink.runView !== runId) return;
      sink.runViewChat = null;
      sendChanged(sink, "activity_run:detail", { type: "activity_run_unavailable", run_id: runId }, seed);
    };
    let agentId: string;
    try {
      const run = await this.store.runs.getRun(runId);
      await this.store.fetchInOrg(orgId, run.agent_id);
      agentId = run.agent_id;
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) unavailable();
      return;
    }
    await this.chains.run(`agent:${agentId}`, "sync_activity_run", async () => {
      if (sink.runView !== runId) return;
      const [viewer] = await this.ctx.identity.getUsers([userId]);
      let run: StoreRun;
      try {
        run = await this.store.runs.getRun(runId);
      } catch (error) {
        if (error instanceof ApiError && error.status === 404) return unavailable();
        throw error;
      }
      if (
        viewer === undefined ||
        viewer.org_id !== orgId ||
        !canReadOwned(viewer, run.user_id) ||
        (run.internal && !readsWholeOrg(viewer))
      ) {
        return unavailable();
      }
      const thread =
        run.thread_id === null
          ? null
          : await this.ctx.conversationHistory.threadOfRun(viewer.org_id, run.thread_id, readsWholeOrg(viewer));
      if (sink.runView !== runId) return;
      sink.runViewChat = thread?.chat_id ?? null;
      const steps = runStepsWire(await this.store.runs.runSteps(run));
      if (sink.runView !== runId) return;
      const frame = { type: "activity_run", run: runWire(run), counts: null, steps } as const;
      sendChanged(sink, "activity_run:detail", frame, seed);
    });
  }

  syncConversation(user: UserRow, sink: SocketSink, chatId: string, seed = true): Promise<void> {
    return this.chains.run(`activity-conversation:${chatId}`, "sync_activity_conversation", async () => {
      if (sink.activityConversation !== chatId) return;
      const viewer = seed ? (await this.ctx.identity.getUsers([user.id]))[0] : user;
      const page =
        viewer === undefined || viewer.org_id !== user.org_id
          ? null
          : await this.ctx.conversationHistory.detail(viewer, chatId, { limit: ACTIVITY_CONVERSATION_PAGE });
      if (sink.activityConversation !== chatId) return;
      sendChanged(
        sink,
        "activity_conversation",
        {
          type: "activity_conversation",
          chat_id: chatId,
          detail: page === null ? null : {
            conversation: page.header,
            related_threads: page.relatedThreads,
            items: page.items,
            events: page.events,
            has_more: page.hasMore,
          },
        },
        seed,
      );
    });
  }

  async memberProfileChanged(orgId: string, userId: string): Promise<void> {
    await Promise.all(this.ctx.hub.memberSinksOfUser(userId).flatMap((sink) =>
      sink.runView === null ? [] : [this.syncRun(orgId, userId, sink, sink.runView, false)],
    ));
    const chats = new Set<string>();
    for (const viewerId of this.ctx.hub.memberUsersOfOrg(orgId)) {
      for (const sink of this.ctx.hub.memberSinksOfUser(viewerId)) {
        const chatId = sink.activityConversation;
        if (typeof chatId !== "string") continue;
        // A role change can affect what this member is allowed to watch.
        if (viewerId === userId) this.conversationChanged(chatId);
        else chats.add(chatId);
      }
    }
    if (chats.size === 0) return;
    for (const id of await this.ctx.conversationHistory.watchedChatsOwnedBy(orgId, userId, [...chats])) {
      this.conversationChanged(id);
    }
  }

  async syncActivityList(user: UserRow, sink: SocketSink, seed = false): Promise<void> {
    const query = sink.activityList;
    if (query === null) return;
    await this.chains.run(`activity-list:${user.id}`, "activity_list", async () => {
      if (sink.activityList !== query) return;
      const days = query.period === "24h" ? 1 : query.period === "7d" ? 7 : 30;
      let conversations: ActivityConversationRow[];
      let total: number;
      try {
        const viewer = seed ? (await this.ctx.identity.getUsers([user.id]))[0] : user;
        if (viewer?.org_id !== user.org_id) return;
        const result = await this.ctx.conversationHistory.list({
          orgId: viewer.org_id, userId: ownerScope(viewer), from: new Date(Date.now() - days * 86_400_000),
          includeBackground: query.background && readsWholeOrg(viewer),
          agentId: query.agent_id, query: query.query, limit: query.limit, offset: 0,
        });
        conversations = await withConversationTotals(this.ctx.trace, user.org_id, result.rows);
        total = result.total;
      } catch (error) {
        // The page offers a retry instead of waiting for a frame that will
        // not come. It shares the list's key, so the next list that reads
        // whole replaces it even when its content is unchanged. The chain
        // still reports the failure to the log.
        if (sink.activityList === query) {
          sendChanged(sink, "activity_list", { type: "activity_list_unavailable", query }, seed);
        }
        throw error;
      }
      if (sink.activityList !== query) return;
      sendChanged(sink, "activity_list", { type: "activity_list", query, conversations, total }, seed);
    });
  }

  activityListChanged(orgId?: string): void {
    const readers = this.ctx.hub.memberUsers().filter((member) => (orgId === undefined || member.orgId === orgId) &&
      this.ctx.hub.memberSinksOfUser(member.userId).some((sink) => sink.activityList !== null));
    if (readers.length === 0) return;
    this.coalesce(`activity-list-refresh:${orgId ?? "all"}`, async () => {
      const users = await this.ctx.identity.getUsers(readers.map((member) => member.userId)).catch(() => {
        // No viewer row, so every watching socket hears that its list could
        // not be read rather than keeping a stale one. The report joins the
        // user's list chain, so a newer sync still wins.
        for (const member of readers) {
          const sinks = this.ctx.hub
            .memberSinksOfUser(member.userId)
            .filter((sink) => sink.activityList !== null);
          if (sinks.length === 0) continue;
          void this.chains.run(`activity-list:${member.userId}`, "activity_list", async () => {
            for (const sink of sinks) {
              const query = sink.activityList;
              if (query !== null) {
                sendChanged(sink, "activity_list", { type: "activity_list_unavailable", query });
              }
            }
          });
        }
        return [];
      });
      const orgByUser = new Map(readers.map(({ userId, orgId }) => [userId, orgId]));
      await Promise.all(users.flatMap((user) =>
        orgByUser.get(user.id) === user.org_id
          ? this.ctx.hub.memberSinksOfUser(user.id).map((sink) => this.syncActivityList(user, sink))
          : [],
      ));
    });
  }

  conversationChanged(chatId: string): void {
    if (
      !this.ctx.hub
        .memberUsers()
        .some(({ userId }) =>
          this.ctx.hub.memberSinksOfUser(userId).some((sink) => sink.activityConversation === chatId),
        )
    ) {
      return;
    }
    this.coalesce(`activity-conversation:${chatId}`, () =>
      this.chains.run(`activity-conversation-watchers:${chatId}`, "activity_conversation_changed", async () => {
        const readers = this.ctx.hub.memberUsers().flatMap(({ userId, orgId }) =>
          this.ctx.hub
            .memberSinksOfUser(userId)
            .filter((sink) => sink.activityConversation === chatId)
            .map((sink) => ({ userId, orgId, sink })),
        );
        if (readers.length === 0) return;
        const users = await this.ctx.identity.getUsers([...new Set(readers.map((reader) => reader.userId))]);
        await Promise.all(
          readers.map(({ userId, orgId, sink }) => {
            const user = users.find((candidate) => candidate.id === userId && candidate.org_id === orgId);
            return user === undefined ? undefined : this.syncConversation(user, sink, chatId, false);
          }),
        );
      }),
    );
  }

  async committedActivity(chatId: string): Promise<void> {
    const readers = this.ctx.hub
      .memberUsers()
      .flatMap(({ userId, orgId }) =>
        this.ctx.hub
          .memberSinksOfUser(userId)
          .flatMap((sink) =>
            sink.runViewChat === chatId && sink.runView !== null ? [{ userId, orgId, sink, runId: sink.runView }] : [],
          ),
      );
    this.conversationChanged(chatId);
    await Promise.all(readers.map(({ userId, orgId, sink, runId }) => this.syncRun(orgId, userId, sink, runId, false)));
  }

  private async sendRun(orgId: string, agentId: string, runId: string): Promise<void> {
    const users = this.ctx.hub.memberUsersOfOrg(orgId);
    if (users.length === 0) return;
    let run: StoreRun;
    try {
      run = await this.store.runs.getRun(runId);
    } catch {
      return;
    }
    if (run.agent_id !== agentId) return;
    const members = (await this.ctx.identity.getUsers(users)).filter(
      (member) =>
        member.org_id === orgId && canReadOwned(member, run.user_id) && (!run.internal || readsWholeOrg(member)),
    );
    if (members.length === 0) return;

    const [callCounts, counts, agentViewers] = await Promise.all([
      run.finished_at === null ? {} : this.callCounts(orgId, runId),
      run.thread_id === null ? null : this.ctx.conversationHistory.runCounts(run.thread_id),
      run.internal || run.user_id === null || !members.some((member) => member.id === run.user_id)
        ? []
        : this.store.grants.visibleUserIds(agentId, [run.user_id]),
    ]);
    const wire = { ...runWire(run), ...callCounts };
    for (const userId of agentViewers) this.send(userId, { type: "agent_run", run: wire });
    const frame = { type: "activity_run", run: wire, counts } as const;
    const detailSinks = members.flatMap(({ id }) => {
      const sinks = this.ctx.hub.memberSinksOfUser(id);
      for (const sink of sinks) sink.send(frame);
      return sinks.filter((sink) => sink.runView === run.id);
    });
    if (
      run.thread_id !== null &&
      members.some(({ id }) => this.ctx.hub.memberSinksOfUser(id).some((sink) => sink.activityConversation !== null))
    ) {
      const thread = await this.ctx.conversationHistory.threadOfRun(orgId, run.thread_id, true);
      if (thread !== null) this.conversationChanged(thread.chat_id);
    }
    if (detailSinks.length === 0) return;
    const steps = runStepsWire(await this.store.runs.runSteps(run));
    for (const sink of detailSinks) {
      if (sink.runView === run.id) sendChanged(sink, "activity_run:detail", { ...frame, steps });
    }
  }

  /** A finished run's model and tool call counts, from the same spans the
   *  trace list counts. Unreachable analytics leave the counts out: the
   *  frame still goes, and the client keeps the counts it has. */
  private async callCounts(
    orgId: string,
    runId: string,
  ): Promise<{ call_count?: number; tool_count?: number }> {
    let timer: NodeJS.Timeout | undefined;
    const timeout = new Promise<null>((resolve) => {
      timer = setTimeout(() => resolve(null), COUNTS_TIMEOUT_MS);
    });
    try {
      return (
        (await Promise.race([
          this.ctx.trace.callCounts(orgId, runId),
          timeout,
        ])) ?? {}
      );
    } catch {
      return {};
    } finally {
      clearTimeout(timer);
    }
  }

  private async sendRoutines(orgId: string, agentId: string): Promise<void> {
    const users = this.ctx.hub.memberUsersOfOrg(orgId);
    if (users.length === 0) return;
    const viewers = await this.store.grants.visibleUserIds(agentId, users);
    if (viewers.length === 0) return;
    const routines = (await this.store.runs.listRoutines(agentId)).map(
      routineWire,
    );
    const frame: WsServerMsg = {
      type: "agent_routines",
      agent_id: agentId,
      routines,
    };
    for (const userId of viewers)
      this.sendKeyed(userId, `agent_routines:${agentId}`, frame);
  }

  private async sendThreads(viewer: UserRow, agentId: string): Promise<void> {
    if (!this.connected(viewer.id)) return;
    const threads = (await this.store.threads.displayThreads(agentId, viewer)).map(wireThread);
    this.sendKeyed(viewer.id, `agent_threads:${agentId}`, {
      type: "agent_threads",
      agent_id: agentId,
      threads,
    });
  }

  private async sendSkillCatalogs(
    orgId: string,
    userIds: string[],
  ): Promise<void> {
    const members = userIds.filter((userId) => this.connected(userId));
    if (members.length === 0) return;
    const [items, installs] = await Promise.all([
      this.ctx.skills.catalog(orgId, null),
      this.ctx.skills.installsForUsers(orgId, members),
    ]);
    for (const userId of members) {
      this.sendKeyed(userId, "skill_catalog", {
        type: "skill_catalog",
        items,
        installs: installs.get(userId) ?? [],
      });
    }
  }

  private async sendAppLists(orgId: string, userIds: string[]): Promise<void> {
    const members = userIds.filter((userId) => this.connected(userId));
    if (members.length === 0) return;
    const lists = await this.ctx.apps.listVisible(orgId, members);
    for (const userId of members) {
      this.sendKeyed(userId, "app_list", {
        type: "app_list",
        apps: lists.get(userId) ?? [],
      });
    }
  }

  private connected(userId: string): boolean {
    return this.ctx.hub.memberSinksOfUser(userId).length > 0;
  }

  private send(userId: string, frame: WsServerMsg): void {
    for (const sink of this.ctx.hub.memberSinksOfUser(userId)) sink.send(frame);
  }

  /** Sends a whole-value frame to each of the user's sockets that does not
   *  already hold it. */
  private sendKeyed(userId: string, key: string, frame: WsServerMsg): void {
    for (const sink of this.ctx.hub.memberSinksOfUser(userId))
      sendChanged(sink, key, frame);
  }
}
