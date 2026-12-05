// Thread lifecycle and access over the member HTTP API.

import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { afterAll,beforeAll,describe,expect,it } from "vitest";
import { setupGatewayStack,type GatewayStack } from "./support/gateway-stack.js";
import type { PlatformContext } from "../composition.js";

let stack: GatewayStack;
let port: number;

beforeAll(async () => {
  // Pre-allocate the loopback port the harness's selfBaseUrl needs (the
  // runtime calls the app's own /openai/v1 over TCP).
  const probe = createServer();
  await new Promise<void>((resolve) => probe.listen(0, "127.0.0.1", resolve));
  port = (probe.address() as AddressInfo).port;
  await new Promise<void>((resolve, reject) =>
    probe.close((error) => (error === undefined ? resolve() : reject(error))),
  );
  stack = await setupGatewayStack({
    GUILD_SELF_BASE_URL: `http://127.0.0.1:${port}`,
  });
  await stack.env.app.listen({ port, host: "127.0.0.1" });
  await stack.routeModel("GLM-Test-Model");
});

afterAll(async () => {
  await stack.close();
}, 30_000);

const auth = (token: string): Record<string, string> => ({
  authorization: `Bearer ${token}`,
  "content-type": "application/json",
});

/** Waits until `probe` returns true (bridge/compaction writes are async). */

describe("chats CRUD wire", () => {
  it("creates + lists + archives chats in the Rust wire shape", async () => {
    const created = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/chats",
      headers: auth(stack.memberToken),
      payload: { title: "flow chat" },
    });
    expect(created.statusCode).toBe(200);
    const chat = JSON.parse(created.body) as Record<string, unknown>;
    // The one chat row builder: the list row and the single-chat response.
    expect(Object.keys(chat)).toEqual([
      "id",
      "org_id",
      "user_id",
      "title",
      "created_at",
      "generating",
      "unread",
      "working",
      "blocked",
      "last_activity_at",
      "machine_online",
      "type",
      "archived",
      "deleted",
    ]);
    expect(chat.machine_online).toBe(false);
    expect(chat.generating).toBe(false);
    expect(chat.unread).toBe(false);

    const list = await stack.env.app.inject({
      method: "GET",
      url: "/api/v1/chats",
      headers: auth(stack.memberToken),
    });
    expect(list.statusCode).toBe(200);
    const chats = JSON.parse(list.body) as { chats: Record<string, unknown>[] };
    expect(chats.chats.some((c) => c.id === chat.id)).toBe(true);

    const archived = await stack.env.app.inject({
      method: "PATCH",
      url: `/api/v1/chats/${chat.id as string}`,
      headers: auth(stack.memberToken),
      payload: { archived: true },
    });
    expect(archived.statusCode).toBe(200);
    const archiveList = await stack.env.app.inject({
      method: "GET",
      url: "/api/v1/chats?archived=true",
      headers: auth(stack.memberToken),
    });
    const archivedChats = JSON.parse(archiveList.body) as { chats: { id: string }[] };
    expect(archivedChats.chats.some((c) => c.id === chat.id)).toBe(true);
    const activeList = await stack.env.app.inject({
      method: "GET",
      url: "/api/v1/chats",
      headers: auth(stack.memberToken),
    });
    expect((JSON.parse(activeList.body) as { chats: { id: string }[] }).chats.some((c) => c.id === chat.id)).toBe(
      false,
    );
  });

  it("deletes a chat out of every list, independently of archiving", async () => {
    const created = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/chats",
      headers: auth(stack.memberToken),
      payload: { title: "Delete me" },
    });
    const chat = JSON.parse(created.body) as { id: string };

    // Archived and deleted are separate flags: archiving first must not be
    // required, and deletion must not read as "archived".
    await stack.env.app.inject({
      method: "PATCH",
      url: `/api/v1/chats/${chat.id}`,
      headers: auth(stack.memberToken),
      payload: { archived: true },
    });
    const deleted = await stack.env.app.inject({
      method: "DELETE",
      url: `/api/v1/threads/${chat.id}`,
      headers: { authorization: `Bearer ${stack.memberToken}` },
    });
    expect(deleted.statusCode, deleted.body).toBe(200);
    expect(JSON.parse(deleted.body)).toMatchObject({ id: chat.id, archived: true, deleted: true });

    for (const url of ["/api/v1/chats", "/api/v1/chats?archived=true"]) {
      const list = await stack.env.app.inject({ method: "GET", url, headers: auth(stack.memberToken) });
      expect((JSON.parse(list.body) as { chats: { id: string }[] }).chats.some((c) => c.id === chat.id)).toBe(false);
    }

    // A direct link still resolves, and its tree reports the flags.
    const tree = await stack.env.app.inject({
      method: "GET",
      url: `/api/v1/chats/${chat.id}/tree`,
      headers: auth(stack.memberToken),
    });
    expect(tree.statusCode).toBe(200);
    expect(JSON.parse(tree.body)).toMatchObject({ type: "user", archived: true, deleted: true });
  });

  it("orders the sidebar list by recent activity, not creation", async () => {
    const app = stack.env.app.inject;
    const created = async (title: string) =>
      JSON.parse(
        (
          await app({
            method: "POST",
            url: "/api/v1/chats",
            headers: auth(stack.memberToken),
            payload: { title },
          })
        ).body,
      ) as { id: string };
    // B is created after A — creation order alone would keep B on top.
    const a = await created("older chat, live turn");
    const b = await created("newer chat, never used");
    const platform = (stack.env.app as unknown as { platform: PlatformContext }).platform;
    await platform.threads.appendEvent(a.id, { type: "user_message", content: "hello", attachments: [] });

    const list = JSON.parse(
      (await app({ method: "GET", url: "/api/v1/chats", headers: auth(stack.memberToken) })).body,
    ) as { chats: { id: string; created_at: string; last_activity_at: string }[] };
    const rows = list.chats.filter((c) => c.id === a.id || c.id === b.id);
    expect(rows.map((r) => r.id)).toEqual([a.id, b.id]);
    // Every list row carries the activity stamp; the never-used chat falls
    // back to its creation time, the active one to its latest event.
    expect(rows[1]!.last_activity_at).toBe(rows[1]!.created_at);
    expect(Date.parse(rows[0]!.last_activity_at)).toBeGreaterThan(Date.parse(rows[1]!.last_activity_at));
  });

  it("mark-read + approval routes answer in the settled shape", async () => {
    const created = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/chats",
      headers: auth(stack.memberToken),
      payload: {},
    });
    const chat = JSON.parse(created.body) as { id: string };
    const read = await stack.env.app.inject({
      method: "POST",
      url: `/api/v1/chats/${chat.id}/read`,
      headers: auth(stack.memberToken),
      payload: {},
    });
    expect(read.statusCode).toBe(200);

    const approval = await stack.env.app.inject({
      method: "POST",
      url: `/api/v1/gateway/chat/${chat.id}/approvals/call-xyz`,
      headers: auth(stack.memberToken),
      payload: { approved: true },
    });
    expect(approval.statusCode).toBe(200);
    const body = JSON.parse(approval.body) as Record<string, unknown>;
    // Orphaned call → expired journal (M4 forwards live decisions).
    expect(body).toEqual({ ok: true, settled: true, approved: false, reason: expect.any(String), expired: true });

    // The decision event landed in the thread log.
    const thread = await stack.env.app.inject({
      method: "GET",
      url: `/api/v1/chats/${chat.id}/thread`,
      headers: auth(stack.memberToken),
    });
    const events = (JSON.parse(thread.body) as { events: { event: { type: string } }[] }).events;
    expect(events.some((e) => e.event.type === "approval_decision")).toBe(true);
  });

  it("stores tool output containing NUL characters (jsonb has no U+0000)", async () => {
    const created = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/chats",
      headers: auth(stack.memberToken),
      payload: {},
    });
    const chat = JSON.parse(created.body) as { id: string };
    const platform = (stack.env.app as unknown as { platform: PlatformContext }).platform;
    const row = await platform.threads.appendEvent(chat.id, {
      type: "tool_result",
      turn: 1,
      step: 1,
      call_id: "c1",
      name: "read",
      content: "A=1\u0000B=2\u0000",
      is_error: false,
      images: [],
    });
    expect((row.event as { content: string }).content).toBe("A=1\ufffdB=2\ufffd");
  });

  it("read watermark clears unread across id flavors (seq is the order)", async () => {
    // The client-supplied message id doubles as the user_message event id
    // (idempotency contract) and is a random uuid v4 — it sorts ABOVE every
    // uuid v7 event. The unread projection must order by seq, not id, or
    // the read dot never clears (2026-10-04 regression).
    const created = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/chats",
      headers: auth(stack.memberToken),
      payload: {},
    });
    const chat = JSON.parse(created.body) as { id: string };
    const platform = (stack.env.app as unknown as { platform: PlatformContext }).platform;
    await platform.threads.appendEvent(
      chat.id,
      { type: "user_message", content: "client v4 id", attachments: [] },
      "f7ffffff-ffff-4fff-8fff-ffffffffffff", // uuid v4-shaped, sorts high
    );
    await platform.threads.appendEvent(
      chat.id,
      {
        type: "assistant_message",
        turn: 1,
        step: 1,
        blocks: [{ type: "text", text: "turn reply" }],
        usage: { tokens_in: 1, tokens_out: 1 },
        model: "test-model",
      },
      "00000000-0000-7000-8000-000000000001", // uuid v7-shaped, sorts low
    );
    const listRow = async () => {
      const res = await stack.env.app.inject({
        method: "GET",
        url: "/api/v1/chats",
        headers: auth(stack.memberToken),
      });
      const chats = (JSON.parse(res.body) as { chats: { id: string; unread: boolean }[] }).chats;
      return chats.find((c) => c.id === chat.id)!;
    };
    expect((await listRow()).unread).toBe(true);
    const read = await stack.env.app.inject({
      method: "POST",
      url: `/api/v1/chats/${chat.id}/read`,
      headers: auth(stack.memberToken),
      payload: {},
    });
    expect(read.statusCode).toBe(200);
    // The v4 user event out-sorts the v7 marker id — seq ordering must say read.
    expect((await listRow()).unread).toBe(false);
    // A newer turn re-marks the chat unread.
    await platform.threads.appendEvent(chat.id, {
      type: "assistant_message",
      turn: 2,
      step: 2,
      blocks: [{ type: "text", text: "second turn" }],
      usage: { tokens_in: 1, tokens_out: 1 },
      model: "test-model",
    });
    expect((await listRow()).unread).toBe(true);
  });
});

describe("chat access rule", () => {
  const memberChat = async (title = "member chat"): Promise<string> => {
    const created = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/threads",
      headers: auth(stack.memberToken),
      payload: { title },
    });
    expect(created.statusCode).toBe(200);
    return (JSON.parse(created.body) as { id: string }).id;
  };
  const chatRow = async (id: string) =>
    (
      await stack.env.db.query<{
        title: string | null;
        archived: boolean;
        deleted_at: Date | null;
        project_id: string | null;
        approval: unknown;
      }>(
        "SELECT title, archived_at IS NOT NULL AS archived, deleted_at, project_id, approval FROM chats WHERE id = $1",
        [id],
      )
    ).rows[0]!;
  const writes = (chatId: string) => [
    { method: "PATCH" as const, url: `/api/v1/threads/${chatId}`, payload: { title: "renamed", archived: true } },
    { method: "DELETE" as const, url: `/api/v1/threads/${chatId}` },
    { method: "POST" as const, url: `/api/v1/threads/${chatId}/project`, payload: { project_id: null } },
    { method: "POST" as const, url: `/api/v1/threads/${chatId}/approval`, payload: { default: "full_access" } },
    {
      method: "POST" as const,
      url: `/api/v1/threads/${chatId}/turns`,
      payload: { model: "GLM-Test-Model", messages: [{ role: "user", content: "hi" }] },
    },
    { method: "POST" as const, url: `/api/v1/threads/${chatId}/approvals/call-1`, payload: { approved: true } },
    { method: "POST" as const, url: `/api/v1/threads/${chatId}/stop`, payload: {} },
  ];

  const headersFor = (write: { payload?: unknown }, token: string): Record<string, string> =>
    write.payload === undefined ? { authorization: `Bearer ${token}` } : auth(token);

  it("an admin reads a member's chat but cannot write to it", async () => {
    const chatId = await memberChat();
    for (const url of [
      `/api/v1/threads/${chatId}`,
      `/api/v1/threads/${chatId}/approval`,
      `/api/v1/threads/${chatId}/events`,
    ]) {
      const read = await stack.env.app.inject({ method: "GET", url, headers: auth(stack.adminToken) });
      expect(read.statusCode, url).toBe(200);
    }
    const before = await chatRow(chatId);
    for (const write of writes(chatId)) {
      const res = await stack.env.app.inject({ ...write, headers: headersFor(write, stack.adminToken) });
      expect(res.statusCode, `${write.method} ${write.url}: ${res.body}`).toBe(404);
    }
    expect(await chatRow(chatId)).toEqual(before);
    const events = await stack.env.db.query("SELECT 1 FROM thread_events WHERE chat_id = $1", [chatId]);
    expect(events.rowCount).toBe(0);
  });

  it("the owner's write answers the row it changed; a blank or null title clears it", async () => {
    const chatId = await memberChat("named");
    for (const title of ["", null]) {
      await stack.env.db.query("UPDATE chats SET title = 'named' WHERE id = $1", [chatId]);
      const res = await stack.env.app.inject({
        method: "PATCH",
        url: `/api/v1/threads/${chatId}`,
        headers: auth(stack.memberToken),
        payload: { title },
      });
      expect(res.statusCode, res.body).toBe(200);
      const body = JSON.parse(res.body) as { id: string; title?: string | null };
      expect(body.id).toBe(chatId);
      expect(body.title ?? null).toBeNull();
      expect((await chatRow(chatId)).title).toBeNull();
    }
    // An absent title keeps the current one.
    await stack.env.db.query("UPDATE chats SET title = 'kept' WHERE id = $1", [chatId]);
    const archived = await stack.env.app.inject({
      method: "PATCH",
      url: `/api/v1/threads/${chatId}`,
      headers: auth(stack.memberToken),
      payload: { archived: false },
    });
    expect(JSON.parse(archived.body)).toMatchObject({ id: chatId, title: "kept" });
  });

  it("a deleted chat refuses writes; deleting again keeps the first deletion", async () => {
    const chatId = await memberChat("doomed");
    const first = await stack.env.app.inject({
      method: "DELETE",
      url: `/api/v1/threads/${chatId}`,
      headers: headersFor({}, stack.memberToken),
    });
    expect(first.statusCode).toBe(200);
    const stamped = (await chatRow(chatId)).deleted_at;
    expect(stamped).not.toBeNull();

    for (const write of writes(chatId).filter((w) => w.method !== "DELETE")) {
      const res = await stack.env.app.inject({ ...write, headers: headersFor(write, stack.memberToken) });
      expect(res.statusCode, `${write.method} ${write.url}: ${res.body}`).toBe(404);
    }
    const legacyTurn = await stack.env.app.inject({
      method: "POST",
      url: "/api/v1/gateway/chat",
      headers: auth(stack.memberToken),
      payload: { chat_id: chatId, model: "GLM-Test-Model", messages: [{ role: "user", content: "hi" }] },
    });
    expect(legacyTurn.statusCode).toBe(404);
    const commands = await stack.env.db.query("SELECT 1 FROM turn_commands WHERE chat_id = $1", [chatId]);
    expect(commands.rowCount).toBe(0);

    const again = await stack.env.app.inject({
      method: "DELETE",
      url: `/api/v1/threads/${chatId}`,
      headers: headersFor({}, stack.memberToken),
    });
    expect(again.statusCode).toBe(200);
    expect(JSON.parse(again.body)).toMatchObject({ id: chatId, deleted: true });
    expect((await chatRow(chatId)).deleted_at).toEqual(stamped);

    // The transcript stays readable by link.
    const read = await stack.env.app.inject({
      method: "GET",
      url: `/api/v1/threads/${chatId}`,
      headers: auth(stack.memberToken),
    });
    expect(read.statusCode).toBe(200);
  });

  it("a client cannot append thread events: the thread is projected from the conversation", async () => {
    const chatId = await memberChat("no appends");
    for (const url of [`/api/v1/threads/${chatId}/events`, `/api/v1/chats/${chatId}/thread`]) {
      const res = await stack.env.app.inject({
        method: "POST",
        url,
        headers: auth(stack.memberToken),
        payload: { type: "assistant_message", blocks: [{ type: "text", text: "forged" }] },
      });
      expect(res.statusCode, url).toBe(404);
    }
  });

  it("concurrent approval resolves settle the call once", async () => {
    const chatId = await memberChat("racing approvals");
    // A live turn: the decision is journaled for the suspended gate.
    await stack.env.db.query("UPDATE chats SET generating = true WHERE id = $1", [chatId]);
    try {
      const responses = await Promise.all(
        Array.from({ length: 8 }, (_, i) =>
          stack.env.app.inject({
            method: "POST",
            url: `/api/v1/threads/${chatId}/approvals/call-race`,
            headers: auth(stack.memberToken),
            payload: { approved: i % 2 === 0, reason: `click ${i}` },
          }),
        ),
      );
      const bodies = responses.map((r) => {
        expect(r.statusCode, r.body).toBe(200);
        return JSON.parse(r.body) as { settled: boolean; approved?: boolean; reason?: string };
      });
      const decisions = await stack.env.db.query<{ payload: { approved: boolean; reason: string } }>(
        "SELECT payload FROM thread_events WHERE chat_id = $1 AND type = 'approval_decision'",
        [chatId],
      );
      expect(decisions.rowCount).toBe(1);
      const winner = decisions.rows[0]!.payload;
      expect(bodies.filter((b) => !b.settled)).toHaveLength(1);
      for (const echoed of bodies.filter((b) => b.settled)) {
        expect(echoed).toMatchObject({ approved: winner.approved, reason: winner.reason });
      }
    } finally {
      await stack.env.db.query("UPDATE chats SET generating = false WHERE id = $1", [chatId]);
    }
  });
});
