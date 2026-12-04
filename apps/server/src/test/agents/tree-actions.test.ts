import { randomUUID } from "node:crypto";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import type { UserRow } from "../../platform/store/identity.js";
import { AgentStore } from "../../agents/store.js";
import { ChatStore } from "../../platform/store/chats.js";
import { cancelThread, closeThread } from "../../agents/tree.js";
import type { AgentRun } from "../../agents/types.js";
import { createAgentsTestEnv } from "./harness.js";
import type { HubTestEnv } from "../support/hub-env.js";

const env: HubTestEnv | null = await createAgentsTestEnv();
const dbDescribe = env === null ? describe.skip : describe;

async function makeUser(orgId: string, email: string, role = "member"): Promise<UserRow> {
  const res = await env!.db.query(
    `INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
     VALUES ($1, $2, $3, '', $4, 'managed')
     RETURNING id, org_id, email, role, identity_type`,
    [randomUUID(), orgId, email, role],
  );
  return {
    ...(res.rows[0] as Omit<UserRow, "display_name" | "avatar_url" | "onboarded_at">),
    display_name: null,
    avatar_url: null,
    onboarded_at: null,
  };
}

function fakeRuntime(canStopChat: () => boolean = () => true) {
  const stopped: string[] = [];
  return {
    stopped,
    runtime: {
      canStopChat,
      stopChat: async (chatId: string) => {
        stopped.push(chatId);
      },
    },
  };
}

dbDescribe("thread tree actions", () => {
  let store: AgentStore;
  let orgId: string;
  let owner: UserRow;
  let parentAgent: Awaited<ReturnType<AgentStore["create"]>>;

  async function makeRun(args: {
    agentId: string;
    threadId: string;
    depth?: number;
    parentRunId?: string | null;
    status?: AgentRun["status"];
  }): Promise<AgentRun> {
    return store.runs.createRun({
      agent_id: args.agentId,
      thread_id: args.threadId,
      depth: args.depth ?? 0,
      parent_run_id: args.parentRunId ?? null,
      trigger: args.parentRunId === undefined || args.parentRunId === null ? "message" : "delegation",
      status: args.status ?? "running",
      started_at: new Date().toISOString(),
    });
  }

  beforeAll(async () => {
    if (env === null) return;
    store = new AgentStore({ pool: env.db, chats: new ChatStore(env.db) });
    orgId = randomUUID();
    await env.db.query("INSERT INTO orgs (id, name) VALUES ($1, 'agents-subagents-org')", [orgId]);
    owner = await makeUser(orgId, "subagents-owner@example.test");
    parentAgent = await store.create(owner, { name: "Parent", model: "GLM-Test", visibility: "org" });
  }, 60_000);

  afterAll(async () => {
    await env?.cleanup();
  });

  it("cancel stops in-flight runs in the subtree and keeps the nodes open", async () => {
    const thread = await store.threads.createThread(parentAgent.id, owner.id, "Cancel");
    const fake = fakeRuntime();
    const context = { pool: env!.db, store, runtime: fake.runtime };
    const child = await store.threads.createChildThread(thread.id, parentAgent.id, owner.id, "Child");
    const childRun = await makeRun({ agentId: parentAgent.id, threadId: child.id });
    const childThread = await store.threads.threadById(child.id);
    const grandchildThread = await store.threads.createChildThread(
      child.id,
      parentAgent.id,
      owner.id,
      "Grandchild",
    );
    const grandchildRun = await makeRun({
      agentId: parentAgent.id,
      threadId: grandchildThread.id,
      depth: 2,
      parentRunId: childRun.id,
    });

    const result = await cancelThread(context, child.id);
    expect(result.cancelled).toBe(2);
    expect((await store.runs.getRun(childRun.id)).status).toBe("cancelled");
    expect((await store.runs.getRun(grandchildRun.id)).status).toBe("cancelled");
    expect((await store.threads.threadById(child.id))?.closed_at).toBeNull();
    expect((await store.threads.threadById(grandchildThread.id))?.closed_at).toBeNull();
    expect(new Set(fake.stopped)).toEqual(new Set([childThread!.chat_id, grandchildThread.chat_id]));
  });

  it("cancel marks a turn it cannot interrupt as cancelled and delivers nothing", async () => {
    const thread = await store.threads.createThread(parentAgent.id, owner.id, "Cancel remote");
    const fake = fakeRuntime(() => false);
    const context = { pool: env!.db, store, runtime: fake.runtime };
    const child = await store.threads.createChildThread(thread.id, parentAgent.id, owner.id, "Child");
    const childRun = await makeRun({ agentId: parentAgent.id, threadId: child.id });

    const result = await cancelThread(context, child.id);
    expect(result.cancelled).toBe(1);
    expect((await store.runs.getRun(childRun.id)).status).toBe("cancelled");
    expect(fake.stopped).toHaveLength(0);
  });

  it("close cancels the subtree and stamps closed_at on every node", async () => {
    const thread = await store.threads.createThread(parentAgent.id, owner.id, "Close");
    const fake = fakeRuntime();
    const context = { pool: env!.db, store, runtime: fake.runtime };
    const child = await store.threads.createChildThread(thread.id, parentAgent.id, owner.id, "Child");
    const childRun = await makeRun({ agentId: parentAgent.id, threadId: child.id });
    const grandchildThread = await store.threads.createChildThread(
      child.id,
      parentAgent.id,
      owner.id,
      "Grandchild",
    );
    await makeRun({
      agentId: parentAgent.id,
      threadId: grandchildThread.id,
      depth: 2,
      parentRunId: childRun.id,
    });

    const result = await closeThread(context, child.id);
    expect(result.closed).toBe(2);
    expect(result.cancelled).toBe(2);
    expect((await store.threads.threadById(child.id))?.closed_at).not.toBeNull();
    expect((await store.threads.threadById(grandchildThread.id))?.closed_at).not.toBeNull();
    expect((await store.runs.getRun(childRun.id)).status).toBe("cancelled");
  });
});
