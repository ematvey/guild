// A Thread accepts a turn, handles a follow-up, and stops when requested.

import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { kagentAnswer, setupGatewayStack, type GatewayStack } from "./support/gateway-stack.js";
import { assistantMessageEvent, userMessageEvent } from "../platform/domain/thread-events.js";
import { generateThreadTitle } from "../harness/title.js";
import { waitFor } from "./support/wait.js";

const MODEL = "Mode-Test-Model";

describe("turn flow", () => {
  let stack: GatewayStack;

  beforeAll(async () => {
    stack = await setupGatewayStack();
    await stack.routeModel(MODEL);
  });

  afterAll(async () => {
    await stack?.close();
  }, 90_000);

  const headers = (): Record<string, string> => ({
    authorization: `Bearer ${stack.memberToken}`,
    "content-type": "application/json",
  });

  async function createChat(): Promise<string> {
    const created = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/chats",
      headers: headers(),
      payload: { title: "turn modes" },
    });
    expect(created.statusCode).toBe(200);
    return (JSON.parse(created.body) as { id: string }).id;
  }

  async function submit(chatId: string, content: string): Promise<void> {
    const sent = await stack.env.app.inject({
      method: "POST",
      url: `/api/v1/threads/${chatId}/turns`,
      headers: headers(),
      payload: { model: MODEL, messages: [{ role: "user", content }] },
    });
    expect(sent.statusCode).toBe(200);
  }

  async function assistantTexts(chatId: string): Promise<string[]> {
    const thread = await stack.env.app.inject({
      method: "GET",
      url: `/api/v1/chats/${chatId}/thread`,
      headers: headers(),
    });
    const events = (JSON.parse(thread.body) as { events: { event: Record<string, unknown> }[] }).events;
    return events
      .filter((e) => e.event.type === "assistant_message")
      .map((e) => ((e.event as { blocks: { type: string; text?: string }[] }).blocks ?? []).filter((b) => b.type === "text").map((b) => b.text ?? "").join(""));
  }

  async function generating(chatId: string): Promise<boolean | undefined> {
    const list = await stack.env.app.inject({ method: "GET", url: "/api/v1/chats", headers: headers() });
    return (JSON.parse(list.body) as { chats: { id: string; generating: boolean }[] }).chats.find(
      (c) => c.id === chatId,
    )?.generating;
  }

  it("uses the configured gateway and model alias for semantic titles", async () => {
    const fake = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(new Response(JSON.stringify({
      choices: [{ message: { content: 'Title: "Connector migration coverage"' } }],
    })));
    try {
      const route = { url: "https://gateway.example.test/v1/chat/completions", model: "title-model" };
      const title = await generateThreadTitle("How much work is left to replace our adapters?", route, new AbortController().signal);
      expect(title).toBe("Connector migration coverage");
      fake.mockResolvedValueOnce(new Response(JSON.stringify({
        choices: [{ message: { content: "" } }],
      })));
      await expect(generateThreadTitle("Keep the first message private", route, new AbortController().signal))
        .resolves.toBe("");
      const [url, options] = fake.mock.calls[0]!;
      expect(url).toBe(route.url);
      expect(JSON.parse(String(options?.body))).toMatchObject({
        model: "title-model",
        messages: [{ role: "system" }, { role: "user", content: "How much work is left to replace our adapters?" }],
      });
    } finally {
      fake.mockRestore();
    }
  });

  it("recalls memory only on the first message and retains the completed turn privately", async () => {
    const fixture = await setupGatewayStack({
      GUILD_HINDSIGHT_URL: "https://memory.example.test",
      GUILD_HOSTED_FILES_ORIGIN: "https://files.example.test",
    });
    const fetchImpl = globalThis.fetch;
    const retained = Promise.withResolvers<{ path: string; body: unknown }>();
    const release = Promise.withResolvers<void>();
    let recalls = 0;
    const fake = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = new URL(String(input));
      if (url.hostname !== "memory.example.test") return fetchImpl(input, init);
      if (url.pathname.endsWith("/memories")) {
        retained.resolve({ path: decodeURIComponent(url.pathname), body: JSON.parse(String(init?.body)) });
        await release.promise;
        return Response.json({ success: true }, { status: 202 });
      }
      recalls++;
      return decodeURIComponent(url.pathname).startsWith("/v1/default/banks/private:")
        ? Response.json({ results: null })
        : Response.json({ results: [null, { text: 42 }, { text: "Shared fixture note" }] });
    });
    try {
      const headers = { authorization: `Bearer ${fixture.memberToken}` };
      const chat = await fixture.env.app.inject({
        method: "POST", url: "/api/v1/chats", headers, payload: { title: "Memory fixture" },
      });
      expect(chat.statusCode).toBe(200);
      const { id } = chat.json() as { id: string };
      fixture.mock.setResponses([kagentAnswer("Completed")]);
      const turn = await fixture.env.app.inject({
        method: "POST", url: `/api/v1/threads/${id}/turns`, headers,
        payload: { model: "assistant", messages: [{ role: "user", content: "Continue with the task" }] },
      });
      expect(turn.statusCode).toBe(200);
      await waitFor(async () => {
        const { rows } = await fixture.env.db.query("SELECT status FROM turn_commands WHERE chat_id=$1", [id]);
        return rows[0]?.status === "completed";
      });
      const [sent] = fixture.mock.requests;
      const envelope = JSON.stringify(sent?.body.params);
      expect(envelope).toContain("Shared fixture note");
      expect(envelope).toContain("Continue with the task");
      expect(envelope).not.toContain("Thread files");
      expect(recalls).toBe(2);
      expect(fixture.mock.requests).toHaveLength(1);
      const { path, body } = await retained.promise;
      const { user_message_id: commandId } = turn.json();
      const { rows: [command] } = await fixture.env.db.query(
        "SELECT status, payload ? 'pending_memory' AS pending FROM turn_commands WHERE id=$1", [commandId],
      );
      expect(command).toEqual({ status: "completed", pending: true });
      expect(path).toMatch(new RegExp(`/banks/private:${fixture.orgId}:[^:]+:${fixture.memberId}/memories$`));
      const agentId = path.split(":")[2];
      const manualSave = await fixture.env.app.inject({
        method: "PUT", url: `/api/v1/agents/${agentId}/private-memory/${commandId}`,
        headers, payload: { content: "manual note" },
      });
      expect(manualSave.statusCode).toBe(404);
      expect(body).toEqual({
        items: [{ document_id: commandId, content: JSON.stringify({ member: "Continue with the task", answer: "Completed" }) }],
        async: true,
      });
      release.resolve();
      await waitFor(async () => {
        const { rows: [row] } = await fixture.env.db.query(
          "SELECT payload ? 'pending_memory' AS pending FROM turn_commands WHERE id=$1", [commandId],
        );
        return row?.pending === false;
      });
      fixture.mock.setResponses([kagentAnswer("Follow-up")]);
      const followUp = await fixture.env.app.inject({
        method: "POST", url: `/api/v1/threads/${id}/turns`, headers,
        payload: { model: "assistant", messages: [{ role: "user", content: "Follow-up question" }] },
      });
      expect(followUp.statusCode).toBe(200);
      await waitFor(async () => fixture.mock.requests.length === 2);
      const laterEnvelope = JSON.stringify(fixture.mock.requests[1]?.body.params);
      expect(laterEnvelope).toContain("Follow-up question");
      expect(laterEnvelope).not.toContain("Shared fixture note");
      expect(laterEnvelope).not.toContain("Earlier messages");
      expect(recalls).toBe(2);
    } finally {
      release.resolve();
      await fixture.close();
      fake.mockRestore();
    }
  });

  it("names an untitled Thread from its first message without another Task", async () => {
    const created = await stack.env.app.inject({
      method: "POST", url: "/api/v1/chats", headers: headers(), payload: {},
    });
    expect(created.statusCode).toBe(200);
    const { id } = created.json() as { id: string };
    const start = stack.mock.requests.length;
    stack.mock.setResponses([kagentAnswer("ready"), kagentAnswer("next")]);
    await submit(id, "  Compare   connector coverage  ");
    await waitFor(async () => (await assistantTexts(id)).includes("ready"));
    await waitFor(async () => (await generating(id)) === false);
    await submit(id, "A different question");
    await waitFor(async () => (await assistantTexts(id)).includes("next"));
    const { rows } = await stack.env.db.query(
      "SELECT c.title, t.title AS thread_title FROM chats c JOIN agent_threads t ON t.chat_id=c.id WHERE c.id=$1",
      [id],
    );
    expect(rows[0]).toEqual({ title: "Compare connector coverage", thread_title: "Compare connector coverage" });
    expect(stack.mock.requests.slice(start).map(({ body }) => body.method))
      .toEqual(["SendStreamingMessage", "SendStreamingMessage"]);
  });

  it("journals kagent tool activity once per call and excludes private thought text", async () => {
    const chatId = await createChat();
    const task = { id: crypto.randomUUID(), contextId: crypto.randomUUID() };
    const call = { data: { id: "tool-1", name: "read_example", args: { limit: 2 } },
      metadata: { "kagent.dev/a2a/part-type": "function_call" } };
    const result = { data: { id: "tool-1", name: "read_example", response: { count: 2 } },
      metadata: { "kagent.dev/a2a/part-type": "function_response" } };
    const history = { messageId: crypto.randomUUID(), role: "ROLE_AGENT", parts: [call, result] };
    const artifact = { artifactId: crypto.randomUUID(),
      metadata: { "kagent.dev/a2a/reasoning-summary": "Compared the examples" }, parts: [
      { text: "private reasoning", metadata: { "kagent.dev/a2a/thought": true } }, { text: "Found two examples" },
    ] };
    stack.mock.setResponses([{
      body: ({ body }) => [
        { statusUpdate: { taskId: task.id, contextId: task.contextId, status: { state: "TASK_STATE_WORKING", message: history } } },
        { artifactUpdate: { taskId: task.id, contextId: task.contextId, artifact } },
        { task: { ...task, status: { state: "TASK_STATE_COMPLETED" }, history: [history], artifacts: [artifact] } },
      ].map((item) => `data: ${JSON.stringify({ jsonrpc: "2.0", id: body.id, result: item })}\n\n`).join(""),
    }]);
    await submit(chatId, "Find examples");
    await waitFor(async () => (await generating(chatId)) === false);
    const { rows } = await stack.env.db.query(
      "SELECT payload FROM thread_events WHERE chat_id=$1 ORDER BY seq", [chatId],
    );
    const activity = rows.map(({ payload }) => payload).filter(({ type }) => type !== "user_message");
    expect(activity).toMatchObject([
      { type: "assistant_message", model: "", turn: 1, step: 1, blocks: [
        { type: "tool_call", name: "read_example", arguments: '{"limit":2}' },
      ] },
      { type: "tool_result", turn: 1, step: 1, name: "read_example", content: '{"count":2}', is_error: false },
      { type: "assistant_message", model: "", turn: 1, step: 2, blocks: [{ type: "reasoning", text: "Compared the examples" }, { type: "text", text: "Found two examples" }] },
    ]);
    expect(activity[1].call_id).toBe(activity[0].blocks[0].id);
  });

  it("keeps tool-round commentary out of the final answer and preserves parallel calls", async () => {
    const chatId = await createChat();
    const task = { id: crypto.randomUUID(), contextId: crypto.randomUUID() };
    const activity = (kind: string, id: string) => ({
      data: { id, name: "fixture_tool", ...(kind === "function_call" ? { args: {} } : { response: { ok: true } }) },
      metadata: { "kagent.dev/a2a/part-type": kind },
    });
    const rounds = [
      { artifactId: "tools", parts: [{ text: "Checking two sources." }, activity("function_call", "a"), activity("function_call", "b")] },
      { artifactId: "results", parts: [activity("function_response", "a"), activity("function_response", "b")] },
      { artifactId: "final", parts: [{ text: "Both sources agree." }] },
    ];
    stack.mock.setResponses([{
      body: ({ body }) => [
        { artifactUpdate: { taskId: task.id, contextId: task.contextId, artifact: rounds[0] } },
        { task: { ...task, status: { state: "TASK_STATE_COMPLETED" }, artifacts: rounds } },
      ].map((result) => `data: ${JSON.stringify({ jsonrpc: "2.0", id: body.id, result })}\n\n`).join(""),
    }]);
    await submit(chatId, "Check two sources");
    await waitFor(async () => (await assistantTexts(chatId)).includes("Both sources agree."));
    const { rows } = await stack.env.app.platform.threads.listEventPage(stack.orgId, chatId, { limit: 50 });
    const messages = rows.flatMap(({ event }) => event.type === "assistant_message" ? [event] : []);
    const text = (message: typeof messages[number]) =>
      message.blocks.flatMap((block) => block.type === "text" ? [block.text] : []);
    expect(messages.filter((message) => message.step === 1).flatMap(text)).toEqual(["Checking two sources."]);
    expect(messages.filter((message) => message.step === 2).flatMap(text)).toEqual(["Both sources agree."]);
    expect(messages.flatMap((message) => message.blocks).filter(({ type }) => type === "tool_call")).toHaveLength(2);
    expect(rows.filter(({ event }) => event.type === "tool_result")).toHaveLength(2);
  });

  it("preserves artifact order, replaces interim text and excludes thoughts from live deltas", async () => {
    const chatId = await createChat();
    const { feed, runtime } = stack.env.app.platform;
    const publish = feed.dirty.bind(feed);
    const snapshots: string[] = [];
    const thinkingSnapshots: string[] = [];
    const dirty = vi.spyOn(feed, "dirty").mockImplementation((chat) => {
      if (chat === chatId) {
        const { text, thinking } = runtime.liveBuffers(chat);
        snapshots.push(text);
        thinkingSnapshots.push(thinking);
      }
      publish(chat);
    });
    const events = vi.spyOn(feed, "event");
    const task = { id: crypto.randomUUID(), contextId: crypto.randomUUID() };
    const artifact = (artifactId: string, text: string): { artifactId: string; parts: { text: string; metadata?: Record<string, unknown> }[] } =>
      ({ artifactId, parts: [{ text }] });
    const update = (item: ReturnType<typeof artifact>, append = false) => ({
      artifactUpdate: { taskId: task.id, contextId: task.contextId, artifact: item, append },
    });
    const summary = { ...artifact("first", "Corrected"), metadata: { "kagent.dev/a2a/reasoning-summary": "Checked the draft" } };
    const complete = [summary, artifact("second", " note complete")];
    const frames = [
      { task: { ...task, status: { state: "TASK_STATE_WORKING" }, artifacts: [artifact("first", "Draft")] } },
      update(artifact("second", " note")),
      update(summary),
      update(artifact("second", " complete"), true),
      update({ artifactId: "thought", parts: [{ text: "private", metadata: { "kagent.dev/a2a/thought": true } }] }),
      { task: { ...task, status: { state: "TASK_STATE_COMPLETED" }, artifacts: complete } },
    ];
    stack.mock.setResponses([{
      body: ({ body }) => frames.map((result) =>
        `data: ${JSON.stringify({ jsonrpc: "2.0", id: body.id, result })}\n\n`).join(""),
    }]);
    try {
      await submit(chatId, "Draft and revise");
      await waitFor(async () => (await generating(chatId)) === false);
      expect(snapshots).toEqual(["Draft", "Draft note", "Corrected note", "Corrected note complete"]);
      expect(events.mock.calls.filter(([id, event]) => id === chatId && event.type === "delta").map(([, event]) => event))
        .toEqual([{ type: "delta", content: "Draft" }, { type: "delta", content: " note" }, { type: "delta", content: " complete" }]);
      expect(thinkingSnapshots).toEqual(["", "", "Checked the draft", "Checked the draft"]);
      expect(events.mock.calls.filter(([id, event]) => id === chatId && event.type === "thinking_delta").map(([, event]) => event))
        .toEqual([{ type: "thinking_delta", content: "Checked the draft" }]);
      expect(await assistantTexts(chatId)).toEqual(["Corrected note complete"]);
    } finally {
      events.mockRestore();
      dirty.mockRestore();
    }
  });

  it("projects the latest cumulative usage into the assistant message and Run", async () => {
    const chatId = await createChat();
    const task = { id: crypto.randomUUID(), contextId: crypto.randomUUID() };
    const usage = (inputTokens: number, outputTokens: number, reasoningTokens: number, totalTokens: number) => ({
      "https://kagent.dev/extensions/usage/v1": { inputTokens, outputTokens, reasoningTokens, totalTokens },
    });
    stack.mock.setResponses([{
      body: ({ body }) => [
        { statusUpdate: { taskId: task.id, contextId: task.contextId,
          status: { state: "TASK_STATE_WORKING" }, metadata: usage(30, 4, 0, 34) } },
        { statusUpdate: { taskId: task.id, contextId: task.contextId,
          status: { state: "TASK_STATE_COMPLETED" }, metadata: usage(100, 14, 6, 120) } },
        { task: { ...task, status: { state: "TASK_STATE_COMPLETED" },
          artifacts: [{ artifactId: crypto.randomUUID(), parts: [{ text: "first answer" }] }] } },
      ].map((result) => `data: ${JSON.stringify({ jsonrpc: "2.0", id: body.id, result })}\n\n`).join(""),
    }]);
    await submit(chatId, "first question");
    await waitFor(async () => (await assistantTexts(chatId)).includes("first answer"));
    await waitFor(async () => (await generating(chatId)) === false);
    const { rows: events } = await stack.env.app.platform.threads.listEventPage(stack.orgId, chatId, {
      limit: 1, types: ["assistant_message"],
    });
    expect(events[0]?.event).toMatchObject({ usage: { tokens_in: 100, tokens_out: 20 } });
    const { rows: runs } = await stack.env.db.query(
      "SELECT r.tokens FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id WHERE t.chat_id=$1",
      [chatId],
    );
    expect(runs).toHaveLength(1);
    expect(Number(runs[0]?.tokens)).toBe(120);
  }, 90_000);

  it("quotes imported Thread messages once when creating its first Session", async () => {
    const chatId = await createChat();
    const { threads } = stack.env.app.platform;
    await threads.appendEvent(chatId, userMessageEvent("A previous Member message"));
    await threads.appendEvent(chatId, assistantMessageEvent(
      1, 1, [{ type: "text", text: "A previous assistant answer" }],
      { tokens_in: 0, tokens_out: 0, cost_usd: 0 }, MODEL,
    ));
    stack.mock.setResponses([kagentAnswer("first"), kagentAnswer("second")]);
    const before = stack.mock.requests.length;
    const messageAt = (index: number) => (stack.mock.requests[index]?.body.params as {
      message: { contextId?: string; parts: { text: string }[] };
    }).message;

    await submit(chatId, "Please continue");
    await waitFor(async () => (await assistantTexts(chatId)).includes("first"));
    await waitFor(async () => (await generating(chatId)) === false);
    const initial = messageAt(before);
    expect(initial.contextId).toBeUndefined();
    expect(initial.parts).toHaveLength(1);
    expect(initial.parts[0]?.text).toContain('"speaker":"member","text":"A previous Member message"');
    expect(initial.parts[0]?.text).toContain('"speaker":"assistant","text":"A previous assistant answer"');
    expect(initial.parts[0]?.text).toMatch(/\n\nPlease continue$/);

    await submit(chatId, "Then continue again");
    await waitFor(async () => (await assistantTexts(chatId)).includes("second"));
    await waitFor(async () => (await generating(chatId)) === false);
    const next = messageAt(before + 1);
    expect(next.contextId).toEqual(expect.any(String));
    expect(next.parts).toEqual([{ text: "Then continue again" }]);
  });

  it("runs a follow-up turn after the first", async () => {
    const chatId = await createChat();
    stack.mock.setResponses([kagentAnswer("one"), kagentAnswer("two")]);
    const firstRequestIndex = stack.mock.requests.length;
    await submit(chatId, "first");
    await waitFor(async () => (await assistantTexts(chatId)).includes("one"));
    await waitFor(async () => (await generating(chatId)) === false);
    await submit(chatId, "second");
    await waitFor(async () => (await assistantTexts(chatId)).includes("two"));
    expect(await assistantTexts(chatId)).toEqual(["one", "two"]);
    const first = stack.mock.requests[firstRequestIndex]?.body.params as { message: { contextId?: string } };
    const second = stack.mock.requests[firstRequestIndex + 1]?.body.params as { message: { contextId?: string } };
    expect(first.message.contextId).toBeUndefined();
    const pinned = await stack.env.db.query("SELECT kagent_session_id FROM chats WHERE id = $1", [chatId]);
    expect(second.message.contextId).toEqual(expect.any(String));
    expect(second.message.contextId).toBe(pinned.rows[0]?.kagent_session_id);
    await waitFor(async () => (await generating(chatId)) === false);
    const { rows } = await stack.env.db.query(
      `SELECT r.id, r.trigger, r.status, r.summary, c.id AS command_id
       FROM agent_threads t JOIN agent_runs r ON r.thread_id = t.id
       JOIN turn_commands c ON c.id = r.id
       WHERE t.chat_id = $1 ORDER BY c.position`,
      [chatId],
    );
    expect(rows).toEqual(["one", "two"].map((summary) => ({
      id: expect.any(String), command_id: expect.any(String), trigger: "message", status: "succeeded", summary,
    })));
  }, 90_000);

  it("closes the completed stream before admitting a follow-up", async () => {
    const chatId = await createChat();
    const { runtime, turnCommands, feed } = stack.env.app.platform;
    const transitions: string[] = [];
    runtime.setStreamSink({
      open: () => { transitions.push("open"); },
      close: () => { transitions.push("close"); },
      dirty() {},
      event() {},
    });
    const finish = turnCommands.finish.bind(turnCommands);
    const { promise: committed, resolve: didCommit } = Promise.withResolvers<void>();
    const { promise: release, resolve: resume } = Promise.withResolvers<void>();
    const hook = vi.spyOn(turnCommands, "finish").mockImplementationOnce(async (...args) => {
      await finish(...args);
      didCommit();
      await release;
    });
    try {
      stack.mock.setResponses([kagentAnswer("first"), kagentAnswer("second")]);
      await submit(chatId, "first");
      await committed;
      expect(transitions).toEqual(["open", "close"]);
      await submit(chatId, "second");
      await waitFor(async () => (await assistantTexts(chatId)).includes("second"));
      await waitFor(() => transitions.length === 4);
      expect(transitions).toEqual(["open", "close", "open", "close"]);
    } finally {
      resume();
      hook.mockRestore();
      runtime.setStreamSink(feed);
    }
  });

  it("rechecks a known Task after a read failure without resending the turn", async () => {
    const chatId = await createChat();
    const taskId = crypto.randomUUID();
    const contextId = crypto.randomUUID();
    const task = { id: taskId, contextId, status: { state: "TASK_STATE_WORKING" } };
    const baseline = stack.mock.requests.length;
    const { promise: readStarted, resolve: observeRead } = Promise.withResolvers<void>();
    const { promise: waitForRelease, resolve: releaseRead } = Promise.withResolvers<void>();
    stack.mock.setResponses([
      { body: `data: ${JSON.stringify({ result: { task } })}\n\n` },
      { status: 503, body: "controller not ready" },
      {
        contentType: "application/json",
        async body() {
          observeRead();
          await waitForRelease;
          return JSON.stringify({
            result: {
              ...task,
              status: { state: "TASK_STATE_COMPLETED" },
              metadata: { "https://kagent.dev/extensions/usage/v1": { inputTokens: 40, outputTokens: 7, totalTokens: 47 } },
              artifacts: [{ artifactId: crypto.randomUUID(), parts: [{ text: "recovered response" }] }],
            },
          });
        },
      },
    ]);
    const { chats, config } = stack.env.app.platform;
    const [namespace, agent] = config.kagent.personalAgent.split("/") as [string, string];
    try {
      await submit(chatId, "recover this turn");
      await readStarted;
      expect(await chats.activeMemberForSession(contextId, namespace, agent)).toMatchObject({
        org_id: stack.orgId, user_id: stack.memberId,
      });
      expect(await chats.activeMemberForSession(contextId, namespace, "different-agent")).toBeUndefined();
      expect(await chats.activeMemberForSession(crypto.randomUUID(), namespace, agent)).toBeUndefined();
    } finally {
      releaseRead();
    }
    await waitFor(async () => (await assistantTexts(chatId)).includes("recovered response"));
    await waitFor(async () => (await generating(chatId)) === false);
    expect(await chats.activeMemberForSession(contextId, namespace, agent)).toBeUndefined();
    const { rows } = await stack.env.app.platform.threads.listEventPage(stack.orgId, chatId, {
      limit: 1, types: ["assistant_message"],
    });
    expect(rows[0]?.event).toMatchObject({ usage: { tokens_in: 40, tokens_out: 7 } });
    expect(stack.mock.requests.slice(baseline).map((request) => request.body.method))
      .toEqual(["SendStreamingMessage", "GetTask", "GetTask"]);
  });

  it.each([true, false])("retains the Run trace and usage on subscription with terminal snapshot %s", async (snapshot) => {
    const chatId = await createChat();
    const task = { id: crypto.randomUUID(), contextId: crypto.randomUUID(), status: { state: "TASK_STATE_WORKING" } };
    const traceparent = "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01";
    const parent = vi.spyOn(stack.env.app.platform.agents.runs, "hostedTraceparent").mockResolvedValue(traceparent);
    const baseline = stack.mock.requests.length;
    const completed = { ...task, status: { state: "TASK_STATE_COMPLETED" },
      artifacts: [{ artifactId: "result", parts: [{ text: "Resubscribed answer" }] }],
    };
    const statusUpdate = { taskId: task.id, contextId: task.contextId, status: completed.status,
      metadata: { "https://kagent.dev/extensions/usage/v1": { inputTokens: 80, outputTokens: 9 } },
    };
    stack.mock.setResponses([
      { body: `data: ${JSON.stringify({ result: { task } })}\n\n` },
      { contentType: "application/json", body: JSON.stringify({ result: task }) },
      { body: `data: ${JSON.stringify({ result: snapshot ? { task: { ...completed, metadata: statusUpdate.metadata } } : { statusUpdate } })}\n\n` },
      ...(!snapshot ? [{ contentType: "application/json", body: JSON.stringify({ result: completed }) }] : []),
    ]);
    try {
      await submit(chatId, "Reconnect to the Task");
      await waitFor(async () => (await assistantTexts(chatId)).includes("Resubscribed answer"));
      await waitFor(async () => (await generating(chatId)) === false);
      const attempts = stack.mock.requests.slice(baseline);
      expect(attempts.map(({ body }) => body.method)).toEqual(["SendStreamingMessage", "GetTask", "SubscribeToTask", ...(!snapshot ? ["GetTask"] : [])]);
      expect(attempts.map(({ headers }) => headers.traceparent)).toEqual(Array(attempts.length).fill(traceparent));
      const { rows } = await stack.env.app.platform.threads.listEventPage(stack.orgId, chatId, {
        limit: 1, types: ["assistant_message"],
      });
      expect(rows[0]?.event).toMatchObject({ usage: { tokens_in: 80, tokens_out: 9 } });
    } finally {
      parent.mockRestore();
    }
  });

  it("publishes only the hosted files from the completing Task and keeps a retried upload idempotent", async () => {
    const chatId = await createChat();
    const id = crypto.randomUUID();
    const ready = Promise.withResolvers<void>();
    const release = Promise.withResolvers<void>();
    const response = kagentAnswer("file ready");
    stack.mock.setResponses([{
      ...response,
      async body(request) {
        ready.resolve();
        await release.promise;
        return typeof response.body === "function" ? response.body(request) : response.body ?? "";
      },
    }]);
    const sent = await stack.env.app.inject({
      method: "POST",
      url: `/api/v1/threads/${chatId}/turns`,
      headers: headers(),
      payload: { model: MODEL, user_message_id: id, messages: [{ role: "user", content: "Make a file" }] },
    });
    expect(sent.statusCode).toBe(200);
    await ready.promise;
    const attachments = stack.env.app.platform.attachments;
    const file = {
      id: crypto.randomUUID(), orgId: stack.orgId, chatId, authorId: stack.memberId, commandId: id,
      filename: "fixture.txt", contentType: "text/plain", sizeBytes: 8, objectKey: "fixture",
    };
    const persist = vi.fn(async () => {});
    try {
      const first = await attachments.createAgentFile(file, persist);
      expect(await attachments.createAgentFile(file, persist)).toEqual(first);
      expect(persist).toHaveBeenCalledTimes(1);
      await stack.env.db.query(
        `INSERT INTO attachments (id,org_id,chat_id,filename,content_type,size_bytes,object_key,author_kind,author_id)
         VALUES ($1,$2,$3,'historical.txt','text/plain',1,'historical','agent',$4)`,
        [crypto.randomUUID(), stack.orgId, chatId, stack.memberId],
      );
    } finally {
      release.resolve();
    }
    await waitFor(async () => (await generating(chatId)) === false);
    const { rows } = await stack.env.app.platform.threads.listEventPage(stack.orgId, chatId, {
      limit: 1, types: ["assistant_message"],
    });
    expect(rows[0]?.event).toMatchObject({ attachments: [{ id: file.id, filename: file.filename }] });
    if (rows[0]?.event.type === "assistant_message") expect(rows[0].event.attachments).toHaveLength(1);
    await expect(attachments.createAgentFile({ ...file, id: crypto.randomUUID() }, persist)).rejects.toMatchObject({
      code: "hosted_files_closed",
    });
    expect(persist).toHaveBeenCalledTimes(1);
  });

  it("admits a retried request once when its original process stopped before admission", async () => {
    const chatId = await createChat();
    const id = crypto.randomUUID();
    const payload = { model: MODEL, user_message_id: id, messages: [{ role: "user", content: "Resume this turn" }] };
    const request = { ...payload, chat_id: chatId, client_tools: false, attachment_ids: [] };
    await stack.env.db.query(
      `INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload)
       VALUES ($1, $2, $3, $4, $5, $6)`,
      [id, stack.orgId, stack.memberId, chatId, request, { model: MODEL, user_message: "Resume this turn" }],
    );
    const before = stack.mock.requests.length;
    stack.mock.setResponses([kagentAnswer("retried answer")]);
    const retry = () => stack.env.app.inject({
      method: "POST",
      url: `/api/v1/threads/${chatId}/turns`,
      headers: headers(),
      payload,
    });
    const responses = await Promise.all([retry(), retry()]);
    for (const response of responses) {
      expect(response.statusCode).toBe(200);
      expect(JSON.parse(response.body)).toMatchObject({ user_message_id: id, queued: false });
    }
    await waitFor(async () => (await assistantTexts(chatId)).includes("retried answer"));
    expect(stack.mock.requests.slice(before).map(({ body }) => body.method)).toEqual(["SendStreamingMessage"]);
  });

  it("recovers the first Task and Session by message ID when the send response is lost", async () => {
    const chatId = await createChat();
    const taskId = crypto.randomUUID();
    const contextId = crypto.randomUUID();
    const baseline = stack.mock.requests.length;
    const task = {
      id: taskId, contextId,
      status: { state: "TASK_STATE_COMPLETED" },
      artifacts: [{ artifactId: crypto.randomUUID(), parts: [{ text: "recovered first response" }] }],
    };
    stack.mock.setResponses([
      { status: 503, body: "response lost" },
      {
        contentType: "application/json",
        body: JSON.stringify({ result: { tasks: [{ ...task, history: [] }], nextPageToken: "next" } }),
      },
      {
        contentType: "application/json",
        body: () => {
          const sent = stack.mock.requests[baseline]!.body.params as { message: { messageId: string } };
          return JSON.stringify({
            result: { tasks: [{ ...task, history: [{ role: "ROLE_USER", messageId: sent.message.messageId }] }] },
          });
        },
      },
      { contentType: "application/json", body: JSON.stringify({ result: task }) },
    ]);
    await submit(chatId, "recover the initial response");
    await waitFor(async () => (await assistantTexts(chatId)).includes("recovered first response"));
    await waitFor(async () => (await generating(chatId)) === false);
    const requests = stack.mock.requests.slice(baseline).map((request) => request.body);
    expect(requests.map((request) => request.method)).toEqual(["SendStreamingMessage", "ListTasks", "ListTasks", "GetTask"]);
    expect(requests[2]?.params).toMatchObject({ pageToken: "next" });
    const linked = await stack.env.db.query(
      "SELECT kagent_session_id, kagent_task_id FROM chats JOIN turn_commands ON chat_id = chats.id WHERE chats.id = $1",
      [chatId],
    );
    expect(linked.rows[0]).toEqual({ kagent_session_id: contextId, kagent_task_id: taskId });
  });

  it("allows withdrawal and kagent admission to claim a command only once", async () => {
    const chatId = await createChat();
    const id = crypto.randomUUID();
    const { runtime, turnCommands } = stack.env.app.platform;
    const agent = await runtime.adoptChatAgent(chatId, stack.orgId, stack.memberId, "withdrawal");
    expect(agent).not.toBeNull();
    await turnCommands.accept(id, stack.orgId, stack.memberId, chatId, {}, { model: MODEL, kagent_target: "kagent/assistant", agent_id: agent!.agent_id });
    const withdraw = () => stack.env.app.inject({
      method: "DELETE",
      url: `/api/v1/threads/${chatId}/pending/${id}`,
      headers: { authorization: headers().authorization },
    });
    const [response, admission] = await Promise.all([
      withdraw(),
      turnCommands.admitKagent(chatId).then(Boolean),
    ]);
    expect(response.statusCode).toBe(admission ? 409 : 200);
    expect(await turnCommands.byId(id, chatId)).toMatchObject({
      status: admission ? "running" : "cancelled",
    });
    if (admission) {
      expect(response.json()).toMatchObject({ error: { code: "already_placed" } });
      expect((await turnCommands.activeKagent(chatId)).map((command) => command.id)).toEqual([id]);
    } else {
      expect(response.json()).toEqual({ withdrawn: true });
      expect(await turnCommands.activeKagent(chatId)).toEqual([]);
    }
    expect((await withdraw()).statusCode).toBe(409);
    const settled = await turnCommands.byId(id, chatId);
    if (settled?.invocation_id) await turnCommands.settleCancelled(id, settled.invocation_id);
  });

  it("queues a second turn on Guild and sends it after the active Task fails", async () => {
    const chatId = await createChat();
    const first = Promise.withResolvers<void>();
    const release = Promise.withResolvers<void>();
    const contextId = crypto.randomUUID();
    const taskId = crypto.randomUUID();
    const baseline = stack.mock.requests.length;
    stack.mock.setResponses([
      {
        async body({ body }) {
          first.resolve();
          await release.promise;
          return "data: " + JSON.stringify({
            jsonrpc: "2.0", id: body.id, result: { task: {
              id: taskId, contextId,
              status: { state: "TASK_STATE_FAILED", message: { parts: [{ text: "scripted failure" }] } },
            } },
          }) + "\n\n";
        },
      },
      kagentAnswer("follow-up answer"),
    ]);

    try {
      await submit(chatId, "first turn");
      await first.promise;
      const [active] = await stack.env.app.platform.turnCommands.activeKagent(chatId);
      const withdrawal = await stack.env.app.inject({
        method: "DELETE",
        url: `/api/v1/threads/${chatId}/pending/${active!.id}`,
        headers: { authorization: headers().authorization },
      });
      expect(withdrawal.statusCode).toBe(409);
      expect(withdrawal.json()).toMatchObject({ error: { code: "already_placed" } });
      const queuedId = crypto.randomUUID();
      const enqueue = () => stack.env.app.inject({
        method: "POST",
        url: `/api/v1/threads/${chatId}/turns`,
        headers: headers(),
        payload: { user_message_id: queuedId, model: MODEL, messages: [{ role: "user", content: "overlapping turn" }] },
      });
      for (const response of [await enqueue(), await enqueue()]) {
        expect(response.statusCode).toBe(200);
        expect(response.json()).toMatchObject({ accepted: true, queued: true, status: "pending", user_message_id: queuedId });
      }
      expect(await stack.env.app.platform.threads.queuedInputs(stack.orgId, chatId)).toEqual([
        { id: queuedId, kind: "message", mode: "queue", text: "overlapping turn", attachments: [] },
      ]);
      expect(stack.mock.requests.slice(baseline)).toHaveLength(1);
    } finally {
      release.resolve();
    }
    await waitFor(async () => (await assistantTexts(chatId)).includes("follow-up answer"));
    await waitFor(async () => (await generating(chatId)) === false);
    const { rows } = await stack.env.db.query(
      `SELECT r.status, r.error_message FROM agent_threads t
       JOIN agent_runs r ON r.thread_id = t.id WHERE t.chat_id = $1 ORDER BY r.created_at`,
      [chatId],
    );
    expect(rows).toEqual([
      { status: "failed", error_message: "scripted failure" },
      { status: "succeeded", error_message: null },
    ]);
    expect(stack.mock.requests.slice(baseline).map(({ body }) => body.method))
      .toEqual(["SendStreamingMessage", "SendStreamingMessage"]);
  });

  it("recovers a durable queue without a client retry", async () => {
    const chatId = await createChat();
    const id = crypto.randomUUID();
    const { runtime, turnCommands } = stack.env.app.platform;
    const agent = await runtime.adoptChatAgent(chatId, stack.orgId, stack.memberId, "queue recovery");
    await turnCommands.accept(id, stack.orgId, stack.memberId, chatId, {}, {
      kagent_target: "kagent/assistant", agent_id: agent.agent_id, user_message: "queued before startup",
    });
    const baseline = stack.mock.requests.length;
    stack.mock.setResponses([kagentAnswer("recovered queue answer")]);

    await stack.env.app.platform.chats.reconcileAllGenerating();
    await runtime.start();
    await waitFor(async () => (await assistantTexts(chatId)).includes("recovered queue answer"));
    await waitFor(async () => (await turnCommands.byId(id, chatId))?.status === "completed");
    await waitFor(async () => (await generating(chatId)) === false);
    const sent = stack.mock.requests.slice(baseline).filter(({ body }) => body.method === "SendStreamingMessage");
    expect(sent).toHaveLength(1);
    expect(sent[0]?.body.params).toMatchObject({ message: { messageId: id, parts: [{ text: "queued before startup" }] } });
    expect(await turnCommands.byId(id, chatId)).toMatchObject({ status: "completed" });
  });

  it("cancels the original kagent Task when Stop precedes admission", async () => {
    const chatId = await createChat();
    const task = { id: crypto.randomUUID(), contextId: crypto.randomUUID(), status: { state: "TASK_STATE_WORKING" } };
    const entered = Promise.withResolvers<void>();
    const release = Promise.withResolvers<void>();
    const baseline = stack.mock.requests.length;
    stack.mock.setResponses([
      {
        async body() {
          entered.resolve();
          await release.promise;
          return `data: ${JSON.stringify({ result: { task } })}\n\n`;
        },
      },
      { contentType: "application/json", body: JSON.stringify({ result: task }) },
      { status: 503, body: "controller restarting" },
      { contentType: "application/json", body: JSON.stringify({ result: task }) },
      { contentType: "application/json", body: JSON.stringify({ result: {
        ...task, status: { state: "TASK_STATE_CANCELED" },
      } }) },
    ]);
    try {
      await submit(chatId, "Wait for admission");
      await entered.promise;
      const stop = await stack.env.app.inject({
        method: "POST", url: `/api/v1/threads/${chatId}/stop`, headers: { authorization: headers().authorization },
      });
      expect(stop.statusCode).toBe(200);
    } finally {
      release.resolve();
    }
    await waitFor(async () => {
      const { rows } = await stack.env.db.query("SELECT status FROM turn_commands WHERE chat_id=$1", [chatId]);
      return rows[0]?.status === "cancelled";
    });
    const requests = stack.mock.requests.slice(baseline).map(({ body }) => body);
    expect(requests.map(({ method }) => method)).toEqual(["SendStreamingMessage", "GetTask", "CancelTask", "GetTask", "CancelTask"]);
    expect(requests.slice(1).every(({ params }) => (params as { id: string }).id === task.id)).toBe(true);
  });

  it("stops an idle chat without error", async () => {
    const chatId = await createChat();
    stack.mock.setResponses([kagentAnswer("done")]);
    await submit(chatId, "then stop");
    await waitFor(async () => (await generating(chatId)) === false);
    await stack.env.app.platform.runtime.stopChat(chatId);
    expect(await generating(chatId)).toBe(false);
  }, 90_000);
});
