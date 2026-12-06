import { randomUUID } from "node:crypto";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { ThreadStore } from "../platform/store/thread.js";
import { approvalDecisionEvent, approvalRequestEvent, userMessageEvent } from "../platform/domain/thread-events.js";
import { ChatStore } from "../platform/store/chats.js";
import { createAgentsTestEnv } from "./agents/harness.js";

const env = await createAgentsTestEnv();

describe.skipIf(env === null)("chat generating flag", () => {
  let chats: ChatStore;
  let orgId: string;
  let userId: string;

  beforeAll(async () => {
    chats = new ChatStore(env!.db);
    orgId = randomUUID();
    userId = randomUUID();
    await env!.db.query("INSERT INTO orgs (id, name) VALUES ($1, 'generating-org')", [orgId]);
    await env!.db.query(
      `INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
       VALUES ($1, $2, 'generating@example.test', '', 'member', 'managed')`,
      [userId, orgId],
    );
  }, 60_000);

  afterAll(async () => {
    await env?.cleanup();
  });

  it("reserveGenerating lets exactly one of two concurrent arrivals start", async () => {
    const chat = await chats.createChat(orgId, userId, "race", null);
    const priors = await Promise.all([
      chats.reserveGenerating(orgId, chat.id),
      chats.reserveGenerating(orgId, chat.id),
    ]);
    expect(priors.sort()).toEqual([false, true]);
    expect(await chats.isGenerating(orgId, chat.id)).toBe(true);
    // No durable work stands behind the flag: reconciling clears it.
    await chats.reconcileGenerating(orgId, chat.id);
    expect(await chats.isGenerating(orgId, chat.id)).toBe(false);
  });

  it("projects live generation from kagent commands even when imported Pi work is still queued", async () => {
    const chat = await chats.createChat(orgId, userId, "imported thread", null);
    const db = env!.db;
    const commandId = randomUUID();
    await db.query("INSERT INTO chat_conversations(chat_id, conversation_id) VALUES ($1, 902)", [chat.id]);
    await db.query("INSERT INTO submissions(id, conversation_id, status, record) VALUES (903, 902, 'queued', '{}')");
    await db.query(
      `INSERT INTO turn_commands(id, org_id, user_id, chat_id, request, payload, status, invocation_id)
       VALUES ($1, $2, $3, $4, '{}', '{}', 'running', 'sub:903')`,
      [commandId, orgId, userId, chat.id],
    );

    await chats.setGenerating(orgId, chat.id, true);
    await chats.reconcileAllGenerating();
    expect(await chats.isGenerating(orgId, chat.id)).toBe(false);

    await db.query("UPDATE turn_commands SET invocation_id = 'kagent:fixture' WHERE id = $1", [commandId]);
    await chats.reconcileAllGenerating();
    expect(await chats.isGenerating(orgId, chat.id)).toBe(true);

    await db.query("UPDATE turn_commands SET status = 'completed' WHERE id = $1", [commandId]);
    await chats.reconcileGenerating(orgId, chat.id);
    expect(await chats.isGenerating(orgId, chat.id)).toBe(false);
    expect((await db.query("SELECT status FROM submissions WHERE id = 903")).rows[0]?.status).toBe("queued");
  });

  it("shows Blocked only for an unanswered question in the active hosted Turn", async () => {
    const chat = await chats.createChat(orgId, userId, "agent question fixture", null);
    const db = env!.db;
    const threads = new ThreadStore(db);
    const blocked = async () => (await chats.listChats(orgId, userId)).find((row) => row.id === chat.id)?.blocked;
    const start = async () => {
      const command = randomUUID();
      await db.query(
        `INSERT INTO turn_commands(id, org_id, user_id, chat_id, request, payload, status, invocation_id)
         VALUES ($1, $2, $3, $4, '{}', '{}', 'running', 'kagent:question-fixture')`,
        [command, orgId, userId, chat.id],
      );
      await threads.appendEvent(chat.id, userMessageEvent("Start the task"), command);
      await chats.reconcileGenerating(orgId, chat.id);
      return command;
    };
    const ask = async () => {
      const requestId = randomUUID();
      await threads.appendEvent(chat.id, {
        type: "question_request", request_id: requestId,
        questions: [{ question: "Which environment?", choices: ["Test", "Sandbox"], multiple: false }],
      });
      return requestId;
    };

    const command = await start();
    expect(await blocked()).toBe(false);
    const question = await ask();
    expect(await blocked()).toBe(true);
    await threads.appendEvent(chat.id, { type: "question_answer", request_id: question, answers: [["Test"]] });
    expect(await blocked()).toBe(false);
    expect(await chats.isGenerating(orgId, chat.id)).toBe(true);

    await ask();
    expect(await blocked()).toBe(true);
    await db.query("UPDATE turn_commands SET status = 'cancelled', finished_at = now() WHERE id = $1", [command]);
    await chats.reconcileGenerating(orgId, chat.id);
    expect(await blocked()).toBe(false);

    await start();
    expect(await chats.isGenerating(orgId, chat.id)).toBe(true);
    expect(await blocked()).toBe(false);
  });

  it("claims a write approval once for the exact Task, arguments and Project binding", async () => {
    const chat = await chats.createChat(orgId, userId, "write approval fixture", null);
    const db = env!.db;
    const threads = new ThreadStore(db);
    const project = randomUUID();
    const command = randomUUID();
    const task = randomUUID();
    const call = `kagent:${task}:write-fixture`;
    const args = '{"content":"fixture","path":"work.txt"}';
    await db.query("INSERT INTO machines(machine_id, org_id, user_id) VALUES ('write-machine', $1, $2)", [orgId, userId]);
    await db.query(
      "INSERT INTO projects(id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'Fixture', '/fixture', 'write-machine')",
      [project, orgId, userId],
    );
    await db.query("UPDATE chats SET project_id = $1 WHERE id = $2", [project, chat.id]);
    await db.query(
      `INSERT INTO turn_commands(id, org_id, user_id, chat_id, request, payload, status, invocation_id, kagent_task_id)
       VALUES ($1, $2, $3, $4, '{}', $5, 'running', 'kagent:write-fixture', $6)`,
      [command, orgId, userId, chat.id, { machine_binding: [project, "write-machine", "/fixture"] }, task],
    );
    await threads.appendEvent(chat.id, approvalRequestEvent(call, "project_write_text", args));
    expect(await threads.claimKagentDispatch(chat.id, task, "project_write_text", args)).toBe(false);

    await threads.appendEvent(chat.id, approvalDecisionEvent(call, true));
    expect(await threads.claimKagentDispatch(chat.id, randomUUID(), "project_write_text", args)).toBe(false);
    expect(await threads.claimKagentDispatch(chat.id, task, "project_write_text", args.replace("fixture", "changed"))).toBe(false);
    await db.query("UPDATE projects SET folder = '/other' WHERE id = $1", [project]);
    expect(await threads.claimKagentDispatch(chat.id, task, "project_write_text", args)).toBe(false);
    await db.query("UPDATE projects SET folder = '/fixture' WHERE id = $1", [project]);
    expect(await threads.claimKagentDispatch(chat.id, task, "project_execute", args)).toBe(false);
    const claims = await Promise.all([
      threads.claimKagentDispatch(chat.id, task, "project_write_text", args),
      threads.claimKagentDispatch(chat.id, task, "project_write_text", args),
    ]);
    expect(claims.sort()).toEqual([false, true]);
    expect(await threads.claimKagentDispatch(chat.id, task, "project_write_text", args)).toBe(false);
  });
  it("claims a personal connector approval only once without a Project", async () => {
    const chat = await chats.createChat(orgId, userId, "connector approval fixture", null);
    const db = env!.db;
    const threads = new ThreadStore(db);
    const task = randomUUID();
    const call = `kagent:${task}:connector-fixture`;
    const args = '{"args":{"value":1},"connection":"fixture","connection_ref":"version","tool":"sample"}';
    await db.query(
      `INSERT INTO turn_commands(id, org_id, user_id, chat_id, request, payload, status, invocation_id, kagent_task_id)
       VALUES ($1, $2, $3, $4, '{}', '{}', 'running', 'kagent:connector-fixture', $5)`,
      [randomUUID(), orgId, userId, chat.id, task],
    );
    await threads.appendEvent(chat.id, approvalRequestEvent(call, "personal_mcp_call", args));
    expect(await threads.claimKagentDispatch(chat.id, task, "personal_mcp_call", args)).toBe(false);
    await threads.appendEvent(chat.id, approvalDecisionEvent(call, true));
    expect(await threads.claimKagentDispatch(chat.id, task, "personal_mcp_call", args.replace('"value":1', '"value":2'))).toBe(false);
    expect(await threads.claimKagentDispatch(chat.id, randomUUID(), "personal_mcp_call", args)).toBe(false);
    expect(await Promise.all([
      threads.claimKagentDispatch(chat.id, task, "personal_mcp_call", args),
      threads.claimKagentDispatch(chat.id, task, "personal_mcp_call", args),
    ]).then((claims) => claims.sort())).toEqual([false, true]);

    const nativeCall = `kagent:${task}:native-fixture`;
    const nativeArgs = '{"value":1}';
    await threads.appendEvent(chat.id, approvalRequestEvent(nativeCall, "fixture_search", nativeArgs));
    await threads.appendEvent(chat.id, approvalDecisionEvent(nativeCall, true));
    expect(await threads.claimKagentDispatch(chat.id, task, "org_mcp_call", nativeArgs, "other_search")).toBe(false);
    expect(await threads.claimKagentDispatch(chat.id, task, "org_mcp_call", '{"value":2}', "fixture_search")).toBe(false);
    expect(await Promise.all([
      threads.claimKagentDispatch(chat.id, task, "org_mcp_call", nativeArgs, "fixture_search"),
      threads.claimKagentDispatch(chat.id, task, "org_mcp_call", nativeArgs, "fixture_search"),
    ]).then((claims) => claims.sort())).toEqual([false, true]);
  });

});
