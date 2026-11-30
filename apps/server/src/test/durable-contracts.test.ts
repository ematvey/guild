import crypto from "node:crypto";
import { ConversationRecovery } from "../chats/recovery.js";
import { pendingWorkQuery } from "../storage/postgres/queries.js";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { waitFor } from "./support/wait.js";
import pino from "pino";
import pg from "pg";
import { ConversationDirectory } from "../harness/conversation-directory.js";
import { ConversationMapStore } from "../platform/store/conversations.js";
import { BACKGROUND_CONTEXT as context } from "@earendil-works/chord/context";
import { createModels } from "@earendil-works/pi-ai";
import { Type } from "typebox";
import { fauxAssistantMessage, fauxProvider, fauxToolCall } from "@earendil-works/pi-ai/providers/faux";
import {
  AssistantEntry,
  createRegistry,
  createSession,
  defineExtension,
  defineTool,
  Harness,
  ResetEntry,
  UserEntry,
} from "@earendil-works/pi-durable";
import { CodingTools } from "@earendil-works/pi-durable/tools";
import { MachineDispatch, MachineExecutionEnv } from "../machines/dispatch.js";
import type { Conversation, HarnessOptions, ToolRegistration } from "@earendil-works/pi-durable";
import { commitWrites } from "@earendil-works/pi-durable/testing";
import { watchConversationEvents } from "../chats/conversation-events.js";
import { ChatBridge } from "../chats/bridge.js";
import { createApprovalGate } from "../harness/approvals.js";
import { SkillRuntime } from "../harness/skills.js";
import { GuildRuntime } from "../harness/runtime.js";
import { postedTurnEntry } from "../chats/posted-turn.js";
import { childResultEntry } from "../chats/child-result.js";
import { memberMessageEntry } from "../chats/member-message.js";
import { SharedPoolDatabase } from "../chats/durable-mapping.js";
import type { UserMcpRuntime } from "../harness/user-mcp.js";
import { ThreadStore } from "../platform/store/thread.js";
import { ChatStore } from "../platform/store/chats.js";
import { OrgKvStore } from "../platform/store/org-kv.js";
import { createStores } from "../platform/stores.js";
import { masterKeyBytes } from "../platform/crypto.js";
import { AgentStore } from "../agents/store.js";
import { TurnCommandStore } from "../platform/store/turn-commands.js";
import { approvalDecisionEvent, assistantMessageEvent } from "../platform/domain/thread-events.js";
import { PostgresDurableStorage } from "../storage/postgres/storage.js";
import { setupGatewayStack, type GatewayStack } from "./support/gateway-stack.js";

let stack: GatewayStack;
let threads: ThreadStore;
const log = pino({ level: "silent" });
beforeAll(async () => {
  stack = await setupGatewayStack({ GUILD_WORKER_MODE: "off" });
  threads = new ThreadStore(stack.env.db);
});
afterAll(async () => {
  await stack.close();
}, 60_000);
async function chat() {
  return (await new ChatStore(stack.env.db).createChat(stack.orgId, stack.memberId, "durable contracts", null)).id;
}
async function open(registry = createRegistry(), models = createModels(), env?: HarnessOptions["env"]) {
  return Harness.open(
    await PostgresDurableStorage.open(new SharedPoolDatabase(stack.env.db)),
    { registry, models, env },
    context,
  );
}
function until(probe: () => Promise<boolean>): Promise<void> {
  return waitFor(probe, 10_000, 20, "condition did not settle");
}
function bridge(chatId: string, conversation: Conversation, store = threads) {
  const b = new ChatBridge({
    threads: store,
    chats: new ChatStore(stack.env.db),
    turnCommands: new TurnCommandStore(stack.env.db),
    routeSupportsImages: async () => false,
    log,
  });
  b.bind(String(conversation.id), chatId, stack.orgId);
  return b;
}

describe("durable integration contracts", () => {
  it("creates distinct chats without exhausting the shared connection pool", async () => {
    const pool = new pg.Pool({ connectionString: stack.env.config.databaseUrl, max: 2, connectionTimeoutMillis: 1500 });
    try {
      const map = new ConversationMapStore(pool);
      const ids = await Promise.all(Array.from({ length: 4 }, () => chat()));
      const create = (id: string) =>
        new ConversationDirectory(map).ensure(id, async () => {
          const storage = await PostgresDurableStorage.open(new SharedPoolDatabase(pool), {
            migrate: false,
            bootstrapChatId: id,
          });
          const session = createSession(storage);
          try {
            const record = await session.commit(
              (tx) => tx.createConversation({ ownership: { kind: "ownerless" } }),
              context,
            );
            return Number(record.id);
          } finally {
            await session.close(context);
          }
        });
      const count = async () => Number((await pool.query("SELECT count(*) AS n FROM conversations")).rows[0].n);
      const before = await count();
      const conversations = await Promise.all(ids.flatMap((id) => [create(id), create(id)]));
      expect(new Set(conversations).size).toBe(4);
      for (let i = 0; i < conversations.length; i += 2) {
        expect(conversations[i]).toBe(conversations[i + 1]);
      }
      await expect(create(crypto.randomUUID())).rejects.toThrow();
      expect(await count()).toBe(before + 4);
    } finally {
      await pool.end();
    }
  });

  it("coalesces first-touch creation for concurrent callers", async () => {
    const id = await chat();
    const runtime = stack.env.app.platform.runtime;
    const conversations = await Promise.all(Array.from({ length: 8 }, () => runtime.conversationForChat(id)));
    expect(new Set(conversations.map((c) => c.id)).size).toBe(1);
    expect(
      (await stack.env.db.query("SELECT conversation_id FROM chat_conversations WHERE chat_id=$1", [id])).rows,
    ).toHaveLength(1);
  });

  it("reconciles a failed generation outcome after an error-event write fails", async () => {
    const h = await open();
    const id = await chat();
    try {
      const c = await h.createConversation({ ownership: { kind: "ownerless" } }, context);
      await stack.env.db.query("INSERT INTO chat_conversations(chat_id,conversation_id) VALUES($1,$2)", [id, c.id]);
      const submission = await c.submit({ type: "input", content: "model not configured" }, context);
      const settled = await submission.wait(context);
      expect(settled.status).toBe("unanswered");
      await h.waitForIdle(context);
      const recovery = new ConversationRecovery(stack.env.db, new ConversationMapStore(stack.env.db));
      const b = bridge(id, c);
      const records = await recovery.submissions(id, c.id);
      await b.recover(c, records);
      await recovery.acknowledge(id, records);
      expect(await pendingWorkQuery(stack.env.db)(id)).toBe(true);
      await expect(
        recovery.failures(id, c.id, async () => {
          throw new Error("event store unavailable");
        }),
      ).rejects.toThrow("event store unavailable");
      await recovery.failures(id, c.id, (taskId, message) => b.persistTaskFailure(String(c.id), taskId, message));
      await recovery.failures(id, c.id, (taskId, message) => b.persistTaskFailure(String(c.id), taskId, message));
      expect((await threads.listEvents(stack.orgId, id)).filter((row) => row.event.type === "turn_error")).toHaveLength(
        1,
      );
      expect(await pendingWorkQuery(stack.env.db)(id)).toBe(false);
    } finally {
      await h.close(context);
    }
  });

  it("reclaims only acknowledged commit receipts and records write timing", async () => {
    const storage = await PostgresDurableStorage.open(new SharedPoolDatabase(stack.env.db));
    try {
      for (let index = 0; index < 80; index++) await commitWrites(storage, [], context);
      await until(async () => storage.diagnostics().receiptDeletes >= 64);
      expect(storage.diagnostics().commits).toBe(80);
      expect(storage.diagnostics().lockWaitMs).toBeGreaterThan(0);
    } finally {
      await storage.close(context);
    }
    expect(storage.diagnostics().acknowledgedReceipts).toBe(0);
  });

  it("backfills cut history, adopts legacy events, and survives a cursor-write failure without duplicates", async () => {
    const h = await open();
    const c = await h.createConversation({ ownership: { kind: "ownerless" } }, context);
    const id = await chat();
    try {
      await c.commit(async (tx) => {
        await tx.appendEntry(UserEntry, c.id, {
          model: [{ role: "user", content: "first", timestamp: 1 }],
        });
        await tx.appendEntry(AssistantEntry, c.id, {
          model: [fauxAssistantMessage("before reset")],
        });
        await tx.appendEntry(ResetEntry, c.id, { head: "self" });
        await tx.appendEntry(UserEntry, c.id, {
          model: [{ role: "user", content: "second", timestamp: 2 }],
        });
        await tx.appendEntry(AssistantEntry, c.id, {
          model: [fauxAssistantMessage("after reset")],
        });
      }, context);
      const model = fauxAssistantMessage("before reset");
      const legacy = await threads.appendEvent(
        id,
        assistantMessageEvent(
          1,
          1,
          [{ type: "text", text: "before reset" }],
          {
            tokens_in: model.usage.input,
            tokens_out: model.usage.output,
            cost_usd: model.usage.cost.total,
          },
          model.model,
        ),
      );
      const original = threads.advanceProjection.bind(threads);
      let failed = false;
      const flaky = Object.create(threads) as ThreadStore;
      flaky.advanceProjection = async (...args) => {
        if (args[2].step === 1 && !failed) {
          failed = true;
          throw new Error("cursor write failed");
        }
        await original(...args);
      };
      await expect(bridge(id, c, flaky).recover(c)).rejects.toThrow("cursor write failed");
      const recovered = bridge(id, c);
      await recovered.recover(c);
      await recovered.recover(c);
      const rows = await threads.listEvents(stack.orgId, id);
      expect(rows.filter((r) => r.event.type === "assistant_message")).toHaveLength(2);
      expect(rows[0]!.id).toBe(legacy.id);
      expect(rows[1]!.event).toMatchObject({
        type: "assistant_message",
        turn: 2,
        step: 1,
        blocks: [{ type: "text", text: "after reset" }],
      });
      const current = await c.context(context);
      expect(
        current.entries.some((e) =>
          e.model?.some(
            (m) => m.role === "assistant" && m.content.some((b) => b.type === "text" && b.text === "before reset"),
          ),
        ),
      ).toBe(false);
      await stack.env.db.query("DELETE FROM chat_projection_cursors WHERE chat_id=$1", [id]);
      await bridge(id, c).recover(c);
      expect(await threads.listEvents(stack.orgId, id)).toHaveLength(2);
    } finally {
      await h.close(context);
    }
  });

  it("recovers every immutable entry when a slow event consumer overflows to a snapshot", async () => {
    const h = await open();
    const c = await h.createConversation({ ownership: { kind: "ownerless" } }, context);
    const id = await chat();
    const b = bridge(id, c);
    const stream = await watchConversationEvents(h, c.id, context, { backlogLimit: 100 });
    let release!: () => void;
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    let overflow = false;
    stream.start(async (events) => {
      await gate;
      if (events.some((event) => event.type === "snapshot")) {
        overflow = true;
        await b.recover(c);
      }
    });
    try {
      for (let i = 0; i < 120; i++)
        await c.commit(async (tx) => {
          await tx.appendEntry(UserEntry, c.id, {
            model: [{ role: "user", content: `input ${i}`, timestamp: i }],
          });
          await tx.appendEntry(AssistantEntry, c.id, {
            model: [fauxAssistantMessage(`answer ${i}`)],
          });
        }, context);
      release();
      await until(async () => overflow && (await threads.listEvents(stack.orgId, id)).length === 120);
      await b.recover(c);
      const rows = await threads.listEvents(stack.orgId, id);
      expect(rows).toHaveLength(120);
      expect(rows[119]!.event).toMatchObject({
        turn: 120,
        step: 1,
        blocks: [{ type: "text", text: "answer 119" }],
      });
    } finally {
      release();
      await stream.stop();
      await h.close(context);
    }
  }, 15_000);

  it("does not reuse an unrelated legacy answer for an identical new response", async () => {
    const h = await open();
    const c = await h.createConversation({ ownership: { kind: "ownerless" } }, context);
    const id = await chat();
    const message = fauxAssistantMessage("same answer");
    try {
      const legacy = await threads.appendEvent(
        id,
        assistantMessageEvent(
          1,
          1,
          [{ type: "text", text: "same answer" }],
          { tokens_in: message.usage.input, tokens_out: message.usage.output, cost_usd: message.usage.cost.total },
          message.model,
        ),
      );
      const b = bridge(id, c);
      await b.recover(c);
      await c.commit(async (tx) => {
        await tx.appendEntry(UserEntry, c.id, { model: [{ role: "user", content: "new input", timestamp: 1 }] });
        await tx.appendEntry(AssistantEntry, c.id, { model: [message] });
      }, context);
      await b.recover(c);
      const rows = await threads.listEvents(stack.orgId, id);
      expect(rows).toHaveLength(2);
      expect(rows[1]!.id).not.toBe(legacy.id);
    } finally {
      await h.close(context);
    }
  });

  it("restores a live snapshot's partial and generation after attachment", async () => {
    const h = await open();
    const c = await h.createConversation({ ownership: { kind: "ownerless" } }, context);
    const id = await chat();
    try {
      await c.commit(
        (tx) =>
          tx.appendEntry(UserEntry, c.id, {
            model: [{ role: "user", content: "pending", timestamp: 1 }],
          }),
        context,
      );
      const b = bridge(id, c);
      await b.recover(c);
      await b.handle(String(c.id), [
        {
          type: "snapshot",
          entries: [],
          run: { inputs: [] },
          generation: {
            attempt: 1,
            message: fauxAssistantMessage("committed partial"),
          },
          tools: [],
          nestedTools: [],
          compactions: [],
          inbox: [],
          agent: {},
          usage: {},
        } as never,
      ]);
      expect(b.buffers(String(c.id))).toEqual({
        text: "committed partial",
        thinking: "",
      });
      expect(b.state(String(c.id)).turn).toBe(1);
      expect((await stack.env.db.query("SELECT generating FROM chats WHERE id=$1", [id])).rows[0].generating).toBe(
        true,
      );
    } finally {
      await h.close(context);
    }
  });

  it("a posted agent message is a conversation entry the transcript projects", async () => {
    const id = await chat();
    const runtime = new GuildRuntime({
      config: stack.env.config,
      pool: stack.env.db,
      log,
      stores: createStores(stack.env.db),
      agents: new AgentStore({ pool: stack.env.db, chats: new ChatStore(stack.env.db) }),
      masterKey: () => masterKeyBytes(stack.env.config.masterKeyHex),
      placement: { kind: "in-process" },
    });
    try {
      await runtime.deliverAgentMessage(id, stack.orgId, "Hourly check: all green.", "GLM-Test");
      await runtime.deliverAgentMessage(id, stack.orgId, "Hourly check: one pod pending.", "GLM-Test");
      await until(
        async () =>
          (await threads.listEvents(stack.orgId, id)).filter((r) => r.event.type === "assistant_message").length === 2,
      );
      const rows = (await threads.listEvents(stack.orgId, id)).filter((r) => r.event.type === "assistant_message");
      expect(rows.map((r) => r.event)).toMatchObject([
        {
          turn: 1,
          step: 1,
          model: "GLM-Test",
          posted: true,
          blocks: [{ type: "text", text: "Hourly check: all green." }],
        },
        {
          turn: 2,
          step: 1,
          model: "GLM-Test",
          posted: true,
          blocks: [{ type: "text", text: "Hourly check: one pod pending." }],
        },
      ]);
      // The model's context holds both, as the agent's own replies.
      const conversation = await runtime.conversationForChat(id);
      const said = (await conversation.context(context)).messages.flatMap((m) =>
        m.role === "assistant" ? m.content.flatMap((b) => (b.type === "text" ? [b.text] : [])) : [],
      );
      expect(said).toEqual(["Hourly check: all green.", "Hourly check: one pod pending."]);
      // Recovery from the journal does not duplicate the projected rows.
      await stack.env.db.query("DELETE FROM chat_projection_cursors WHERE chat_id=$1", [id]);
      await bridge(id, conversation).recover(conversation);
      expect(
        (await threads.listEvents(stack.orgId, id)).filter((r) => r.event.type === "assistant_message"),
      ).toHaveLength(2);
    } finally {
      await runtime.close();
    }
  });

  it("projects posted-turn, child-result and member-message entries once, at placement", async () => {
    const id = await chat();
    const runtime = new GuildRuntime({
      config: stack.env.config,
      pool: stack.env.db,
      log,
      stores: createStores(stack.env.db),
      agents: new AgentStore({ pool: stack.env.db, chats: new ChatStore(stack.env.db) }),
      masterKey: () => masterKeyBytes(stack.env.config.masterKeyHex),
      placement: { kind: "in-process" },
    });
    const result = (runId: string, text: string) => ({
      type: "child_result" as const,
      thread_id: crypto.randomUUID(),
      run_id: runId,
      chat_id: crypto.randomUUID(),
      agent_name: "Child",
      title: "child task",
      status: "succeeded",
      final_text: text,
      attachments: [],
    });
    try {
      const conversation = await runtime.conversationForChat(id);
      const now = Date.now();
      const messageId = crypto.randomUUID();
      await conversation.submit(
        {
          type: "write",
          entry: { ...postedTurnEntry(), model: [{ role: "user", content: "Do the task", timestamp: now }] },
        },
        context,
      );
      for (const text of ["first", "second"]) {
        await conversation.submit(
          {
            type: "write",
            entry: {
              ...childResultEntry(result(crypto.randomUUID(), text)),
              model: [{ role: "user", content: text, timestamp: now }],
            },
          },
          context,
        );
      }
      await conversation.submit(
        {
          type: "write",
          entry: {
            ...memberMessageEntry({ message_id: messageId, text: "member text", attachments: [] }),
            model: [{ role: "user", content: "member text", timestamp: now }],
          },
        },
        context,
      );
      const shown = async () =>
        (await threads.listEvents(stack.orgId, id)).flatMap((r) =>
          r.event.type === "user_message"
            ? [`user:${r.event.content}`]
            : r.event.type === "child_result"
              ? [`result:${r.event.final_text}`]
              : [],
        );
      await until(async () => (await shown()).length === 4);
      expect(await shown()).toEqual(["user:Do the task", "result:first", "result:second", "user:member text"]);
      // A member's message row keeps its message id.
      expect((await threads.listEvents(stack.orgId, id)).some((r) => r.id === messageId)).toBe(true);
      // Recovery from the journal re-projects nothing.
      await stack.env.db.query("DELETE FROM chat_projection_cursors WHERE chat_id=$1", [id]);
      await bridge(id, conversation).recover(conversation);
      expect(await shown()).toEqual(["user:Do the task", "result:first", "result:second", "user:member text"]);
    } finally {
      await runtime.close();
    }
  });

  it("first-touch worker bootstrap never rewrites another conversation's running task", async () => {
    const storage = await PostgresDurableStorage.open(new SharedPoolDatabase(stack.env.db));
    const cid = await storage.mintId();
    await commitWrites(storage, [{ type: "conversation", value: { id: cid } }] as never, context);
    const tid = await storage.mintId();
    await commitWrites(
      storage,
      [
        {
          type: "task",
          value: {
            id: tid,
            conversationId: cid,
            kind: "test.foreign",
            version: 1,
            input: {},
            background: false,
            abortRequested: false,
            state: { status: "running", checkpoint: { phase: "work" } },
          },
        },
      ] as never,
      context,
    );
    const id = await chat();
    const worker = new GuildRuntime({
      config: stack.env.config,
      pool: stack.env.db,
      log,
      stores: createStores(stack.env.db),
      agents: new AgentStore({ pool: stack.env.db, chats: new ChatStore(stack.env.db) }),
      masterKey: () => masterKeyBytes(stack.env.config.masterKeyHex),
      placement: {
        kind: "worker",
        chatId: id,
        dispatch: { dispatch: async () => ({ content: "unused", is_error: true, meta: null, images: [] }) },
        remote: {
          submit: async () => {
            throw new Error("unused");
          },
          writeEntry: async () => {
            throw new Error("unused");
          },
        },
      },
    });
    try {
      await worker.start();
      expect((await storage.task(tid as never, context))?.state.status).toBe("running");
    } finally {
      await worker.close();
      await storage.close(context);
      await stack.env.db.query("DELETE FROM tasks WHERE id=$1", [tid]);
    }
  });

  it("resolves script-only MCP tools, retains history tools, and clears stored choices after an empty preparation", async () => {
    const runtime = (stack.env.app as unknown as { platform: { runtime: GuildRuntime } }).platform.runtime;
    const id = await chat();
    const c = await runtime.conversationForChat(id);
    const user = (runtime as unknown as { userMcpRuntime: UserMcpRuntime }).userMcpRuntime;
    const original = (user as unknown as { resolveSnapshot: unknown }).resolveSnapshot;
    const base = {
      orgId: stack.orgId,
      chatId: id,
      userId: stack.memberId,
      servers: [{ id: "fixture", name: "fixture" }],
      tools: [
        {
          serverId: "fixture",
          serverName: "fixture",
          toolName: "echo",
          description: "Echo",
          inputSchema: { type: "object", properties: {} },
        },
      ],
      lines: [],
      at: Date.now(),
    };
    try {
      (user as unknown as { resolveSnapshot: () => Promise<unknown> }).resolveSnapshot = async () => base;
      await (
        runtime as unknown as {
          turnTools: { provision: (c: Conversation, id: string, org: string) => Promise<void> };
        }
      ).turnTools.provision(c, id, stack.orgId);
      let agent = await c.agent(context);
      const direct = agent.tools.map((t) => t.name);
      expect(direct).toContain("codemode");
      expect(direct).toContain("read");
      // The MCP tool is script-only: callable, never declared.
      expect(direct).not.toContain("mcp7_fixture_echo");
      expect(agent.callable.map((t) => t.name)).toEqual(
        expect.arrayContaining(["mcp7_fixture_echo", "thread_history", "thread_search"]),
      );
      (user as unknown as { resolveSnapshot: () => Promise<unknown> }).resolveSnapshot = async () => ({
        ...base,
        servers: [],
        tools: [],
      });
      await (
        runtime as unknown as {
          turnTools: { provision: (c: Conversation, id: string, org: string) => Promise<void> };
        }
      ).turnTools.provision(c, id, stack.orgId);
      agent = await c.agent(context);
      expect(agent.callable.map((t) => t.name)).not.toContain("mcp7_fixture_echo");
      expect(agent.callable.map((t) => t.name)).toContain("thread_history");
    } finally {
      (user as unknown as { resolveSnapshot: unknown }).resolveSnapshot = original;
    }
  });

  it.each(["approve", "expired", "approve-at-timeout", "abort"] as const)(
    "preserves approval lifecycle across interruption (%s)",
    async (outcome) => {
      const id = await chat();
      await stack.env.db.query("UPDATE chats SET approval=$2::jsonb WHERE id=$1", [
        id,
        JSON.stringify({ default: "ask" }),
      ]);
      let executions = 0;
      const registry = createRegistry();
      const gate = createApprovalGate({
        pool: stack.env.db,
        threads,
        chats: new ChatStore(stack.env.db),
        orgKv: new OrgKvStore(stack.env.db),
        log,
        execPolicy: {} as never,
        approvalTimeoutMs: 60_000,
        selfBaseUrl: "",
        internalKey: null,
        allowShellTools: true,
        chatOfConversation: async () => id,
        currentModel: async () => null,
      });
      registry.install(
        defineExtension({
          name: "approval-test",
          hooks: [gate],
          tools: [
            defineTool({
              name: "write",
              description: "write",
              parameters: Type.Object({ machine: Type.Optional(Type.String()) }),
              execute: async () => {
                executions++;
                return { output: [{ type: "text", text: "written" }] };
              },
            }),
          ],
        }),
      );
      const faux = fauxProvider();
      faux.setResponses([
        fauxAssistantMessage(fauxToolCall("write", { machine: "m-1" }, { id: "approval-call" }), {
          stopReason: "toolUse",
        }),
        fauxAssistantMessage("done"),
      ]);
      const models = createModels();
      models.setProvider(faux.provider);
      let h = await open(registry, models);
      const c = await h.createConversation(
        {
          ownership: { kind: "ownerless" },
          agent: { model: { provider: "faux", modelId: "faux-1" } },
        },
        context,
      );
      try {
        const submission = await c.submit({ type: "input", content: "write" }, context);
        await until(async () =>
          (await threads.listEvents(stack.orgId, id)).some((r) => r.event.type === "approval_request"),
        );
        const firstCard = (await threads.listEvents(stack.orgId, id))[0]!;
        if (outcome === "abort") {
          await c.abort(context);
          const outcome = await submission.wait(context);
          await h.close(context);
          h = await open(registry, models);
          h.resume();
          const restored = await h.conversation(c.id, context);
          await restored!.abort(context);
          expect(await (await h.submission(submission.id, context))!.wait(context)).toEqual(outcome);
          expect(executions).toBe(0);
          const decisions = (await threads.listEvents(stack.orgId, id)).filter(
            (row) => row.event.type === "approval_decision",
          );
          expect(decisions.map((row) => row.event)).toEqual([expect.objectContaining({ approved: false })]);
          return;
        }
        await h.close(context);
        expect(
          (await threads.listEvents(stack.orgId, id)).filter((r) => r.event.type === "approval_decision"),
        ).toHaveLength(0);
        if (outcome === "expired" || outcome === "approve-at-timeout") {
          await stack.env.db.query("UPDATE thread_events SET created_at=now()-interval '2 minutes' WHERE id=$1", [
            firstCard.id,
          ]);
        }
        if (outcome === "approve-at-timeout") {
          vi.spyOn(threads, "latestApprovalDecision").mockImplementationOnce(async () => {
            await threads.appendEvent(id, approvalDecisionEvent("approval-call", true, "approved by member"));
            return null; // The earlier read finished before the competing decision committed.
          });
        }
        h = await open(registry, models);
        h.resume();
        if (outcome === "approve")
          await threads.appendEvent(id, approvalDecisionEvent("approval-call", true, undefined));
        expect((await (await h.submission(submission.id, context))!.wait(context)).status).toBe("done");
        expect(executions).toBe(outcome === "expired" ? 0 : 1);
        expect(
          (await threads.listEvents(stack.orgId, id))
            .filter((r) => r.event.type === "approval_request")
            .map((r) => r.id),
        ).toEqual([firstCard.id]);
      } finally {
        await h.close(context);
      }
    },
    15_000,
  );

  it.each(["managed", "routine", "coordinator"])(
    "lets unattended %s work report back without a human approval",
    async (kind) => {
      const id = await chat();
      const agentId = crypto.randomUUID();
      await stack.env.db.query(
        "INSERT INTO agents(id,org_id,owner_user_id,name,model) VALUES($1,$2,$3,'Unattended test','faux-1')",
        [agentId, stack.orgId, stack.memberId],
      );
      await stack.env.db.query(
        "INSERT INTO agent_threads(id,agent_id,user_id,chat_id,title,type,coordinator_managed,execution_role) VALUES($1,$2,$3,$4,'Unattended test',$5,$6,$7)",
        [
          crypto.randomUUID(),
          agentId,
          stack.memberId,
          id,
          kind === "routine" ? "routine" : "subagent",
          kind === "managed",
          kind === "coordinator" ? "coordinator" : "thread",
        ],
      );
      let executions = 0;
      let replies = 0;
      const classified: string[] = [];
      const registry = createRegistry();
      const gate = createApprovalGate({
        pool: stack.env.db,
        threads,
        chats: new ChatStore(stack.env.db),
        orgKv: new OrgKvStore(stack.env.db),
        log,
        execPolicy: {} as never,
        approvalTimeoutMs: 60000,
        selfBaseUrl: "",
        internalKey: null,
        allowShellTools: true,
        chatOfConversation: async () => id,
        currentModel: async () => null,
        integrations: {
          gateDecision: async (_conversationId, name) => {
            classified.push(name);
            return name === "integration_update" || kind === "coordinator" ? "ask" : undefined;
          },
          isReadCall: () => false,
        },
      });
      registry.install(
        defineExtension({
          name: `unattended-${kind}`,
          hooks: [gate],
          tools: [
            defineTool({
              name: "send_message",
              description: "Reply to the member",
              parameters: Type.Object({}),
              execute: async () => {
                replies++;
                return { output: [{ type: "text", text: "delivered" }] };
              },
            }),
            defineTool({
              name: "integration_update",
              description: "Update an external record",
              parameters: Type.Object({}),
              execute: async () => {
                executions++;
                return { output: [{ type: "text", text: "updated" }] };
              },
            }),
          ],
        }),
      );
      const faux = fauxProvider();
      faux.setResponses([
        ...(kind === "coordinator"
          ? []
          : [
              fauxAssistantMessage(fauxToolCall("integration_update", {}, { id: "dangerous-call" }), {
                stopReason: "toolUse",
              }),
            ]),
        fauxAssistantMessage(fauxToolCall("send_message", {}, { id: "report-call" }), { stopReason: "toolUse" }),
        fauxAssistantMessage("Finished."),
      ]);
      const models = createModels();
      models.setProvider(faux.provider);
      const h = await open(registry, models);
      try {
        const c = await h.createConversation(
          { ownership: { kind: "ownerless" }, agent: { model: { provider: "faux", modelId: "faux-1" } } },
          context,
        );
        const submitted = await c.submit({ type: "input", content: "Run unattended" }, context);
        expect((await (await h.submission(submitted.id, context))!.wait(context)).status).toBe("done");
        expect(executions).toBe(0);
        expect(replies).toBe(1);
        if (kind === "coordinator") expect(classified).toEqual([]);
        expect((await threads.listEvents(stack.orgId, id)).some((e) => e.event.type === "approval_request")).toBe(
          false,
        );
      } finally {
        await h.close(context);
      }
    },
  );

  it("blocks a command tool when the conversation has no approval mapping", async () => {
    let executions = 0;
    const registry = createRegistry();
    const gate = createApprovalGate({
      pool: stack.env.db,
      threads,
      chats: new ChatStore(stack.env.db),
      orgKv: new OrgKvStore(stack.env.db),
      log,
      execPolicy: {} as never,
      approvalTimeoutMs: 60_000,
      selfBaseUrl: "",
      internalKey: null,
      allowShellTools: true,
      // The mapping is missing, so no chat policy can be read. Failing open
      // here would skip the exec policy, the shell allowlist and the card.
      chatOfConversation: async () => null,
      currentModel: async () => null,
    });
    registry.install(
      defineExtension({
        name: "unmapped-gate",
        hooks: [gate],
        tools: [
          defineTool({
            name: "bash",
            description: "bash",
            parameters: Type.Object({}),
            execute: async () => {
              executions++;
              return { output: [{ type: "text", text: "ran" }] };
            },
          }),
        ],
      }),
    );
    const faux = fauxProvider();
    faux.setResponses([
      fauxAssistantMessage(fauxToolCall("bash", {}, { id: "unmapped-call" }), { stopReason: "toolUse" }),
      fauxAssistantMessage("could not run"),
    ]);
    const models = createModels();
    models.setProvider(faux.provider);
    const h = await open(registry, models);
    const c = await h.createConversation(
      {
        ownership: { kind: "ownerless" },
        agent: { model: { provider: "faux", modelId: "faux-1" } },
      },
      context,
    );
    try {
      const submission = await c.submit({ type: "input", content: "run it" }, context);
      expect((await (await h.submission(submission.id, context))!.wait(context)).status).toBe("done");
      expect(executions).toBe(0);
      const rows = await stack.env.db.query<{ record: string }>(
        "SELECT record FROM entries WHERE conversation_id = $1 ORDER BY id",
        [Number(c.id)],
      );
      expect(rows.rows.map((r) => r.record).join("\n")).toContain("denied: this conversation has no approval mapping");
    } finally {
      await h.close(context);
    }
  }, 15_000);

  it("recovers an interrupted Machine command without dispatching it to the replacement connection", async () => {
    const registry = createRegistry();
    registry.install(CodingTools);
    const faux = fauxProvider();
    faux.setResponses([
      fauxAssistantMessage(fauxToolCall("bash", { command: "pwd" }, { id: "machine-call" }), { stopReason: "toolUse" }),
      fauxAssistantMessage("Command interrupted"),
    ]);
    const models = createModels();
    models.setProvider(faux.provider);
    const frames: string[] = [];
    const openOn = (connId: string) => {
      const dispatch = new MachineDispatch({
        machineHolder: () => ({ conn_id: connId, org_id: stack.orgId }),
        sendMachineToolDispatch: () => {
          frames.push(connId);
          return true;
        },
        sendMachineToolCancel: () => true,
        machineOnline: () => true,
        machineRequest: async () => ({ ok: true, value: null }),
      });
      return open(
        registry,
        models,
        () =>
          new MachineExecutionEnv({
            machineId: "machine",
            orgId: stack.orgId,
            chatId: "chat",
            workdir: "/work",
            timeoutMs: 5000,
            dispatch,
            stage: async () => "artifact",
          }),
      );
    };
    let h = await openOn("first");
    try {
      const c = await h.createConversation(
        {
          ownership: { kind: "ownerless" },
          agent: { model: { provider: "faux", modelId: "faux-1" } },
        },
        context,
      );
      const submission = await c.submit({ type: "input", content: "Show the working directory" }, context);
      await until(async () => frames.length > 0);
      await h.close(context);
      h = await openOn("replacement");
      h.resume();
      expect((await (await h.submission(submission.id, context))!.wait(context)).status).toBe("done");
      expect(frames).toEqual(["first"]);
    } finally {
      await h.close(context);
    }
  }, 15_000);

  it("does not replay a skill publication interrupted after its external effect", async () => {
    const push = new SkillRuntime({} as never).tools().find((t) => t.name === "push_skill")!;
    let calls = 0;
    let started!: () => void;
    const reached = new Promise<void>((r) => {
      started = r;
    });
    const tool: ToolRegistration = {
      ...push,
      execute: async (_args, _api, ctx) => {
        calls++;
        started();
        await new Promise<void>((_resolve, reject) => {
          ctx.abortSignal!.addEventListener("abort", () => reject(ctx.abortSignal!.reason), { once: true });
        });
        return {};
      },
    };
    const registry = createRegistry();
    registry.install(defineExtension({ name: "push-test", tools: [tool] }));
    const faux = fauxProvider();
    faux.setResponses([
      fauxAssistantMessage(fauxToolCall("push_skill", { slug: "example" }), {
        stopReason: "toolUse",
      }),
      fauxAssistantMessage("interrupted publication reported"),
    ]);
    const models = createModels();
    models.setProvider(faux.provider);
    let h = await open(registry, models);
    const c = await h.createConversation(
      {
        ownership: { kind: "ownerless" },
        agent: { model: { provider: "faux", modelId: "faux-1" } },
      },
      context,
    );
    try {
      const submission = await c.submit({ type: "input", content: "publish" }, context);
      await reached;
      await h.close(context);
      h = await open(registry, models);
      h.resume();
      expect((await (await h.submission(submission.id, context))!.wait(context)).status).toBe("done");
      expect(calls).toBe(1);
    } finally {
      await h.close(context);
    }
  }, 15_000);
});
