// Chat write contracts: the URL, the method and the body the server sees.
// These are the calls a UI bug would break silently (a null result, a
// missing project, a lost stop-and-send), so each test asserts the wire.

import { afterEach, describe, expect, it, vi } from "vitest";

function store() {
  const map = new Map<string, string>([["guild_token", "tok"]]);
  return {
    getItem: (k: string) => map.get(k) ?? null,
    setItem: (k: string, v: string) => void map.set(k, v),
    removeItem: (k: string) => void map.delete(k),
  };
}

type Call = { url: string; init: RequestInit };

function setup(response: () => Response | Promise<Response>): Call[] {
  vi.stubGlobal("window", { location: { origin: "http://localhost:18080" } });
  vi.stubGlobal("localStorage", store());
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init: RequestInit = {}) => {
      calls.push({ url, init });
      return response();
    }),
  );
  return calls;
}

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

describe("chat writes", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("creates a thread with the picked project", async () => {
    const calls = setup(() => json({ id: "chat-9" }));
    const { createChat } = await import("./chats");
    expect(await createChat("Hello", "p1")).toBe("chat-9");
    expect(calls[0].url).toBe("/api/v1/threads");
    expect(calls[0].init.method).toBe("POST");
    expect(JSON.parse(String(calls[0].init.body))).toEqual({ title: "Hello", project_id: "p1" });
  });

  it("omits the project when none is picked", async () => {
    const calls = setup(() => json({ id: "chat-9" }));
    const { createChat } = await import("./chats");
    await createChat("Hello", null);
    expect(JSON.parse(String(calls[0].init.body))).toEqual({ title: "Hello" });
  });

  it("passes an explicit or pending profile_id when creating a thread", async () => {
    const calls = setup(() => json({ id: "chat-9" }));
    const { createChat, setPendingThreadProfileId } = await import("./chats");
    await createChat("Hello", null, "prof-explicit");
    expect(JSON.parse(String(calls[0].init.body))).toEqual({ title: "Hello", profile_id: "prof-explicit" });

    setPendingThreadProfileId("prof-pending");
    await createChat("Hello", "p1");
    expect(JSON.parse(String(calls[1].init.body))).toEqual({
      title: "Hello",
      project_id: "p1",
      profile_id: "prof-pending",
    });

    await createChat("Override", null, null);
    expect(JSON.parse(String(calls[2].init.body))).toEqual({ title: "Override" });
    setPendingThreadProfileId(null);
  });

  it("returns null when the create is rejected", async () => {
    setup(() => new Response("no", { status: 400 }));
    const { createChat } = await import("./chats");
    expect(await createChat("Hello")).toBeNull();
  });

  it("stops the running turn of the named chat", async () => {
    const calls = setup(() => new Response(null, { status: 200 }));
    const { stopChat } = await import("./chats");
    expect(await stopChat("c1")).toBe(true);
    expect(calls[0].url).toBe("/api/v1/threads/c1/stop");
    expect(calls[0].init.method).toBe("POST");
  });

  it("reports a refused stop", async () => {
    setup(() => new Response(null, { status: 409 }));
    const { stopChat } = await import("./chats");
    expect(await stopChat("c1")).toBe(false);
  });

  it("promotes a queued message with stop-and-send", async () => {
    const calls = setup(() => json({ status: "stopping_and_sending" }));
    const { stopAndSendQueued } = await import("./chats");
    expect(await stopAndSendQueued("c1", "m1")).toBe("stopping_and_sending");
    expect(calls[0].url).toBe("/api/v1/threads/c1/pending/m1/stop-and-send");
    expect(calls[0].init.method).toBe("POST");
  });

  it("reads a refused stop-and-send from the error envelope's code", async () => {
    const calls = setup(() => json({ error: { code: "not_admitted", message: "not yet admitted" } }, 409));
    const { stopAndSendQueued } = await import("./chats");
    expect(await stopAndSendQueued("c1", "m1")).toBe("pending");
    expect((calls[0].init.headers as Record<string, string>)["x-guild-client-id"]).toBeTruthy();
    expect((calls[0].init.headers as Record<string, string>).authorization).toBe("Bearer tok");
  });

  it("fails a rejected rename with the server's message", async () => {
    setup(() => json({ error: { code: "bad_request", message: "title too long" } }, 400));
    const { updateChat } = await import("./chats");
    const { ApiError } = await import("./request");
    const failure = await updateChat("c1", { title: "x" }).catch((e: unknown) => e);
    expect(failure).toBeInstanceOf(ApiError);
    expect((failure as InstanceType<typeof ApiError>).message).toBe("title too long");
    expect((failure as InstanceType<typeof ApiError>).status).toBe(400);
  });

  it("withdraws a queued message", async () => {
    const calls = setup(() => new Response(null, { status: 200 }));
    const { withdrawQueued } = await import("./chats");
    expect(await withdrawQueued("c1", "m1")).toBe(true);
    expect(calls[0].url).toBe("/api/v1/threads/c1/pending/m1");
    expect(calls[0].init.method).toBe("DELETE");
  });

  it("renames a chat", async () => {
    const calls = setup(() => json({ id: "c1", title: "New" }));
    const { updateChat } = await import("./chats");
    await updateChat("c1", { title: "New" });
    expect(calls[0].url).toBe("/api/v1/threads/c1");
    expect(calls[0].init.method).toBe("PATCH");
    expect(JSON.parse(String(calls[0].init.body))).toEqual({ title: "New" });
  });

  it("accepts a string task_id when compacting a chat", async () => {
    const calls = setup(() => json({ task_id: "task-compact-42", seq: 19 }));
    const { compactChat } = await import("./chats");
    expect(await compactChat("c1")).toEqual({ started: true, seq: 19 });
    expect(calls[0].url).toBe("/api/v1/threads/c1/compact");
    expect(calls[0].init.method).toBe("POST");
  });

  it("accepts a positive safe integer task_id when compacting a chat", async () => {
    setup(() => json({ task_id: 7, seq: 11 }));
    const { compactChat } = await import("./chats");
    expect(await compactChat("c1")).toEqual({ started: true, seq: 11 });
  });

  it("handles synchronous compacted responses with or without task_id", async () => {
    setup(() =>
      json({
        ok: true,
        task_id: "task-compact-9",
        compacted: true,
        status: "compacted",
        seq: 25,
      }),
    );
    const { compactChat } = await import("./chats");
    expect(await compactChat("c1")).toEqual({ started: true, seq: 25, compacted: true });

    setup(() => json({ ok: true, compacted: true, status: "compacted", task_id: null, seq: 26 }));
    expect(await compactChat("c1")).toEqual({ started: true, seq: 26, compacted: true });

    setup(() => json({ ok: true, compacted: true, status: "compacted", seq: 27 }));
    expect(await compactChat("c1")).toEqual({ started: true, seq: 27, compacted: true });
  });

  it("handles noop compaction responses with the server reason", async () => {
    setup(() =>
      json({
        ok: false,
        compacted: false,
        status: "noop",
        reason: "harness did not confirm compaction",
        seq: 30,
      }),
    );
    const { compactChat } = await import("./chats");
    expect(await compactChat("c1")).toEqual({
      started: false,
      confirmedNotNeeded: true,
      reason: "harness did not confirm compaction",
    });

    setup(() => json({ ok: false, compacted: false, reason: "nothing to compact", seq: 31 }));
    expect(await compactChat("c1")).toEqual({
      started: false,
      confirmedNotNeeded: true,
      reason: "nothing to compact",
    });
  });

  it("rejects malformed compaction task_id values", async () => {
    const { compactChat } = await import("./chats");
    const { ApiError } = await import("./request");

    setup(() => json({ task_id: 0 }));
    await expect(compactChat("c1")).rejects.toThrow(ApiError);

    setup(() => json({ task_id: "   " }));
    await expect(compactChat("c1")).rejects.toThrow("Invalid compaction task response");
  });
});
