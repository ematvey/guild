import { Client, credentials, Metadata } from "@grpc/grpc-js";
import protobuf from "protobufjs";
import { agentThreadForChat } from "../agents/store/bindings.js";
import type { AgentRunStore } from "../agents/store/runs.js";
import type { AgentStore } from "../agents/store.js";
import { hostedFilesOriginFor, type Config, type KagentConfig } from "../config.js";
import { kagentEventId, type KagentCommand, type TurnCommand } from "../platform/store/turn-commands.js";
import { setTimeout as delay } from "node:timers/promises";
import type { Logger } from "pino";
import type { GenerationStreamSink, LiveBuffers } from "../chats/bridge.js";
import type { ObjectStore } from "../platform/s3.js";
import { buildTurnText } from "../chats/turn-text.js";
import { memberMessageEntry, memberMessageOf } from "../chats/member-message.js";
import { withTransaction, type PlatformPool } from "../platform/db.js";
import { hostedFileUrl } from "../platform/store/attachments.js";
import type { IdpRecheck } from "../platform/idp-recheck.js";
import { insertEvent } from "../platform/store/thread.js";
import { approvalDecisionEvent, approvalRequestEvent, assistantMessageEvent, threadEventText, toolResultEvent, turnErrorEvent, userMessageEvent } from "../platform/domain/thread-events.js";
import { modalityOf } from "../platform/domain/mime.js";
import { sortedJson } from "../platform/domain/json.js";
import { ApiError } from "../platform/errors.js";
import type { createStores } from "../platform/stores.js";
import { evaluateExecute, type ExecPolicy } from "../execpolicy/matcher.js";
import { judgeToolApproval } from "./approvals.js";
import { generateThreadTitle } from "./title.js";
import { AgentMemory } from "./memory.js";
import { GUILD_WORKSPACE_CONTEXT, THREAD_FILES_GUIDANCE, THREAD_HISTORY_GUIDANCE, THREAD_MEMORY_GUIDANCE, THREAD_MEMBER_MESSAGE_LABEL, kagentMemberKey, AGENT_AVAILABILITY, AGENT_DISPLAY_NAMES, agentDisplayNames, kagentRegistry, answerText, artifactReasoningSummary, askUserRequest, hitlPayload, HITL_EXTENSION, Kagent, taskUsage, validQuestionAnswers, type A2aMessage, type A2aPart, type A2aTask, type A2aUpdate } from "./kagent.js";
import type { SubmitTurnInput } from "./turn-backend.js";

const sessionNameRequest = protobuf.parse(`
  syntax = "proto3";
  message UpdateSessionNameRequest { string session_id = 1; string name = 2; }
`).root.lookupType("UpdateSessionNameRequest");

const historyMessages = 12;
const historyMessageChars = 1_000;
const terminal = new Set(["TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_REJECTED"]);

function stopRequested(payload: unknown): boolean {
  return !!payload && typeof payload === "object" && "kagent_stop_requested" in payload
    && payload.kagent_stop_requested === true;
}

function messageActivity(message?: A2aMessage): A2aPart[] {
  return message?.role === "ROLE_AGENT" && !message.metadata?.[HITL_EXTENSION] ? message.parts : [];
}

function hasToolActivity(parts: A2aPart[]): boolean {
  return parts.some((part) => {
    const kind = part.metadata?.["kagent.dev/a2a/part-type"];
    return kind === "function_call" || kind === "function_response";
  });
}

function taskActivity(task: A2aTask): A2aPart[] {
  return [...(task.history ?? []).flatMap(messageActivity), ...messageActivity(task.status.message),
    ...(task.artifacts ?? []).flatMap((artifact) => artifact.parts)];
}

/** ADK includes tool rounds in the Task's artifacts. Text through the
 * last tool round is commentary. Subsequent artifacts compose the answer. */
function answerTail<T>(items: readonly T[], hasTool: (item: T) => boolean): readonly T[] {
  return items.slice(items.findLastIndex(hasTool) + 1);
}

function toolCommentary(artifacts: NonNullable<A2aTask["artifacts"]>): Map<string, string> {
  const commentary = new Map<string, string>();
  let text = "";
  for (const artifact of artifacts) {
    text += answerText(artifact.parts);
    for (const part of artifact.parts) {
      if (part.metadata?.["kagent.dev/a2a/part-type"] !== "function_call") continue;
      const data = part.data as { id?: unknown; name?: unknown } | undefined;
      if (typeof data?.id === "string" && data.name !== "ask_user" && text.trim()) {
        commentary.set(data.id, text);
      }
      text = "";
    }
    if (hasToolActivity(artifact.parts)) text = "";
  }
  return commentary;
}

/** Projects kagent's task into Guild's Thread and existing member feed.
 * An interrupted stream is reconciled with kagent and is never resent. */
export class KagentTurns {
  private readonly projectingApprovals = new Map<string, Promise<void>>();
  private readonly resuming = new Set<string>();
  private readonly live = new Map<string, LiveBuffers & { commandId: string; artifacts: Map<string, LiveBuffers & { toolActivity: boolean }> }>();
  private memoryRequested = false;
  private memoryWorker: Promise<void> | undefined;
  private readonly settling = new Set<string>();
  private readonly sessionClient: Client;
  private readonly naming = new Set<string>();
  private readonly shutdown = new AbortController();
  private readonly watching = new Set<Promise<void>>();
  sink: GenerationStreamSink | null = null;
  ended: ((chatId: string, failed: boolean) => Promise<void>) | null = null;

  constructor(
    private readonly config: KagentConfig,
    private readonly pool: PlatformPool,
    private readonly stores: Pick<ReturnType<typeof createStores>, "chats" | "threads" | "conversations" | "turnCommands" | "identity" | "orgs" | "attachments" | "kv" | "oidc" | "orgKv">,
    private readonly agents: Pick<AgentStore, "requireAccess" | "runs">,
    private readonly log: Logger,
    private readonly memoryConfig: Config["hindsight"],
    private readonly oidc: Config["oidc"],
    private readonly idpRecheck: Pick<IdpRecheck, "exchangeMcpToken">,
    private readonly objects: ObjectStore,
    private readonly execPolicy: ExecPolicy | null = null,
  ) {
    const url = new URL(config.url);
    this.sessionClient = new Client(url.host, url.protocol === "https:" ? credentials.createSsl() : credentials.createInsecure());
  }

  syncTitle(chatId: string): void {
    this.observe(this.writeSessionTitle(chatId));
  }

  private writeSessionTitle(chatId: string): Promise<void> {
    return this.stores.conversations.withSessionTitle(chatId, async (thread) => {
      if (this.shutdown.signal.aborted) return;
      const metadata = new Metadata({ waitForReady: true });
      metadata.set("x-user-id", `${thread.org_id}:${thread.user_id}`);
      await new Promise<void>((resolve, reject) => {
        this.sessionClient.makeUnaryRequest(
          "/kagent.api.v1.SessionService/UpdateSessionName",
          (request) => Buffer.from(sessionNameRequest.encode(request).finish()),
          () => undefined,
          { sessionId: thread.kagent_session_id, name: thread.title ?? "" },
          metadata, { deadline: Date.now() + 4_000 },
          (err) => err ? reject(err) : resolve(),
        );
      });
    });
  }

  private async reconcileSessionTitles(): Promise<void> {
    for (const chatId of await this.stores.conversations.titledSessions()) {
      if (this.shutdown.signal.aborted) return;
      await this.writeSessionTitle(chatId).catch((err: unknown) => {
        this.log.warn({ err, chatId }, "kagent Session title unavailable");
      });
    }
  }

  private client(command: KagentCommand, agent: string): Kagent {
    const [namespace, name] = agent.includes("/") ? agent.split("/") : ["kagent", agent];
    return new Kagent(this.config.url, namespace!, name!, kagentMemberKey(command.org_id, command.user_id));
  }

  private async delegatedBearer(command: KagentCommand): Promise<string | undefined> {
    const exchange = this.oidc?.mcpExchange;
    if (!exchange || exchange.gatewayKey) return;
    const member = await this.stores.identity.getUser(command.user_id);
    if (member.org_id === command.org_id) return this.idpRecheck.exchangeMcpToken(member);
  }

  private observe(work: Promise<void>): void {
    const tracked = work.catch((err: unknown) => this.log.warn({ err }, "kagent projection interrupted"));
    this.watching.add(tracked);
    void tracked.finally(() => this.watching.delete(tracked));
  }

  async submit(
    chatId: string, orgId: string, requestId: string, request: unknown,
    payload: Record<string, unknown>, kagentAgentUid?: string,
  ): Promise<TurnCommand> {
    const owner = await this.stores.chats.ownerOf(chatId);
    if (!owner || owner.org_id !== orgId) throw ApiError.notFound("no such thread");
    const ref = await agentThreadForChat(this.pool, chatId);
    if (!ref || ref.org_id !== orgId || ref.user_id !== owner.user_id) throw ApiError.notFound("no such Agent Thread");
    const { agent } = await this.agents.requireAccess(await this.stores.identity.getUser(owner.user_id), ref.agent_id, "use");
    if (agent.status !== "active") throw ApiError.conflict("agent_inactive", "This Agent is inactive");
    let target = this.config.agents.get(agent.id) ?? (agent.is_personal ? this.config.personalAgent : undefined);
    if (!target) throw ApiError.conflict("agent_not_configured", "This Agent has no kagent mapping");
    const session = await this.stores.conversations.sessionOf(chatId, orgId, owner.user_id);
    if (!session) throw ApiError.notFound("no such thread");
    const managed = this.config.managedAgent;
    const selectable = managed && agent.is_personal && !this.config.agents.has(agent.id)
      && !session.agent && orgId === await this.stores.oidc.firstOrgId();
    if (kagentAgentUid && !selectable) {
      throw ApiError.conflict("agent_selection_locked", "Select a registry Agent when starting a new personal Thread");
    }
    if (selectable) {
      const [saved, names] = await Promise.all([this.stores.kv.get(AGENT_AVAILABILITY), this.stores.kv.get(AGENT_DISPLAY_NAMES)]);
      const options = (await kagentRegistry(managed, saved, agentDisplayNames(names))).filter((entry) => entry.available && entry.ready);
      const chosen = kagentAgentUid
        ? options.find((entry) => entry.uid === kagentAgentUid)
        : options.find((entry) => entry.target === target) ?? options.find((entry) => entry.guildProvisioned);
      if (!chosen) throw ApiError.conflict("agent_unavailable", "Choose an available kagent Agent");
      target = chosen.target;
    }
    const accepted = await this.stores.turnCommands.accept(requestId, orgId, owner.user_id, chatId, request, {
      ...payload, kagent_target: session.agent ?? target, agent_id: agent.id,
    });
    await this.drain(chatId).catch((err: unknown) => {
      this.log.warn({ err, chatId }, "Queued Turn admission deferred");
      this.observe(delay(1_000, undefined, { signal: this.shutdown.signal }).then(() => this.drain(chatId)));
    });
    return await this.stores.turnCommands.byId(requestId, chatId).catch(() => undefined) ?? accepted;
  }

  private async drain(chatId: string): Promise<void> {
    if (this.shutdown.signal.aborted) return;
    const command = await this.stores.turnCommands.admitKagent(chatId);
    if (!command) return;
    this.observe(this.runQueued(command));
  }

  private async runQueued(command: KagentCommand): Promise<void> {
    const chatId = command.chat_id;
    try {
      const ref = await agentThreadForChat(this.pool, chatId);
      const payload = command.payload;
      if (!ref || ref.agent_id !== payload?.agent_id || ref.org_id !== command.org_id || ref.user_id !== command.user_id
          || !command.kagent_target) throw new Error("Queued Turn lost its Agent binding");
      if (payload.project_id && !command.project_context) throw new Error("Queued Turn Project is unavailable");
      const member = await this.stores.identity.getUser(command.user_id);
      const { agent } = await this.agents.requireAccess(member, ref.agent_id, "use");
      if (agent.status !== "active") throw new Error("Queued Turn Agent is inactive");
      const session = await this.stores.conversations.sessionOf(chatId, command.org_id, command.user_id);
      if (!session) throw new Error("Queued Turn lost its Thread session");
      const ids = payload.attachment_ids ?? [];
      const { chips, inline, images } = await buildTurnText(this.objects, command.org_id, ids,
        ids.length ? await this.stores.attachments.list(command.org_id, chatId) : []);
      const content = [command.member_text, inline].filter(Boolean).join("\n\n");
      await this.send(command, {
        requestId: command.id, content, images,
        entry: memberMessageEntry({ message_id: command.id, text: content, attachments: chips }),
      }, agent.id, command.kagent_target, session.sessionId);
    } catch (err) {
      if (this.shutdown.signal.aborted) return;
      this.log.warn({ err, chatId, commandId: command.id }, "Queued Turn interrupted");
      if (!command.kagent_task_id) await this.settle(command, null);
      else await this.follow(command, this.client(command, command.kagent_target!));
    }
  }

  private async nameThread(command: KagentCommand): Promise<void> {
    const chat = command.chat_id;
    if (this.naming.has(chat)) return;
    this.naming.add(chat);
    try {
      const first = await this.stores.chats.firstMessageForTitle(command.org_id, chat);
      if (!first) return;
      const title = await generateThreadTitle(first, this.config.titleModel, this.shutdown.signal).catch((err: unknown) => {
        this.log.warn({ err, chat }, "Thread title gateway unavailable");
        return "";
      });
      if (title && !this.shutdown.signal.aborted) {
        await this.stores.chats.setGeneratedTitle(command.org_id, chat, title);
        this.syncTitle(chat);
      }
    } finally {
      this.naming.delete(chat);
    }
  }

  private async quotePriorMessages(command: KagentCommand): Promise<string | undefined> {
    const { rows } = await this.stores.threads.listEventPage(command.org_id, command.chat_id, {
      limit: historyMessages,
      types: ["user_message", "assistant_message"],
    });
    const messages = rows.flatMap(({ id, event }) => {
      if (id === command.id) return [];
      const content = threadEventText(event.type, event).trim();
      if (!content) return [];
      return [{
        speaker: event.type === "user_message" ? "member" : "assistant",
        text: content.length > historyMessageChars ? `${content.slice(0, historyMessageChars)}…` : content,
      }];
    });
    if (messages.length === 0) return undefined;
    return `${THREAD_HISTORY_GUIDANCE}\n${JSON.stringify(messages)}`;
  }

  private async send(command: KagentCommand, input: SubmitTurnInput, agentId: string, agent: string, sessionId: string | null): Promise<void> {
    const chat = command.chat_id;
    const client = this.client(command, agent);
    const message = memberMessageOf(input.entry);
    const query = command.member_text ?? message?.text ?? input.content;
    const memoryConfig = this.memoryConfig;
    const memory = memoryConfig && new AgentMemory(memoryConfig.url, {
      kind: "private", orgId: command.org_id, agentId, memberId: command.user_id,
    }, memoryConfig.apiKey);
    const published = memoryConfig && new AgentMemory(memoryConfig.url, {
      kind: "published", orgId: command.org_id, agentId,
    }, memoryConfig.apiKey);
    const recall = (bank?: AgentMemory) => bank?.recall(query).catch((err: unknown) => {
      this.log.warn({ err, chat }, "memory recall unavailable");
      return [];
    });
    const history = sessionId ? undefined : this.quotePriorMessages(command).catch((err: unknown) => {
      this.log.warn({ err, chat }, "prior Thread messages unavailable");
      return undefined;
    });
    const managed = this.config.managedAgent;
    const workspace = managed && (agent === managed.target || agent.startsWith(managed.target + "-"))
      ? Promise.all([this.stores.orgs.get(command.org_id), this.stores.identity.getUser(command.user_id)])
          .then(([org, member]) => `${GUILD_WORKSPACE_CONTEXT}\n${JSON.stringify({
            organization: org.name,
            member: member.display_name?.trim() || member.email,
            project: command.project_context ?? null,
          })}`)
          .catch((err: unknown) => {
            this.log.warn({ err, chat }, "Guild workspace context unavailable");
            return command.project_context
              ? `${GUILD_WORKSPACE_CONTEXT}\n${JSON.stringify({ project: command.project_context })}`
              : undefined;
          })
      : undefined;
    const [privateFacts, sharedFacts, quote, workspaceContext] = await Promise.all([
      recall(memory), recall(published), history, workspace,
    ]);
    const context = {
      private: privateFacts ?? [],
      published: sharedFacts ?? [],
    };
    const text = context.private.length || context.published.length
      ? `${THREAD_MEMORY_GUIDANCE}\n${JSON.stringify(context)}\n\n${THREAD_MEMBER_MESSAGE_LABEL}\n${input.content}`
      : input.content;
    const filesOrigin = hostedFilesOriginFor(this.config, agent);
    const files = filesOrigin ? {
      list_url: hostedFileUrl(filesOrigin),
      upload_url: hostedFileUrl(filesOrigin, command.id),
      current: message?.attachments.map(({ id, filename }) => ({ filename, download_url: hostedFileUrl(filesOrigin, id) })) ?? [],
    } : undefined;
    let task: A2aTask | undefined;
    let updateUsage: ReturnType<typeof taskUsage>;
    this.openStream(command);
    try {
      await this.projectRun(command);
      await this.stores.threads.appendEvent(chat, userMessageEvent(message?.text ?? input.content, message?.attachments), command.id);
      this.observe(this.nameThread(command));
      const traceparent = await this.agents.runs.hostedTraceparent(command.id);
      const bearer = await this.delegatedBearer(command);
      for await (const event of client.send({
        messageId: command.id,
        role: "ROLE_USER",
        parts: [
          { text: [
            workspaceContext,
            quote,
            text,
            files ? `${THREAD_FILES_GUIDANCE}\n${JSON.stringify(files)}` : undefined,
          ].filter((part): part is string => part !== undefined && part !== "").join("\n\n") },
          ...input.images.map(({ data, mimeType, filename }) => ({ raw: data, mediaType: mimeType, filename })),
        ],
        ...(sessionId ? { contextId: sessionId } : {}),
      }, this.shutdown.signal, traceparent, bearer)) {
        if (event.task) task = event.task;
        const status = event.statusUpdate;
        if (status && terminal.has(status.status.state)) updateUsage = taskUsage(status.metadata) ?? updateUsage;
        const update = event.artifactUpdate ?? status;
        const taskId = event.task?.id ?? update?.taskId;
        const contextId = event.task?.contextId ?? update?.contextId;
        if (!command.kagent_task_id && taskId && contextId) {
          await this.link(command, agent, contextId, taskId);
          const current = await this.stores.turnCommands.byId(command.id, chat);
          if (stopRequested(current?.payload)) break;
        }
        await this.projectUpdate(command, event);
      }
    } catch (err) {
      this.log.warn({ err, chat }, "kagent send stream interrupted");
    }
    if (this.shutdown.signal.aborted) return;
    if (command.kagent_task_id && task && terminal.has(task.status.state)) {
      try {
        await this.settle(command, task, updateUsage);
        return;
      } catch (err) {
        this.log.warn({ err, chat }, "kagent terminal projection interrupted");
      }
    }
    if (command.kagent_task_id) return this.follow(command, client, false, updateUsage);
    await this.recoverAdmission(command, client, agent, sessionId);
  }

  private async link(command: KagentCommand, agent: string, sessionId: string, taskId: string): Promise<void> {
    await this.stores.conversations.linkTask({
      chatId: command.chat_id, orgId: command.org_id, memberId: command.user_id,
      commandId: command.id, agent, sessionId, taskId,
    });
    command.kagent_task_id = taskId;
    this.syncTitle(command.chat_id);
  }

  /** After an uncertain send, recover its Task from kagent's stored message
   * identity. A successful empty lookup may precede delayed admission. */
  private async recoverAdmission(command: KagentCommand, client: Kagent, agent: string, sessionId: string | null): Promise<void> {
    const signal = this.shutdown.signal;
    const since = new Date(command.created_at.getTime() - 60_000).toISOString();
    const traceparent = await this.agents.runs.hostedTraceparent(command.id);
    let absentSince: number | undefined;
    let backoff = 250;
    while (!signal.aborted) {
      try {
        const task = await client.findTask(sessionId, command.id, since, AbortSignal.any([signal, AbortSignal.timeout(15_000)]), traceparent);
        if (task) {
          await this.link(command, agent, task.contextId, task.id);
          return this.follow(command, client, true);
        }
        absentSince ??= Date.now();
        if (Date.now() - absentSince >= 30_000) {
          await this.settle(command, null);
          return;
        }
      } catch (err) {
        if (signal.aborted) return;
        absentSince = undefined;
        this.log.warn({ err, chat: command.chat_id }, "kagent Task lookup interrupted");
      }
      await delay(backoff, undefined, { signal }).catch(() => {});
      backoff = Math.min(backoff * 2, 5_000);
    }
  }

  private approvalCalls(task: A2aTask) {
    if (task.status.state !== "TASK_STATE_INPUT_REQUIRED") return [];
    const pause = hitlPayload(task.status.message);
    if (pause?.type !== "tool_approval_request") return [];
    const nested = pause.nested as { tools?: unknown; subagent_name?: unknown } | undefined;
    const tools = nested?.tools ?? pause.tools;
    if (!Array.isArray(tools)) return [];
    const askedBy = typeof nested?.subagent_name === "string" ? nested.subagent_name : undefined;
    return tools.flatMap((raw) => {
      if (typeof raw !== "object" || raw === null || !("id" in raw) || !("name" in raw)
        || typeof raw.id !== "string" || typeof raw.name !== "string") return [];
      const callId = "call_id" in raw && typeof raw.call_id === "string" ? raw.call_id : undefined;
      return [{ id: raw.id, callId, name: raw.name, args: "args" in raw ? raw.args : {}, askedBy }];
    });
  }

  private callId(task: A2aTask, id: string): string {
    return `kagent:${task.id}:${id}`;
  }

  private pendingQuestion(task: A2aTask) {
    if (task.status.state !== "TASK_STATE_INPUT_REQUIRED") return;
    const question = askUserRequest(task.status.message);
    if (!question) return;
    return { ...question, requestId: kagentEventId(`question:${task.id}:${question.id}`) };
  }

  private async projectPause(command: KagentCommand, task: A2aTask): Promise<void> {
    const question = this.pendingQuestion(task);
    if (question) {
      await this.stores.threads.appendEvent(command.chat_id, {
        type: "question_request", request_id: question.requestId, questions: question.questions,
        ...(question.askedBy ? { asked_by: question.askedBy } : {}),
      }, question.requestId);
      return;
    }
    const calls = this.approvalCalls(task);
    if (!calls.length) return;
    const session = await this.stores.conversations.sessionOf(command.chat_id, command.org_id, command.user_id);
    if (!session?.agent) return;
    const target = session.agent.includes("/") ? session.agent : `kagent/${session.agent}`;
    const managed = this.config.managedAgent;
    const ownAgent = this.execPolicy && managed && (target === managed.target || target.startsWith(managed.target + "-"))
      && (await kagentRegistry(managed, null).catch(() => [])).some((agent) => agent.target === target && agent.guildProvisioned);
    const policy = await this.stores.chats.approvalPolicyOf(command.chat_id);
    for (const call of calls) {
      const id = this.callId(task, call.id);
      const current = this.projectingApprovals.get(id);
      if (current) {
        await current;
        continue;
      }
      const work = this.projectApproval(command, id, call, target, Boolean(ownAgent), policy)
        .finally(() => this.projectingApprovals.delete(id));
      this.projectingApprovals.set(id, work);
      await work;
    }
  }

  private async projectApproval(
    command: KagentCommand, id: string, call: ReturnType<KagentTurns["approvalCalls"]>[number],
    target: string, ownAgent: boolean, policy: Awaited<ReturnType<typeof this.stores.chats.approvalPolicyOf>>,
  ): Promise<void> {
    if (await this.stores.threads.approvalRequestJudge(command.chat_id, id) !== undefined) return;
    const args = JSON.stringify(sortedJson(call.args));
    const shell = ownAgent && !call.askedBy && call.name === "project_execute" && this.execPolicy
      ? evaluateExecute(this.execPolicy, call.args) : null;
    // Shared grants that explicitly require a human keep that requirement.
    const humanOnly = this.oidc?.mcpApprovals?.tools.has(`${target}:${call.name}`);
    const mode = policy?.chat_mode ?? policy?.user_policy?.default;
    const canJudge = policy && (mode === "approve_for_me" || (mode == null && policy.user_policy === null));
    const judge = !humanOnly && (shell === null || shell.kind === "prompt") && canJudge && this.config.titleModel
      ? await judgeToolApproval(this.config.titleModel, call.name, args,
        await this.stores.orgKv.get(command.org_id, "assistant_approval_policy_prompt"), this.shutdown.signal,
        await this.agents.runs.hostedTraceparent(command.id))
        .catch((err: unknown) => {
          this.log.warn({ error: err instanceof Error ? err.name : "UnknownError", chatId: command.chat_id }, "Approval judge unavailable");
          return undefined;
        })
      : undefined;
    const approved = shell?.kind === "deny" ? false
      : humanOnly ? undefined
      : shell?.kind === "allow" || mode === "full_access" || mode === "allow" || judge?.approve ? true : undefined;
    const request = { ...approvalRequestEvent(id, call.name, args, judge),
      ...(call.askedBy ? { asked_by: call.askedBy } : {}) };
    const requestId = kagentEventId(`approval:${id}`);
    await withTransaction(this.pool, async (db) => {
      await this.stores.turnCommands.lockHostedCommand(command.chat_id, command.id, db);
      const active = await db.query(`SELECT 1 FROM turn_commands WHERE id=$1 AND invocation_id=$2 AND status='running'
        AND COALESCE(payload->>'kagent_stop_requested','false') <> 'true'`, [command.id, command.invocation_id]);
      if (active.rowCount !== 1) return;
      const existing = await db.query("SELECT 1 FROM thread_events WHERE id=$1", [requestId]);
      if (existing.rowCount) return;
      await insertEvent(db, command.chat_id, requestId, request);
      if (approved !== undefined) {
        const reason = shell?.kind === "deny" ? shell.reason : judge?.reason;
        await insertEvent(db, command.chat_id, kagentEventId(`approval-auto:${id}`), approvalDecisionEvent(id, approved, reason));
      }
    });
  }

  private async recordCorporateDecision(
    command: KagentCommand, agent: string, sessionId: string | null,
    call: ReturnType<KagentTurns["approvalCalls"]>[number], approved: boolean,
  ): Promise<void> {
    const config = this.oidc?.mcpApprovals;
    if (!config || !this.oidc) return;
    const agentName = agent.includes("/") ? agent : `kagent/${agent}`;
    const binding = config.tools.get(`${agentName}:${call.name}`);
    if (!binding) return;
    const member = await this.stores.identity.oidcSubject(command.user_id, command.org_id, this.oidc.issuer);
    if (!member || !sessionId || !call.callId) {
      throw ApiError.conflict("approval_identity_unavailable", "The shared approval identity is unavailable");
    }
    const [target, tool] = binding.split("/");
    const post = (path: string, body: unknown) => fetch(config.origin + path, {
      method: "POST", redirect: "error", signal: AbortSignal.timeout(5_000),
      headers: { Authorization: `Bearer ${config.key}`, "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    const request = { member, actor_session: sessionId };
    const prepared = await post("/internal/requests", {
      ...request, call_id: call.callId, target, tool, arguments: call.args,
    });
    if (prepared.status !== 200 && prepared.status !== 201) {
      await prepared.body?.cancel();
      throw ApiError.conflict("shared_approval_unavailable", "The shared approval request could not be prepared");
    }
    const reference = await prepared.text();
    if (!/^[A-Za-z0-9_-]{32}$/.test(reference)) throw new Error("Invalid shared approval reference");
    const decision = await post("/internal/decisions", {
      ...request, reference, decision: approved ? "approved" : "denied",
    });
    if (decision.status !== 204) {
      await decision.body?.cancel();
      throw ApiError.conflict("shared_approval_unavailable", "The shared approval decision was rejected");
    }
  }

  private async pausedTask(chatId: string) {
    const [command] = await this.stores.turnCommands.activeKagent(chatId);
    if (!command?.kagent_task_id) return;
    const session = await this.stores.conversations.sessionOf(chatId, command.org_id, command.user_id);
    if (!session?.agent) return;
    const ref = await agentThreadForChat(this.pool, chatId);
    if (!ref || ref.org_id !== command.org_id || ref.user_id !== command.user_id) return;
    const { agent } = await this.agents.requireAccess(await this.stores.identity.getUser(command.user_id), ref.agent_id, "use");
    if (agent.status !== "active") throw ApiError.conflict("agent_inactive", "This Agent is inactive");
    const client = this.client(command, session.agent);
    const traceparent = await this.agents.runs.hostedTraceparent(command.id);
    const task = await client.task(command.kagent_task_id, AbortSignal.timeout(15_000), traceparent);
    const current = await this.stores.turnCommands.byId(command.id, chatId);
    if (task.status.state !== "TASK_STATE_INPUT_REQUIRED" || current?.status !== "running" ||
        current.invocation_id !== command.invocation_id || stopRequested(current.payload)) return;
    return { command, upstreamAgent: session.agent, sessionId: session.sessionId, client, traceparent, task };
  }

  private async pausedApproval(chatId: string, callId: string) {
    const pending = await this.pausedTask(chatId);
    if (!pending) return;
    const { task } = pending;
    const calls = this.approvalCalls(task);
    const call = calls.find((value) => this.callId(task, value.id) === callId);
    if (!call) return;
    return { ...pending, calls, call };
  }

  async recordApprovalDecision(chatId: string, callId: string, approved: boolean): Promise<void> {
    if (!this.oidc?.mcpApprovals || await this.stores.threads.latestApprovalDecision(chatId, callId)) return;
    const pending = await this.pausedApproval(chatId, callId);
    if (!pending) return;
    await this.recordCorporateDecision(pending.command, pending.upstreamAgent, pending.sessionId, pending.call, approved);
  }

  /** Resume the same upstream request once every displayed call has a recorded decision. */
  async approval(chatId: string, callId: string): Promise<void> {
    const pending = await this.pausedApproval(chatId, callId);
    if (!pending) return;
    const { command, client, traceparent, task, calls } = pending;
    const decisions = await Promise.all(calls.map((call) =>
      this.stores.threads.latestApprovalDecision(chatId, this.callId(task, call.id))));
    if (decisions.some((decision) => decision === null)) return;
    const approvals = calls.map((call, index) => {
      const decision = decisions[index]!;
      return { id: call.id, approved: decision.approved, ...(!decision.approved && decision.reason ? { rejection_reason: decision.reason } : {}) };
    });
    const message: A2aMessage = {
      messageId: kagentEventId(`approval-response:${calls.map((call) => this.callId(task, call.id)).join("\n")}`),
      taskId: task.id,
      contextId: task.contextId,
      role: "ROLE_USER",
      extensions: [HITL_EXTENSION],
      parts: [{ text: "Guild resolved the tool approval request." }],
      metadata: { [HITL_EXTENSION]: { type: "tool_approval_response", approvals } },
    };
    this.resumePending(command, client, message, traceparent);
  }

  async answerQuestion(chatId: string, requestId: string, answers: unknown): Promise<void> {
    const pending = await this.pausedTask(chatId);
    const question = pending && this.pendingQuestion(pending.task);
    if (!pending || !question || question.requestId !== requestId) {
      if (await this.stores.threads.questionAnswer(chatId, requestId)) return;
      throw ApiError.conflict("question_not_pending", "The Agent is no longer waiting for this answer");
    }
    if (!validQuestionAnswers(question.questions, answers)) {
      throw ApiError.badRequest("Provide at least one answer and follow each question’s selection rules");
    }
    const { command, client, task, traceparent } = pending;
    const row = await withTransaction(this.pool, async (db) => {
      await this.stores.turnCommands.lockHostedCommand(chatId, command.id, db);
      const current = await this.stores.turnCommands.byId(command.id, chatId, db);
      if (current?.status !== "running" || current.invocation_id !== command.invocation_id || stopRequested(current.payload)) {
        throw ApiError.conflict("question_not_pending", "The Agent is no longer waiting for this answer");
      }
      return insertEvent(db, chatId, kagentEventId(`question-answer:${requestId}`), {
        type: "question_answer", request_id: requestId, answers,
      });
    });
    if (row.event.type !== "question_answer") throw ApiError.internal("Question answer did not persist");
    this.resumeQuestion(command, client, task, question, row.event.answers, traceparent);
  }

  private resumeQuestion(
    command: KagentCommand, client: Kagent, task: A2aTask, question: { id: string; requestId: string },
    answers: string[][], traceparent?: string,
  ): void {
    this.resumePending(command, client, {
      messageId: kagentEventId(`question-response:${question.requestId}`),
      taskId: task.id,
      contextId: task.contextId,
      role: "ROLE_USER",
      extensions: [HITL_EXTENSION],
      parts: [{ text: "The Thread owner answered the questions." }],
      metadata: { [HITL_EXTENSION]: { type: "ask_user_response", id: question.id,
        // kagent requires a nonempty positional answer for each question.
        answers: answers.map((answer) => ({ answer: answer.length ? answer : ["(Skipped by the user)"] })) } },
    }, traceparent);
  }

  private resumePending(command: KagentCommand, client: Kagent, message: A2aMessage, traceparent?: string): void {
    if (this.resuming.has(message.messageId)) return;
    this.resuming.add(message.messageId);
    this.observe(this.resume(command, client, message, traceparent).finally(() => this.resuming.delete(message.messageId)));
  }

  private async resume(command: KagentCommand, client: Kagent, message: A2aMessage, traceparent?: string): Promise<void> {
    this.openStream(command);
    let task: A2aTask | undefined;
    let usage: ReturnType<typeof taskUsage>;
    try {
      const bearer = await this.delegatedBearer(command);
      for await (const update of client.send(message, this.shutdown.signal, traceparent, bearer)) {
        if (update.task) task = update.task;
        const status = update.statusUpdate;
        if (status && terminal.has(status.status.state)) usage = taskUsage(status.metadata) ?? usage;
        await this.projectUpdate(command, update);
      }
    } catch (err) {
      this.log.warn({ err, chat: command.chat_id }, "kagent human input stream interrupted");
    }
    if (this.shutdown.signal.aborted) return;
    if (task && terminal.has(task.status.state)) await this.settle(command, task, usage);
    else await this.follow(command, client, false, usage);
  }

  private async follow(
    command: KagentCommand, client: Kagent, recoverDecision = false, usage?: ReturnType<typeof taskUsage>,
  ): Promise<void> {
    const id = command.kagent_task_id;
    if (!id) return this.settle(command, null);
    const signal = this.shutdown.signal;
    const traceparent = await this.agents.runs.hostedTraceparent(command.id);
    let backoff = 250;
    while (!signal.aborted) {
      try {
        const current = await this.stores.turnCommands.byId(command.id, command.chat_id);
        if (current?.status !== "running" || current.invocation_id !== command.invocation_id) return;
        const cancelling = stopRequested(current.payload);
        const deadline = AbortSignal.any([signal, AbortSignal.timeout(15_000)]);
        const task = await client.task(id, deadline, traceparent);
        if (terminal.has(task.status.state)) {
          await this.settle(command, task, usage);
          return;
        }
        if (cancelling) {
          const stopped = await client.cancel(id, AbortSignal.any([signal, AbortSignal.timeout(15_000)]), traceparent);
          if (terminal.has(stopped.status.state)) {
            await this.settle(command, stopped, usage);
            return;
          }
          await delay(backoff, undefined, { signal });
          backoff = Math.min(backoff * 2, 5_000);
          continue;
        }
        await this.projectRun(command);
        if (task.status.state === "TASK_STATE_INPUT_REQUIRED") {
          await this.projectActivity(command, taskActivity(task), task.artifacts);
          await this.projectPause(command, task);
          const question = this.pendingQuestion(task);
          const first = this.approvalCalls(task)[0];
          if (question && recoverDecision) {
            const answers = await this.stores.threads.questionAnswer(command.chat_id, question.requestId);
            if (answers) this.resumeQuestion(command, client, task, question, answers, traceparent);
          } else if (first) await this.approval(command.chat_id, this.callId(task, first.id));
          return;
        }
        this.openStream(command);
        await this.projectUpdate(command, { task });
        for await (const event of client.subscribe(id, signal, traceparent)) {
          await this.projectUpdate(command, event);
          const status = event.statusUpdate;
          if (status && terminal.has(status.status.state)) usage = taskUsage(status.metadata) ?? usage;
          if (event.task && terminal.has(event.task.status.state)) {
            await this.settle(command, event.task, usage);
            return;
          }
          const state = event.task?.status.state ?? status?.status.state;
          if (state && (terminal.has(state) || state === "TASK_STATE_INPUT_REQUIRED")) break;
        }
        backoff = 250;
      } catch (err) {
        if (signal.aborted) return;
        this.log.warn({ err, chat: command.chat_id }, "kagent Task observation interrupted");
      }
      await delay(backoff, undefined, { signal }).catch(() => {});
      backoff = Math.min(backoff * 2, 5_000);
    }
  }

  private async settle(
    command: KagentCommand, task: A2aTask | null, updateUsage?: ReturnType<typeof taskUsage>,
  ): Promise<void> {
    if (this.settling.has(command.id)) return;
    this.settling.add(command.id);
    try {
      const current = await this.stores.turnCommands.byId(command.id, command.chat_id);
      if (current?.status === "running" && current.invocation_id === command.invocation_id) {
        await this.projectOutcome(command, task, taskUsage(task?.metadata) ?? updateUsage);
      }
    } finally {
      this.settling.delete(command.id);
    }
  }

  private async projectRun(command: KagentCommand, outcome?: Parameters<AgentRunStore["projectHostedRun"]>[1]): Promise<void> {
    const thread = await agentThreadForChat(this.pool, command.chat_id);
    if (thread?.org_id !== command.org_id || thread.user_id !== command.user_id) return;
    await this.agents.runs.projectHostedRun({
      id: command.id,
      agent_id: thread.agent_id,
      user_id: thread.user_id,
      thread_id: thread.thread_id,
      started_at: command.created_at,
    }, outcome);
  }

  private async projectUpdate(command: KagentCommand, event: A2aUpdate): Promise<void> {
    await this.projectActivity(command, event.task ? taskActivity(event.task) : [
      ...messageActivity(event.statusUpdate?.status.message), ...(event.artifactUpdate?.artifact.parts ?? []),
    ], event.task?.artifacts ?? (event.artifactUpdate ? [event.artifactUpdate.artifact] : []));
    const status = event.task?.status ?? event.statusUpdate?.status;
    const taskId = event.task?.id ?? event.statusUpdate?.taskId;
    const contextId = event.task?.contextId ?? event.statusUpdate?.contextId;
    if (status?.state === "TASK_STATE_INPUT_REQUIRED" && taskId === command.kagent_task_id && taskId && contextId) {
      const task = { id: taskId, contextId, status };
      await this.projectPause(command, task);
      const first = this.approvalCalls(task)[0];
      if (first && await this.stores.threads.latestApprovalDecision(command.chat_id, this.callId(task, first.id))) {
        await this.approval(command.chat_id, this.callId(task, first.id));
      }
    }
    const stream = this.live.get(command.chat_id);
    if (stream?.commandId !== command.id || this.settling.has(command.id)) return;
    if (event.task?.artifacts) {
      stream.artifacts = new Map(event.task.artifacts.map((artifact) => [artifact.artifactId, {
        text: answerText(artifact.parts), thinking: artifactReasoningSummary(artifact),
        toolActivity: hasToolActivity(artifact.parts),
      }]));
    } else if (event.artifactUpdate) {
      const { artifact, append } = event.artifactUpdate;
      const previous = append ? stream.artifacts.get(artifact.artifactId) : undefined;
      stream.artifacts.set(artifact.artifactId, {
        text: (previous?.text ?? "") + answerText(artifact.parts),
        thinking: artifactReasoningSummary(artifact) || previous?.thinking || "",
        toolActivity: previous?.toolActivity === true || hasToolActivity(artifact.parts),
      });
    } else return;

    const previousText = stream.text;
    const previousThinking = stream.thinking;
    const artifacts = [...stream.artifacts.values()];
    stream.text = answerTail(artifacts, (artifact) => artifact.toolActivity).map(({ text }) => text).join("");
    stream.thinking = artifacts.map(({ thinking }) => thinking).filter(Boolean).join("\n\n").slice(0, 4_000);
    if (stream.text === previousText && stream.thinking === previousThinking) return;
    // Deltas are append-only. Artifact revisions reach the next Thread snapshot.
    if (stream.text !== previousText && stream.text.startsWith(previousText)) {
      this.sink?.event(command.chat_id, { type: "delta", content: stream.text.slice(previousText.length) });
    }
    if (stream.thinking !== previousThinking && stream.thinking.startsWith(previousThinking)) {
      this.sink?.event(command.chat_id, { type: "thinking_delta", content: stream.thinking.slice(previousThinking.length) });
    }
    this.sink?.dirty(command.chat_id);
  }

  private async projectActivity(
    command: KagentCommand, parts: A2aPart[], artifacts: NonNullable<A2aTask["artifacts"]> = [],
  ): Promise<void> {
    const commentary = toolCommentary(artifacts);
    const activity = parts.flatMap((part) => {
      const kind = part.metadata?.["kagent.dev/a2a/part-type"];
      if ((kind !== "function_call" && kind !== "function_response")
        || typeof part.data !== "object" || part.data === null) return [];
      const data = part.data as Record<string, unknown>;
      if (typeof data.id !== "string" || !data.id || typeof data.name !== "string" || !data.name || data.name === "ask_user") return [];
      if (kind === "function_response" && typeof data.response === "object" && data.response !== null
          && "error" in data.response && Object.keys(data.response).length === 1
          && data.response.error === `error tool "${data.name}" requires confirmation, please approve or reject`) {
        // ADK sends a placeholder with the same call ID as the eventual tool result.
        // The A2A approval request represents this pause in the Thread.
        return [];
      }
      return [{ kind, id: kagentEventId(`tool:${command.id}:${data.id}`), name: data.name, data, commentary: commentary.get(data.id) }];
    });
    if (!activity.length) return;
    const chat = command.chat_id;
    await withTransaction(this.pool, async (db) => {
      await this.stores.turnCommands.lockHostedCommand(chat, command.id, db);
      let anchor = await this.stores.threads.projectedActivityAnchor(chat, kagentEventId(`activity:${command.id}`), db);
      const turn = anchor?.turn ?? (await this.stores.threads.latestTurn(chat, db)) + 1;
      for (const { kind, id, name, data, commentary } of activity) {
        const response = data.response;
        const fields = typeof response === "object" && response !== null ? response as Record<string, unknown> : undefined;
        const error = fields?.isError === true || Boolean(fields?.error);
        const usage = { tokens_in: 0, tokens_out: 0, cost_usd: 0 };
        if (kind === "function_call" && commentary) {
          await insertEvent(db, chat, kagentEventId(`progress:${id}`),
            assistantMessageEvent(turn, 1, [{ type: "text", text: commentary }], usage, ""));
        }
        const event = kind === "function_call"
          ? assistantMessageEvent(turn, 1, [{ type: "tool_call", id, name, arguments: JSON.stringify(data.args ?? {}) }], usage, "")
          : toolResultEvent(turn, 1, id, name, typeof response === "string" ? response : JSON.stringify(response ?? null), error);
        if (anchor?.call_id === id && anchor.type === event.type) continue;
        const eventId = kagentEventId(anchor ? `${event.type}:${id}` : `activity:${command.id}`);
        await insertEvent(db, chat, eventId, event);
        anchor ??= { turn, call_id: id, type: event.type };
      }
    });
  }

  private flushMemory(): void {
    if (!this.memoryConfig || this.shutdown.signal.aborted) return;
    this.memoryRequested = true;
    if (this.memoryWorker) return;
    this.memoryWorker = this.retainCompletedTurns().finally(() => {
      this.memoryWorker = undefined;
      if (this.memoryRequested) this.flushMemory();
    });
    this.observe(this.memoryWorker);
  }

  private async retainCompletedTurns(): Promise<void> {
    const config = this.memoryConfig!;
    const signal = this.shutdown.signal;
    while (!signal.aborted) {
      this.memoryRequested = false;
      try {
        const item = await this.stores.turnCommands.pendingMemory();
        if (!item) return;
        const session = await this.stores.conversations.sessionOf(item.chat_id, item.org_id, item.user_id);
        if (session) {
          const { agent } = await this.agents.requireAccess(await this.stores.identity.getUser(item.user_id), item.agent_id, "use")
            .catch((err: unknown) => {
              if (err instanceof ApiError && [403, 404].includes(err.status)) return { agent: null };
              throw err;
            });
          if (agent?.status === "active") {
            const bank = new AgentMemory(config.url, {
              kind: "private", orgId: item.org_id, agentId: item.agent_id, memberId: item.user_id,
            }, config.apiKey);
            await bank.retain(item.id, item.content, signal);
          }
        }
        await this.stores.turnCommands.finishMemory(item.id);
      } catch (err) {
        if (signal.aborted) return;
        this.log.warn({ err }, "Background memory retention delayed");
        await delay(10_000, undefined, { signal }).catch(() => {});
      }
    }
  }

  private async projectOutcome(
    command: KagentCommand, task: A2aTask | null, reportedUsage: ReturnType<typeof taskUsage>,
  ): Promise<void> {
    const chat = command.chat_id;
    const id = kagentEventId(`result:${command.id}`);
    const failed = task?.status.state !== "TASK_STATE_COMPLETED";
    if (task) await this.projectActivity(command, taskActivity(task), task.artifacts);
    const text = answerTail(task?.artifacts ?? [], (artifact) => hasToolActivity(artifact.parts))
      .map((artifact) => answerText(artifact.parts)).join("");
    const memberText = command.member_text?.trim();
    const memoryContent = !failed && this.memoryConfig && memberText && text.trim()
      ? JSON.stringify({ member: memberText.slice(0, 4_000), answer: text.slice(0, 4_000) })
      : null;
    const ref = memoryContent ? await agentThreadForChat(this.pool, chat) : null;
    const remember = ref && !ref.internal && ref.org_id === command.org_id && ref.user_id === command.user_id;
    const summary = task?.artifacts?.map(artifactReasoningSummary).filter(Boolean).join("\n\n").slice(0, 4_000);
    const usage = { tokens_in: reportedUsage?.tokensIn ?? 0, tokens_out: reportedUsage?.tokensOut ?? 0, cost_usd: 0 };
    const detail = answerText(task?.status.message?.parts ?? [])
      || "Turn interrupted. Check any external actions before retrying.";
    await withTransaction(this.pool, async (db) => {
      await this.stores.turnCommands.lockHostedCommand(chat, command.id, db);
      if (failed) {
        await insertEvent(db, chat, id, turnErrorEvent(detail));
        return;
      }
      const anchor = await this.stores.threads.projectedActivityAnchor(chat, kagentEventId(`activity:${command.id}`), db);
      const turn = anchor?.turn ?? (await this.stores.threads.latestTurn(chat, db)) + 1;
      const files = await this.stores.attachments.hostedFiles(chat, command.id, db);
      const attachments = files.map(({ id, filename, content_type, size_bytes }) => ({
        id, filename, content_type, size_bytes, modality: modalityOf(content_type),
      }));
      const result = await insertEvent(
        db, chat, id, assistantMessageEvent(turn, anchor ? 2 : 1, [
          ...(summary ? [{ type: "reasoning" as const, text: summary }] : []),
          { type: "text", text },
        ], usage, "", undefined, undefined, attachments),
      );
      if (result.event.type === "assistant_message") {
        await this.stores.attachments.publishHostedFiles(chat, command.id, id, result.event.attachments?.map(file => file.id) ?? [], db);
        if (remember && memoryContent) {
          await this.stores.turnCommands.stageMemory(db, command, ref.agent_id, memoryContent);
        }
      }
    });
    await this.projectRun(command, {
      status: task?.status.state === "TASK_STATE_CANCELED" ? "cancelled" : failed ? "failed" : "succeeded",
      detail: failed ? detail : text.slice(0, 1_000),
      tokens: reportedUsage?.total,
      taskId: task?.id,
      sessionId: task?.contextId,
      approvals: task ? await this.stores.threads.hostedApprovalCounts(chat, `kagent:${task.id}:`) : undefined,
    });
    // Release the stream while this command still owns admission to the Thread.
    if (this.live.get(chat)?.commandId === command.id) {
      this.live.delete(chat);
      this.sink?.event(chat, { type: "done", message_id: id, ...usage });
      this.sink?.close(chat);
    }
    if (task?.status.state === "TASK_STATE_CANCELED") {
      await this.stores.turnCommands.settleCancelled(command.id, command.invocation_id);
    } else {
      await this.stores.turnCommands.finish(command.id, command.invocation_id, failed);
    }
    if (remember) this.flushMemory();
    await this.stores.chats.reconcileGenerating(command.org_id, chat);
    this.observe(this.drain(chat));
    await this.ended?.(chat, failed);
  }

  async recover(): Promise<void> {
    this.flushMemory();
    this.observe(this.reconcileSessionTitles());
    const active = await this.stores.turnCommands.activeKagent();
    for (const command of active) {
      this.openStream(command);
      const session = await this.stores.conversations.sessionOf(command.chat_id, command.org_id, command.user_id);
      const agent = session?.agent ?? command.kagent_target;
      if (!agent) {
        this.observe(this.settle(command, null));
        continue;
      }
      const client = this.client(command, agent);
      this.observe(command.kagent_task_id
        ? this.follow(command, client, true)
        : this.recoverAdmission(command, client, agent, session?.sessionId ?? null));
    }
    for (const chatId of await this.stores.turnCommands.queuedKagentChats()) this.observe(this.drain(chatId));
  }

  async stop(chatId: string): Promise<void> {
    const requested = await this.stores.turnCommands.requestKagentStop(chatId);
    if (requested.length === 0) return;
    for (const command of await this.stores.turnCommands.activeKagent(chatId)) {
      if (!requested.includes(command.id) || !command.kagent_task_id) continue;
      const session = await this.stores.conversations.sessionOf(command.chat_id, command.org_id, command.user_id);
      const agent = session?.agent ?? command.kagent_target;
      if (agent) this.observe(this.follow(command, this.client(command, agent)));
    }
  }

  private openStream(command: KagentCommand): void {
    if (this.live.get(command.chat_id)?.commandId === command.id) return;
    this.live.set(command.chat_id, { commandId: command.id, text: "", thinking: "", artifacts: new Map() });
    this.sink?.open(command.chat_id, command.id);
  }

  buffers(chatId: string): LiveBuffers {
    const stream = this.live.get(chatId);
    return { text: stream?.text ?? "", thinking: stream?.thinking ?? "" };
  }

  async close(): Promise<void> {
    this.shutdown.abort();
    this.sessionClient.close();
    await Promise.all(this.watching);
  }
}
