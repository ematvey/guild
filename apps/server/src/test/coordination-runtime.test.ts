import { createHash, randomUUID } from "node:crypto";
import { mkdir, writeFile } from "node:fs/promises";
import path from "node:path";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { setupGatewayStack, type GatewayStack } from "./support/gateway-stack.js";
import { pendingReflectionInputs, recentCoordinationWork } from "../agents/store/coordination.js";
import { agentWorkspaceDir, TOTAL_MAX_CHARS } from "../agents/workspace-config.js";
import { waitFor } from "./support/wait.js";

const final = (text: string) =>
  `data: ${JSON.stringify({ choices: [{ delta: { content: text } }] })}\n\ndata: ${JSON.stringify({ choices: [{ delta: {}, finish_reason: "stop" }] })}\n\ndata: [DONE]\n\n`;
const call = (name: string, args: unknown) =>
  `data: ${JSON.stringify({ choices: [{ delta: { tool_calls: [{ index: 0, id: "coordination-call", type: "function", function: { name, arguments: JSON.stringify(args) } }] } }] })}\n\ndata: ${JSON.stringify({ choices: [{ delta: {}, finish_reason: "tool_calls" }] })}\n\ndata: [DONE]\n\n`;
let stack: GatewayStack;
beforeAll(async () => {
  const probe = createServer();
  await new Promise<void>((resolve) => probe.listen(0, "127.0.0.1", resolve));
  const port = (probe.address() as AddressInfo).port;
  await new Promise<void>((resolve) => probe.close(() => resolve()));
  stack = await setupGatewayStack({ GUILD_SELF_BASE_URL: `http://127.0.0.1:${port}` });
  await stack.env.app.listen({ port, host: "127.0.0.1" });
  stack.env.app.platform.coordination.stop();
  await stack.routeModel("coordination-test");
}, 30000);
afterAll(async () => {
  await stack?.close();
}, 30000);

describe("configured coordinator conversation", () => {
  it("records the exact complete MEMORY.md shown in the prompt before any file tool runs", async () => {
    const { app, config, db } = stack.env;
    const headers = { authorization: `Bearer ${stack.memberToken}` };
    const created = await app.inject({
      method: "POST",
      url: "/api/v1/agents",
      headers,
      payload: { name: "Memory reader", model: "coordination-test", tools: ["edit"] },
    });
    expect(created.statusCode, created.body).toBe(200);
    const agentId = created.json().agent.id as string;
    const root = agentWorkspaceDir(config.agentWorkspaceWriteRoot, stack.orgId, agentId);
    await mkdir(root, { recursive: true });
    const workspaceMemory = path.join(root, "MEMORY.md");
    const memory = "  # Workspace memory fixture\n\n";
    await writeFile(workspaceMemory, memory);

    const submit = async (checkQueued = false) => {
      const opened = await app.inject({
        method: "POST",
        url: `/api/v1/agents/${agentId}/threads`,
        headers,
        payload: { title: "Memory fixture" },
      });
      expect(opened.statusCode, opened.body).toBe(200);
      const threadId = opened.json().thread.id as string;
      const before = stack.mock.requests.length;
      const firstReply = Promise.withResolvers<string>();
      stack.mock.setResponses([
        { body: checkQueued ? () => firstReply.promise : final("Memory fixture complete") },
        { body: final("Memory fixture complete") },
      ]);
      const turn = (message: string) =>
        app.inject({
          method: "POST",
          url: `/api/v1/agents/${agentId}/threads/${threadId}/turns`,
          headers,
          payload: { message },
        });
      const currentRevision = async () =>
        (await db.query("SELECT hash FROM agent_memory_reads WHERE thread_id=$1 AND path='MEMORY.md'", [threadId]))
          .rows[0]?.hash;
      let revision: string | undefined;
      try {
        const result = await turn("Reply with the fixture result.");
        expect(result.statusCode, result.body).toBeLessThan(300);
        await waitFor(
          () =>
            stack.mock.requests.slice(before).some((r) => JSON.stringify(r.body).includes("Workspace memory fixture")),
          10000,
        );
        revision = await currentRevision();
        expect(JSON.stringify(stack.mock.requests[before]?.body)).not.toContain("guild_memory_revision");
        if (checkQueued) {
          const newer = memory + "Newer notes.\n";
          await writeFile(workspaceMemory, newer);
          const queued = await turn("Check the latest fixture notes.");
          expect(queued.statusCode, queued.body).toBeLessThan(300);
          expect(await currentRevision()).toBe(revision);
          firstReply.resolve(
            call("edit", {
              path: "MEMORY.md",
              edits: [{ oldText: "# Workspace memory fixture", newText: "# Stale edit" }],
            }),
          );
          await waitFor(
            () =>
              stack.mock.requests
                .slice(before + 1)
                .some((r) => JSON.stringify(r.body).includes("Memory changed or has not been read in this thread")),
            10000,
            100,
            "The stale edit did not return a reconciliation error",
          );
          await waitFor(
            () =>
              stack.mock.requests.slice(before + 1).some(({ body }) => {
                const request = JSON.stringify(body);
                return request.includes("Check the latest fixture notes.") && request.includes("Newer notes.");
              }),
            10000,
            100,
            "Queued request did not receive the newer memory",
          );
          expect(await currentRevision()).toBe(createHash("sha256").update(newer).digest("hex"));
        }
      } finally {
        firstReply.resolve(final("Memory fixture complete"));
      }
      await waitFor(
        async () =>
          (
            await db.query("SELECT 1 FROM agent_runs WHERE thread_id=$1 AND status NOT IN ('queued','running')", [
              threadId,
            ])
          ).rowCount === (checkQueued ? 2 : 1),
        10000,
      );
      return revision;
    };

    expect(await submit(true)).toBe(createHash("sha256").update(memory).digest("hex"));
    await writeFile(workspaceMemory, memory + "x".repeat(TOTAL_MAX_CHARS));
    expect(await submit()).toBeUndefined();
  }, 30000);

  it("refuses to open the personal Assistant inbox", async () => {
    const app = stack.env.app;
    const headers = { authorization: `Bearer ${stack.memberToken}` };
    const personal = await app.platform.agents.ensurePersonalAgentFor(stack.orgId, stack.memberId);
    for (const payload of [{}, { agent_id: personal!.id }]) {
      const opened = await app.inject({ method: "POST", url: "/api/v1/assistant", headers, payload });
      expect(opened.statusCode, opened.body).toBe(400);
      expect(opened.body).toContain("personal Assistant inbox is disabled");
    }
  });

  it("keeps the inbox thread on its own assistant", async () => {
    const app = stack.env.app;
    const headers = { authorization: `Bearer ${stack.memberToken}` };
    const created = await app.inject({
      method: "POST",
      url: "/api/v1/agents",
      headers,
      payload: { name: "Binding test agent", model: "coordination-test", resources: { assistant: { enabled: true } } },
    });
    expect(created.statusCode, created.body).toBe(200);
    const opened = await app.inject({
      method: "POST",
      url: "/api/v1/assistant",
      headers,
      payload: { agent_id: created.json().agent.id },
    });
    expect(opened.statusCode, opened.body).toBe(200);
    const inbox = opened.json() as { agent_id: string; chat_id: string };
    const read = await app.inject({ method: "GET", url: `/api/v1/threads/${inbox.chat_id}/agent`, headers });
    expect((read.json() as { switcheable: boolean }).switcheable).toBe(false);
    const other = await app.inject({
      method: "POST",
      url: "/api/v1/agents",
      headers,
      payload: { name: "Other agent", model: "coordination-test", visibility: "org" },
    });
    const otherId = (other.json() as { agent: { id: string } }).agent.id;
    const moved = await app.inject({
      method: "POST",
      url: `/api/v1/threads/${inbox.chat_id}/agent`,
      headers,
      payload: { agent_id: otherId },
    });
    expect(moved.statusCode).toBe(409);
    const after = await stack.env.db.query<{ agent_id: string }>(
      "SELECT agent_id FROM agent_threads WHERE chat_id = $1",
      [inbox.chat_id],
    );
    expect(after.rows[0]!.agent_id).toBe(inbox.agent_id);
  }, 30000);

  it("rejects a stale inbox submission after coordination is disabled", async () => {
    const app = stack.env.app;
    const headers = { authorization: `Bearer ${stack.memberToken}` };
    const created = await app.inject({
      method: "POST",
      url: "/api/v1/agents",
      headers,
      payload: { name: "Stale inbox agent", model: "coordination-test", resources: { assistant: { enabled: true } } },
    });
    expect(created.statusCode, created.body).toBe(200);
    const opened = await app.inject({
      method: "POST",
      url: "/api/v1/assistant",
      headers,
      payload: { agent_id: created.json().agent.id },
    });
    expect(opened.statusCode, opened.body).toBe(200);
    const inbox = opened.json() as { agent_id: string; thread_id: string; chat_id: string };
    await app.inject({
      method: "PATCH",
      url: `/api/v1/agents/${inbox.agent_id}`,
      headers,
      payload: { resources: { assistant: { enabled: false } } },
    });
    try {
      const result = await app.inject({
        method: "POST",
        url: `/api/v1/agents/${inbox.agent_id}/threads/${inbox.thread_id}/turns`,
        headers,
        payload: { message: "Should be rejected" },
      });
      expect(result.statusCode, result.body).toBeGreaterThanOrEqual(400);
      expect(result.body).toContain("disabled");
    } finally {
      await app.inject({
        method: "PATCH",
        url: `/api/v1/agents/${inbox.agent_id}`,
        headers,
        payload: { resources: { assistant: { enabled: true } } },
      });
    }
  });

  it("authorizes Routine mutations against the active attributed Member", async () => {
    const app = stack.env.app;
    const admin = { authorization: `Bearer ${stack.adminToken}` };
    const member = { authorization: `Bearer ${stack.memberToken}` };
    const created = await app.inject({
      method: "POST",
      url: "/api/v1/agents",
      headers: admin,
      payload: {
        name: "Shared Routine operator",
        model: "coordination-test",
        visibility: "org",
        resources: { assistant: { enabled: true } },
      },
    });
    expect(created.statusCode, created.body).toBeLessThan(300);
    const agentId = created.json().agent.id as string;
    const thread = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${agentId}/threads`,
      headers: admin,
      payload: { title: "Routine discussion" },
    });
    const threadPath = `/api/v1/agents/${agentId}/threads/${thread.json().thread.id}`;
    expect(thread.json().thread).toMatchObject({ is_default: false, archived: false, deleted: false });
    expect((await app.inject({ method: "GET", url: threadPath, headers: admin })).json().thread).toMatchObject({
      is_default: false,
    });
    expect(
      (await app.inject({ method: "PATCH", url: threadPath, headers: admin, payload: { title: "Renamed" } })).json()
        .thread,
    ).toMatchObject({ is_default: false, title: "Renamed" });

    const request = async (headers: typeof admin, message: string) => {
      const inbox = await app.inject({
        method: "POST",
        url: "/api/v1/assistant",
        headers,
        payload: { agent_id: agentId },
      });
      expect(inbox.statusCode, inbox.body).toBe(200);
      const event = randomUUID();
      const posted = await app.inject({
        method: "POST",
        url: `/api/v1/agents/${agentId}/threads/${inbox.json().thread_id}/turns`,
        headers,
        payload: { message, user_message_id: event },
      });
      expect(posted.statusCode, posted.body).toBeLessThan(300);
      const input = () =>
        stack.env.db.query<{ id: string }>("SELECT id FROM agent_coordination_inputs WHERE source_event_id=$1", [
          event,
        ]);
      await waitFor(async () => (await input()).rowCount === 1, 10000);
      return (await input()).rows[0]!.id;
    };
    const execute = async (code: string) => {
      const before = stack.mock.requests.length;
      stack.mock.setResponses([{ body: call("codemode", { code }) }, { body: final("Routine action checked") }]);
      await app.platform.coordination.tick();
      await waitFor(() => stack.mock.requests.length >= before + 2, 10000);
      await waitFor(
        async () =>
          (
            await stack.env.db.query(
              "SELECT 1 FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id WHERE t.agent_id=$1 AND t.execution_role='coordinator' AND r.status IN ('queued','running')",
              [agentId],
            )
          ).rowCount === 0,
        10000,
      );
      const request = stack.mock.requests[before + 1]?.body as { messages?: { role: string; content: string }[] };
      return request.messages?.at(-1)?.content ?? "";
    };
    const create = (input_id: string) =>
      `return await tools.create_routine(${JSON.stringify({ input_id, name: "Weekly review", schedule: "0 0 * * 1", prompt: "Review the week" })});`;
    const authorized = await request(admin, "Create a weekly review Routine");
    await execute(create(authorized));
    const routines = await stack.env.db.query<{ id: string; prompt: string }>(
      "SELECT id, prompt FROM agent_routines WHERE agent_id=$1",
      [agentId],
    );
    expect(routines.rows).toHaveLength(1);
    const routine_id = routines.rows[0]!.id;
    const useOnly = await request(member, "Change the weekly review Routine");
    const instructions = { input_id: useOnly, routine_id, prompt: "Different instructions" };
    const attempted = await execute(
      `try { await tools.update_routine(${JSON.stringify(instructions)}); } catch (error) { text(error.message); } return await tools.delete_routine(${JSON.stringify({ input_id: authorized, routine_id })});`,
    );
    expect(attempted.includes("you cannot manage this agent")).toBe(true);
    expect(attempted.includes("Routine changes require an input from the active Turn")).toBe(true);
    expect((await stack.env.db.query("SELECT prompt FROM agent_routines WHERE id=$1", [routine_id])).rows).toEqual([
      { prompt: "Review the week" },
    ]);
  }, 30000);

  it("delivers a shared inbox reply and keeps internal Activity private after purge", async () => {
    const app = stack.env.app;
    const headers = { authorization: `Bearer ${stack.memberToken}` };
    const shared = await app.inject({
      method: "POST",
      url: "/api/v1/agents",
      headers,
      payload: {
        name: "Shared Assistant",
        model: "coordination-test",
        visibility: "org",
        resources: { assistant: { enabled: true } },
      },
    });
    expect(shared.statusCode, shared.body).toBe(200);
    const agentId = shared.json().agent.id as string;
    const opened = await app.inject({
      method: "POST",
      url: "/api/v1/assistant",
      headers,
      payload: { agent_id: agentId },
    });
    expect(opened.statusCode, opened.body).toBe(200);
    const inbox = opened.json() as { chat_id: string; thread_id: string; agent_id: string };
    const index = await app.inject({ method: "GET", url: "/api/v1/threads", headers });
    expect(index.json().chats.find((row: { id: string }) => row.id === inbox.chat_id).shared_agent_inbox).toBe(true);
    stack.mock.setResponses([{ body: final("INTERNAL ONLY") }]);
    const userMessageId = randomUUID();
    const posted = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${inbox.agent_id}/threads/${inbox.thread_id}/turns`,
      headers,
      payload: { message: "Please check the project and only report problems.", user_message_id: userMessageId },
    });
    expect(posted.statusCode, posted.body).toBeLessThan(300);
    await waitFor(
      async () =>
        (
          await stack.env.db.query("SELECT 1 FROM agent_coordination_inputs WHERE agent_id=$1 AND kind='request'", [
            inbox.agent_id,
          ])
        ).rowCount! > 0,
      10000,
    );
    const input = (
      await stack.env.db.query<{ id: string }>(
        "SELECT id FROM agent_coordination_inputs WHERE agent_id=$1 AND kind='request' ORDER BY seq DESC LIMIT 1",
        [inbox.agent_id],
      )
    ).rows[0]!;
    stack.mock.setResponses([
      {
        body: call("codemode", {
          code: `await tools.reply(${JSON.stringify({ input_id: input.id, text: "I’ll check the project and report only problems." })}); return await tools.reply(${JSON.stringify({ input_id: input.id, text: "Duplicate direct reply" })});`,
        }),
      },
      { body: final("INTERNAL ONLY") },
    ]);
    const writeEntry = app.platform.runtime.writeEntry.bind(app.platform.runtime);
    let receiptLost = false;
    const lostReceipt = vi.spyOn(app.platform.runtime, "writeEntry").mockImplementation(async (chatId, entry) => {
      await writeEntry(chatId, entry);
      if (chatId === inbox.chat_id && !receiptLost) {
        receiptLost = true;
        throw new Error("lost reply receipt");
      }
    });
    try {
      await app.platform.coordination.tick();
      await waitFor(async () => {
        await app.platform.coordination.tick();
        return receiptLost;
      }, 20000);
      expect(
        (await stack.env.db.query("SELECT reply_delivered_at FROM agent_coordination_inputs WHERE id=$1", [input.id]))
          .rows[0]?.reply_delivered_at,
      ).toBeNull();
    } finally {
      lostReceipt.mockRestore();
    }
    await stack.env.db.query("UPDATE agent_coordination_inputs SET reply_due_at=now() WHERE id=$1", [input.id]);
    await app.platform.coordination.tick();
    expect(
      (
        await stack.env.db.query(
          "SELECT 1 FROM agent_coordination_inputs WHERE id=$1 AND reply_delivered_at IS NOT NULL AND reply_text IS NULL",
          [input.id],
        )
      ).rowCount,
    ).toBe(1);
    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            "SELECT 1 FROM thread_events WHERE chat_id=$1 AND type='assistant_message' AND payload::text LIKE '%report only problems%'",
            [inbox.chat_id],
          )
        ).rowCount === 1,
      10000,
    );
    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            "SELECT 1 FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id WHERE t.agent_id=$1 AND t.execution_role='coordinator' AND r.status IN ('queued','running')",
            [inbox.agent_id],
          )
        ).rowCount === 0,
      10000,
    );
    const second = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${inbox.agent_id}/threads/${inbox.thread_id}/turns`,
      headers,
      payload: { message: "Please acknowledge this second request separately." },
    });
    expect(second.statusCode, second.body).toBeLessThan(300);
    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            "SELECT 1 FROM agent_coordination_inputs WHERE agent_id=$1 AND kind='request' AND id<>$2",
            [inbox.agent_id, input.id],
          )
        ).rowCount! > 0,
      10000,
    );
    const next = (
      await stack.env.db.query<{ id: string }>(
        "SELECT id FROM agent_coordination_inputs WHERE agent_id=$1 AND kind='request' ORDER BY seq DESC LIMIT 1",
        [inbox.agent_id],
      )
    ).rows[0]!;
    stack.mock.setResponses([
      {
        body: call("codemode", {
          code: `return await tools.reply(${JSON.stringify({ input_id: next.id, text: "Second acknowledgment delivered." })});`,
        }),
      },
      { body: final("INTERNAL ONLY") },
    ]);
    await app.platform.coordination.tick();
    await waitFor(async () => {
      await app.platform.coordination.tick();
      return (
        (
          await stack.env.db.query(
            "SELECT 1 FROM agent_coordination_inputs WHERE id=$1 AND reply_delivered_at IS NOT NULL",
            [next.id],
          )
        ).rowCount === 1
      );
    }, 20000);
    const unanswered = randomUUID();
    stack.mock.setResponses([{ body: final("PRIVATE DRAFT FOR UNANSWERED REQUEST") }]);
    const missed = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${inbox.agent_id}/threads/${inbox.thread_id}/turns`,
      headers,
      payload: { message: "Check the failure path.", user_message_id: unanswered },
    });
    expect(missed.statusCode).toBeLessThan(300);
    await waitFor(async () => {
      await app.platform.coordination.tick();
      return (
        (
          await stack.env.db.query(
            "SELECT 1 FROM agent_coordination_inputs WHERE source_event_id=$1 AND reply_missing AND reply_delivered_at IS NOT NULL",
            [unanswered],
          )
        ).rowCount === 1
      );
    }, 20000);
    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            "SELECT 1 FROM thread_events WHERE chat_id=$1 AND type='assistant_message' AND payload::text LIKE '%send a reply to this request%'",
            [inbox.chat_id],
          )
        ).rowCount === 1,
      10000,
    );
    const rows = await stack.env.db.query<{ payload: unknown }>("SELECT payload FROM thread_events WHERE chat_id=$1", [
      inbox.chat_id,
    ]);
    expect(JSON.stringify(rows.rows)).toContain("report only problems");
    expect(JSON.stringify(rows.rows)).toContain("Second acknowledgment delivered.");
    expect(JSON.stringify(rows.rows)).not.toContain("Duplicate direct reply");
    expect(JSON.stringify(rows.rows)).toContain("I couldn’t send a reply");
    expect(JSON.stringify(rows.rows)).not.toContain("PRIVATE DRAFT FOR UNANSWERED REQUEST");
    expect(JSON.stringify(rows.rows)).not.toContain("INTERNAL ONLY");
    const visibleRequest = await stack.env.db.query(
      "SELECT id FROM thread_events WHERE chat_id=$1 AND type='user_message' AND payload->>'content'=$2",
      [inbox.chat_id, "Please check the project and only report problems."],
    );
    expect(visibleRequest.rows.map((row) => row.id)).toEqual([userMessageId]);
    const coordinator = (
      await stack.env.db.query<{ chat_id: string }>(
        "SELECT chat_id FROM agent_threads WHERE agent_id=$1 AND execution_role='coordinator'",
        [inbox.agent_id],
      )
    ).rows[0]!;
    const forbidden = await app.inject({ method: "GET", url: `/api/v1/chats/${coordinator.chat_id}`, headers });
    expect(forbidden.statusCode).toBe(404);
    const run = (
      await stack.env.db.query<{ id: string; status: string }>(
        `SELECT r.id, r.status FROM agent_runs r
         JOIN agent_threads t ON t.id=r.thread_id
         WHERE t.chat_id=$1 AND r.finished_at IS NOT NULL
         ORDER BY r.finished_at LIMIT 1`,
        [coordinator.chat_id],
      )
    ).rows[0]!;
    const adminHeaders = { authorization: `Bearer ${stack.adminToken}` };
    const traceUrl = `/api/v1/activity/traces/${run.id}`;
    const readAdminTrace = () => app.inject({ method: "GET", url: traceUrl, headers: adminHeaders });
    await waitFor(async () => {
      const response = await readAdminTrace();
      return response.statusCode === 200 && response.json().trace.status === run.status;
    }, 10000);
    const listed = await app.inject({
      method: "GET",
      url: `/api/v1/activity/traces?session=${coordinator.chat_id}`,
      headers,
    });
    expect(listed.statusCode).toBe(200);
    expect(listed.json()).toEqual({ traces: [], total: 0 });
    const detail = await app.inject({ method: "GET", url: traceUrl, headers });
    expect(detail.statusCode).toBe(404);
    const adminList = await app.inject({
      method: "GET",
      url: `/api/v1/activity/traces?session=${coordinator.chat_id}`,
      headers: adminHeaders,
    });
    expect(adminList.statusCode).toBe(200);
    expect(adminList.json().traces).toEqual(
      expect.arrayContaining([expect.objectContaining({ trace_id: run.id, status: run.status })]),
    );
    const adminDetail = await readAdminTrace();
    expect(adminDetail.statusCode).toBe(200);
    expect(adminDetail.json().trace).toMatchObject({ trace_id: run.id, user_id: null });
    expect(adminDetail.json().spans).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ span_type: "llm", session_id: coordinator.chat_id }),
        expect.objectContaining({ span_type: "tool", session_id: coordinator.chat_id, name: "codemode" }),
      ]),
    );
    const memberSpans = await app.inject({
      method: "GET",
      url: `/api/v1/activity/spans?session=${coordinator.chat_id}`,
      headers,
    });
    expect(memberSpans.statusCode).toBe(200);
    expect(memberSpans.json()).toEqual({ spans: [], total: 0 });
    const runsUrl = `/api/v1/runs/${run.id}`;
    const assertPrivate = async () => {
      expect((await app.inject({ method: "GET", url: runsUrl, headers })).statusCode).toBe(404);
      expect((await app.inject({ method: "GET", url: traceUrl, headers })).statusCode).toBe(404);
      const [traces, spans, sessions] = await Promise.all([
        app.inject({ method: "GET", url: `/api/v1/activity/traces?session=${coordinator.chat_id}`, headers }),
        app.inject({ method: "GET", url: `/api/v1/activity/spans?trace=${run.id}`, headers }),
        app.inject({ method: "GET", url: "/api/v1/activity/sessions", headers }),
      ]);
      expect(traces.json()).toEqual({ traces: [], total: 0 });
      expect(spans.json()).toEqual({ spans: [], total: 0 });
      expect(sessions.json().sessions).not.toEqual(
        expect.arrayContaining([expect.objectContaining({ session_id: coordinator.chat_id })]),
      );
      const adminAfter = await readAdminTrace();
      expect(adminAfter.statusCode, adminAfter.body).toBe(200);
      expect(adminAfter.json().spans).toEqual(
        expect.arrayContaining([
          expect.objectContaining({ span_type: "llm", session_id: coordinator.chat_id }),
          expect.objectContaining({ span_type: "tool", session_id: coordinator.chat_id }),
        ]),
      );
    };

    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            `SELECT 1 FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id
         WHERE t.chat_id=$1 AND r.finished_at IS NULL`,
            [coordinator.chat_id],
          )
        ).rowCount === 0,
    );
    await app.platform.trace.idle();
    await stack.env.db.query("DELETE FROM chats WHERE id = $1", [coordinator.chat_id]);
    expect(
      (await stack.env.db.query("SELECT internal, thread_id FROM agent_runs WHERE id = $1", [run.id])).rows,
    ).toEqual([{ internal: true, thread_id: null }]);
    expect((await app.inject({ method: "GET", url: runsUrl, headers: adminHeaders })).statusCode).toBe(200);
    await assertPrivate();
    await stack.env.db.query("UPDATE agents SET status = 'deleting', purge_after = now() WHERE id = $1", [agentId]);
    expect(await app.platform.agents.lifecycle.purgeById(stack.orgId, agentId)).toBe(true);
    await assertPrivate();

    const requests = stack.mock.requests.map((r) => JSON.stringify(r.body)).join("\n");
    expect(requests).toContain("persistent coordinator");
    expect(requests).toContain(input.id);
  }, 30000);

  it("reserves one scoped worker and acknowledgment for an accepted request", async () => {
    const app = stack.env.app;
    const headers = { authorization: `Bearer ${stack.memberToken}` };
    const created = await app.inject({
      method: "POST",
      url: "/api/v1/agents",
      headers,
      payload: {
        name: "Acceptance Assistant",
        model: "coordination-test",
        tools: ["conversation_read"],
        resources: { assistant: { enabled: true } },
      },
    });
    expect(created.statusCode, created.body).toBe(200);
    const agentId = created.json().agent.id as string;
    const opened = await app.inject({
      method: "POST",
      url: "/api/v1/assistant",
      headers,
      payload: { agent_id: agentId },
    });
    expect(opened.statusCode, opened.body).toBe(200);
    const inbox = opened.json() as { chat_id: string; thread_id: string };
    const source = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${agentId}/threads`,
      headers,
      payload: { title: "Related project context" },
    });
    expect(source.statusCode, source.body).toBe(200);
    const relatedThreadId = source.json().thread.id as string;
    const sourceEventId = randomUUID();
    const submitted = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${agentId}/threads/${inbox.thread_id}/turns`,
      headers,
      payload: { message: "Review this project.", user_message_id: sourceEventId },
    });
    expect(submitted.statusCode, submitted.body).toBeLessThan(300);
    let inputId: string | undefined;
    await waitFor(async () => {
      inputId = (
        await stack.env.db.query<{ id: string }>("SELECT id FROM agent_coordination_inputs WHERE source_event_id=$1", [
          sourceEventId,
        ])
      ).rows[0]?.id;
      return inputId !== undefined;
    }, 10000);
    const accepted = {
      input_id: inputId,
      acknowledgment: "I’ll review the project.",
      task: "Read and summarize the project.",
    };
    stack.mock.setResponses([
      {
        body: call("codemode", {
          code: `await tools.accept_work(${JSON.stringify(accepted)}); return await tools.accept_work(${JSON.stringify({ ...accepted, task: "Duplicate scope" })});`,
        }),
      },
      { body: final("Internal acceptance notes.") },
    ]);
    await app.platform.coordination.tick();
    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            `SELECT 1 FROM agent_coordination_inputs i JOIN agent_runs r ON r.id=i.accepted_parent_run_id
       WHERE i.id=$1 AND r.finished_at IS NOT NULL`,
            [inputId],
          )
        ).rowCount === 1,
      10000,
    );
    stack.mock.setResponses([
      {
        body: call("codemode", {
          code: `try { await tools.followed_threads({action:"follow",thread_id:${JSON.stringify(inbox.thread_id)}}); } catch {} await tools.followed_threads({action:"follow",thread_id:${JSON.stringify(relatedThreadId)}}); return await tools.report_work({state:"blocked",summary:"Need project access",question:"Can you grant access?"});`,
        }),
      },
      { body: final("Worker review is blocked.") },
      { body: final("Internal child report.") },
    ]);
    await waitFor(async () => {
      await app.platform.coordination.tick();
      return (
        (
          await stack.env.db.query(
            `SELECT 1 FROM agent_coordination_inputs i JOIN agent_runs r ON r.id=i.launched_run_id
         WHERE i.id=$1 AND i.reply_delivered_at IS NOT NULL AND r.work_report_state='blocked'`,
            [inputId],
          )
        ).rowCount === 1
      );
    }, 20000);
    const acceptance = await stack.env.db.query(
      `SELECT i.accepted_scope,i.launched_run_id,r.id AS work_report_run_id,r.work_report_question
       FROM agent_coordination_inputs i JOIN agent_runs r ON r.id=i.launched_run_id WHERE i.id=$1`,
      [inputId],
    );
    expect(acceptance.rows[0]).toMatchObject({
      accepted_scope: accepted.task,
      work_report_run_id: acceptance.rows[0]?.launched_run_id,
      work_report_question: "Can you grant access?",
    });
    const children = await stack.env.db.query(
      "SELECT r.id FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id WHERE t.source_input_id=$1",
      [inputId],
    );
    expect(children.rows.map((row) => row.id)).toEqual([acceptance.rows[0]?.launched_run_id]);
    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            "SELECT 1 FROM thread_events WHERE chat_id=$1 AND type='assistant_message' AND payload::text LIKE '%review the project%'",
            [inbox.chat_id],
          )
        ).rowCount === 1,
      10000,
    );
    await waitFor(
      () =>
        stack.mock.requests.some(({ body }) => {
          const request = JSON.stringify(body);
          return request.includes("<worker_origin>") && request.includes("Can you grant access?");
        }),
      10000,
    );
    const originalRun = acceptance.rows[0]?.launched_run_id as string;
    await waitFor(
      async () =>
        (await stack.env.db.query("SELECT 1 FROM agent_runs WHERE id=$1 AND finished_at IS NOT NULL", [originalRun]))
          .rowCount === 1,
      10000,
    );
    const retryUrl = `/api/v1/agents/${agentId}/work/${inputId}/retry`;
    const retry = await app.inject({ method: "POST", url: retryUrl, headers });
    expect(retry.statusCode, retry.body).toBe(200);
    const duplicate = await app.inject({ method: "POST", url: retryUrl, headers });
    expect(duplicate.statusCode).toBe(409);
    stack.mock.setResponses([{ body: final("Worker retry completed.") }]);
    await waitFor(async () => {
      await app.platform.coordination.tick();
      return (
        (
          await stack.env.db.query(
            "SELECT 1 FROM agent_coordination_inputs WHERE id=$1 AND launch_attempt=2 AND launched_run_id<>$2",
            [inputId, originalRun],
          )
        ).rowCount === 1
      );
    }, 10000);
    const attempts = await stack.env.db.query(
      `SELECT r.id,r.thread_id,r.work_report_state FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id
       WHERE t.source_input_id=$1 ORDER BY r.created_at,r.id`,
      [inputId],
    );
    expect(attempts.rows).toHaveLength(2);
    expect(new Set(attempts.rows.map((row) => row.thread_id)).size).toBe(1);
    expect(attempts.rows[0]).toMatchObject({ id: originalRun, work_report_state: "blocked" });
    await waitFor(
      () =>
        stack.mock.requests.some(({ body }) => {
          const request = JSON.stringify(body);
          return request.includes("<worker_origin>") && request.includes("Worker retry completed.");
        }),
      10000,
    );
    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            `SELECT 1 FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id
       WHERE t.agent_id=$1 AND r.finished_at IS NULL`,
            [agentId],
          )
        ).rowCount === 0,
      10000,
    );
    const workerThreadId = attempts.rows[0]?.thread_id as string;
    const followed = await stack.env.db.query(
      "SELECT source_thread_id FROM agent_coordination_followed_threads WHERE worker_thread_id=$1",
      [workerThreadId],
    );
    expect(followed.rows).toEqual([{ source_thread_id: relatedThreadId }]);
    const workerChatId = (await stack.env.db.query("SELECT chat_id FROM agent_threads WHERE id=$1", [workerThreadId]))
      .rows[0]?.chat_id as string;
    expect((await recentCoordinationWork(stack.env.db, agentId, randomUUID())).rows).toEqual([]);
    expect(
      stack.mock.requests.some(({ body }) => JSON.stringify(body).includes("Distinguish an unavailable tool")),
    ).toBe(true);
    const attachedMessage = randomUUID();
    const attachment = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${agentId}/threads/${inbox.thread_id}/turns`,
      headers,
      payload: { message: `Continue the analysis in /thread/${workerChatId}`, user_message_id: attachedMessage },
    });
    expect(attachment.statusCode, attachment.body).toBeLessThan(300);
    let attachmentId: string;
    await waitFor(async () => {
      attachmentId = (
        await stack.env.db.query("SELECT id FROM agent_coordination_inputs WHERE source_event_id=$1", [attachedMessage])
      ).rows[0]?.id as string;
      return attachmentId !== undefined;
    }, 10000);
    stack.mock.setResponses([
      {
        body: async () => {
          const messages = stack.mock.requests.at(-1)?.body.messages as { role: string; content?: unknown }[];
          const last = messages?.at(-1);
          const content = JSON.stringify(last?.content);
          if (last?.role === "user" && content?.includes(`<inbox_delivery>Handle request ${attachmentId}.`)) {
            expect(content).not.toContain("<recent_member_work>");
            expect(content).not.toContain("Need project access");
            return call("codemode", {
              code: `
          const work = JSON.stringify(await tools.find_recent_work({input_id:${JSON.stringify(attachmentId)}}));
          if (!work.includes(${JSON.stringify(accepted.task)}) || !work.includes("Need project access") || !work.includes("Can you grant access?")) {
            throw new Error("Recent work did not include the authorized scope and latest report");
          }
          return await tools.attach_work(${JSON.stringify({
            input_id: attachmentId,
            chat_id: workerChatId,
            acknowledgment: "Continuing in the same worker chat.",
          })});`,
            });
          }
          if (
            last?.role === "user" &&
            content?.includes("Follow-up from the Member in the originating Assistant inbox.")
          ) {
            return call("codemode", {
              code: 'await tools.report_work({state:"blocked",summary:"Original scope complete"}); return await tools.hand_back({reason:"Original scope complete"});',
            });
          }
          return final("Routing checked.");
        },
      },
    ]);
    await waitFor(async () => {
      await app.platform.coordination.tick();
      return (
        (
          await stack.env.db.query(
            `SELECT 1 FROM agent_coordination_inputs i JOIN agent_runs r ON r.id=i.launched_run_id
         WHERE i.id=$1 AND i.reply_delivered_at IS NOT NULL AND r.thread_id=$2 AND r.finished_at IS NOT NULL`,
            [attachmentId, workerThreadId],
          )
        ).rowCount === 1
      );
    }, 10000);
    const returned = await stack.env.db.query(
      `SELECT source_thread_id FROM agent_coordination_inputs WHERE source_event_id=$1
       AND kind='request' AND handback_reason='Original scope complete'`,
      [attachmentId!],
    );
    expect(returned.rows).toEqual([{ source_thread_id: inbox.thread_id }]);
    await waitFor(
      async () =>
        (
          await stack.env.db.query(
            `SELECT 1 FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id
       WHERE t.agent_id=$1 AND r.finished_at IS NULL`,
            [agentId],
          )
        ).rowCount === 0,
      10000,
    );
    const attachRetry = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${agentId}/work/${attachmentId!}/retry`,
      headers,
    });
    expect(attachRetry.statusCode, attachRetry.body).toBe(200);
    stack.mock.setResponses([{ body: final("Attachment retry complete.") }]);
    await waitFor(async () => {
      await app.platform.coordination.tick();
      return (
        (
          await stack.env.db.query(
            `SELECT 1 FROM agent_coordination_inputs i JOIN agent_runs r ON r.id=i.launched_run_id
         WHERE i.id=$1 AND i.launch_attempt=2 AND r.id<>i.id AND r.thread_id=$2 AND r.finished_at IS NOT NULL`,
            [attachmentId, workerThreadId],
          )
        ).rowCount === 1
      );
    }, 10000);
    const followup = randomUUID();
    stack.mock.setResponses([
      {
        body: async () => {
          const messages = stack.mock.requests.at(-1)?.body.messages as { role: string; content?: unknown }[];
          const last = messages?.at(-1);
          return last?.role === "user" && JSON.stringify(last.content).includes("Look into a different project.")
            ? call("codemode", {
                code: 'await tools.report_work({state:"ready",summary:"Completed worker follow-up"}); return await tools.hand_back({reason:"Different project"});',
              })
            : final("I returned this request for routing.");
        },
      },
    ]);
    const posted = await app.inject({
      method: "POST",
      url: `/api/v1/agents/${agentId}/threads/${workerThreadId}/turns`,
      headers,
      payload: { message: "Look into a different project.", user_message_id: followup },
    });
    expect(posted.statusCode, posted.body).toBeLessThan(300);
    let handedBack: string | undefined;
    await waitFor(async () => {
      handedBack = (
        await stack.env.db.query<{ id: string }>(
          `SELECT id FROM agent_coordination_inputs
         WHERE source_event_id=$1 AND source_thread_id=$2 AND kind='request' AND handback_reason='Different project'`,
          [followup, workerThreadId],
        )
      ).rows[0]?.id;
      return handedBack !== undefined;
    }, 10000);
    await waitFor(
      async () =>
        (
          await stack.env.db.query("SELECT 1 FROM agent_runs WHERE thread_id=$1 AND finished_at IS NULL", [
            workerThreadId,
          ])
        ).rowCount === 0,
      10000,
    );
    const followupOutcome = await app.inject({ method: "GET", url: `/api/v1/agents/${agentId}/coordination`, headers });
    expect(followupOutcome.json().outcomes).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ id: handedBack, work_report_summary: "Completed worker follow-up" }),
      ]),
    );
    stack.mock.setResponses([
      {
        body: async () => {
          const messages = stack.mock.requests.at(-1)?.body.messages as { role: string; content?: unknown }[];
          const last = messages?.at(-1);
          return last?.role === "user" && JSON.stringify(last.content).includes(handedBack!)
            ? call("codemode", {
                code: `return await tools.reply(${JSON.stringify({ input_id: handedBack, text: "I can route the other project separately." })});`,
              })
            : final("Internal handback review.");
        },
      },
    ]);
    await waitFor(async () => {
      await app.platform.coordination.tick();
      return (
        (
          await stack.env.db.query(
            "SELECT 1 FROM thread_events WHERE chat_id=$1 AND type='assistant_message' AND payload::text LIKE '%can route the other project%'",
            [workerChatId],
          )
        ).rowCount === 1
      );
    }, 10000);
  }, 45000);

  it("records source admission decisions and launches inferred work only in auto mode", async () => {
    const app = stack.env.app;
    const headers = { authorization: `Bearer ${stack.memberToken}` };
    for (const mode of ["off", "observe", "auto"] as const) {
      const created = await app.inject({
        method: "POST",
        url: "/api/v1/agents",
        headers,
        payload: {
          name: `Source admission ${mode}`,
          model: "coordination-test",
          resources: {
            assistant: {
              enabled: true,
              admission: {
                mode,
                sources: ["project"],
                rules: { review: "Review project status without external side effects." },
              },
            },
          },
        },
      });
      expect(created.statusCode, created.body).toBe(200);
      const agentId = created.json().agent.id as string;
      const url = `/api/v1/agents/${agentId}/sources/project/events`;
      const payload = { event_id: "event-1", content: "The project status changed." };
      const submitted = await app.inject({ method: "POST", url, headers, payload });
      expect(submitted.statusCode, submitted.body).toBe(200);
      const inputId = submitted.json().input_id as string;
      const duplicate = await app.inject({
        method: "POST",
        url,
        headers,
        payload: { ...payload, content: "Different content" },
      });
      expect(duplicate.json().input_id).toBe(inputId);
      const denied = await app.inject({
        method: "POST",
        url: url.replace("/project/", "/unconfigured/"),
        headers,
        payload,
      });
      expect(denied.statusCode).toBe(403);
      if (mode === "off") {
        expect(submitted.json().decision).toBe("ignored");
        expect((await pendingReflectionInputs(stack.env.db, [agentId])).rows).toEqual([]);
        await app.inject({
          method: "PUT",
          url: `/api/v1/agents/${agentId}/coordination/pause`,
          headers,
          payload: { paused: true },
        });
        expect(
          (
            await stack.env.db.query("SELECT reflection_started_at FROM agent_coordination_state WHERE agent_id=$1", [
              agentId,
            ])
          ).rows[0]?.reflection_started_at,
        ).toBeTruthy();
      } else {
        const args = JSON.stringify({
          input_id: inputId,
          decision: "accept",
          rule: "review",
          reason: "Project status changed",
          task: "Review project status.",
        });
        stack.mock.setResponses([
          {
            body: async () => {
              const messages = stack.mock.requests.at(-1)?.body.messages as { role: string; content?: unknown }[];
              const last = messages?.at(-1);
              return last?.role === "user" && JSON.stringify(last.content).includes(inputId)
                ? call("codemode", {
                    code: `try { await tools.schedule_wake({input_id:${JSON.stringify(inputId)},at:"2099-01-01T00:00:00Z",reason:"Bypass admission"}); } catch {} return await tools.evaluate_event(${args});`,
                  })
                : final("Evaluation finished.");
            },
          },
        ]);
        await waitFor(async () => {
          await app.platform.coordination.tick();
          return (
            (
              await stack.env.db.query("SELECT 1 FROM agent_coordination_inputs WHERE id=$1 AND decision=$2", [
                inputId,
                mode === "observe" ? "would_accept" : "accepted",
              ])
            ).rowCount === 1
          );
        }, 10000);
      }
      if (mode === "auto") {
        await waitFor(async () => {
          await app.platform.coordination.tick();
          return (
            (
              await stack.env.db.query(
                "SELECT 1 FROM agent_coordination_inputs WHERE id=$1 AND launched_run_id IS NOT NULL",
                [inputId],
              )
            ).rowCount === 1
          );
        }, 10000);
      }
      const evidence = await stack.env.db.query(
        `SELECT content,decision,matched_rule,launched_run_id IS NOT NULL AS launched,
           (SELECT count(*)::int FROM agent_coordination_inputs WHERE agent_id=$2 AND kind='wake') AS wakes
         FROM agent_coordination_inputs WHERE id=$1`,
        [inputId, agentId],
      );
      expect(evidence.rows[0]).toEqual({
        content: payload.content,
        decision: { off: "ignored", observe: "would_accept", auto: "accepted" }[mode],
        matched_rule: mode === "off" ? null : "review",
        launched: mode === "auto",
        wakes: 0,
      });
      if (mode === "observe") {
        await waitFor(
          async () =>
            (
              await stack.env.db.query(
                `SELECT 1 FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id
           WHERE t.agent_id=$1 AND r.finished_at IS NULL`,
                [agentId],
              )
            ).rowCount === 0,
          10000,
        );
        const coordinationUrl = `/api/v1/agents/${agentId}/coordination`;
        const paused = await app.inject({
          method: "PUT",
          url: coordinationUrl + "/pause",
          headers,
          payload: { paused: true },
        });
        expect(paused.statusCode).toBe(200);
        const reevaluated = await app.inject({
          method: "POST",
          url: coordinationUrl + `/${inputId}/reevaluate`,
          headers,
        });
        expect(reevaluated.statusCode, reevaluated.body).toBe(200);
        await app.platform.coordination.tick();
        const snapshot = await app.inject({ method: "GET", url: coordinationUrl, headers });
        expect(snapshot.json()).toMatchObject({
          paused: true,
          outcomes: [{ id: inputId, decision: null, delivered_at: null }],
        });
        const resumed = await app.inject({
          method: "PUT",
          url: coordinationUrl + "/pause",
          headers,
          payload: { paused: false },
        });
        expect(resumed.statusCode).toBe(200);
        await waitFor(async () => {
          await app.platform.coordination.tick();
          return (
            (
              await stack.env.db.query(
                "SELECT 1 FROM agent_coordination_inputs WHERE id=$1 AND evaluation_request_id IS NOT NULL AND decision='would_accept'",
                [inputId],
              )
            ).rowCount === 1
          );
        }, 10000);
      }
      await waitFor(
        async () =>
          (
            await stack.env.db.query(
              `SELECT 1 FROM agent_runs r JOIN agent_threads t ON t.id=r.thread_id
         WHERE t.agent_id=$1 AND r.finished_at IS NULL`,
              [agentId],
            )
          ).rowCount === 0,
        10000,
      );
    }
  }, 40000);
});
