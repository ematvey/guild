// The chat stores apply pushed lists and rows: a list replaces the rows and
// merges status, a row replaces its entry or joins at its activity position,
// an activity stamp only moves forward, and a reset empties everything.
import { afterEach, describe, expect, it, vi } from "vitest";
import * as chatsApi from "../../lib/api/chats";
import type { ChatSummary } from "../../lib/api/chats";
import { completeDraftInventory } from "../../lib/drafts";
import {
  applyArchivedChatList,
  applyChatList,
  applyChatRow,
  archivedChatsStore,
  bumpChatActivity,
  chatPaginationStore,
  chatsStore,
  chatStatusStore,
  invalidatePagedChatCaches,
  isChatInventoryIncomplete,
  loadMoreArchivedChats,
  loadMoreProjectChats,
  loadMoreRecentChats,
  removeChatRow,
  resetChatStores,
  resetSubagentTrees,
  setAddressedChatId,
  setSubagentTree,
  sidebarRow,
  subagentTreesStore,
  upsertChatRow,
} from "./chat-stores";
import { resetSessionState } from "../../lib/session-reset";

function row(id: string, at: string, extra: Partial<ChatSummary> = {}): ChatSummary {
  return {
    id,
    org_id: "o",
    user_id: "u",
    title: id,
    created_at: at,
    generating: false,
    unread: false,
    working: false,
    blocked: false,
    last_activity_at: at,
    machine_online: false,
    type: "user",
    archived: false,
    deleted: false,
    ...extra,
  } as ChatSummary;
}

afterEach(() => resetChatStores());

describe("chat stores", () => {
  it("a list replaces the rows and merges status, keeping a child chat's entry", () => {
    chatStatusStore.set({ child: { generating: true, working: false, unread: false } });
    applyChatList([row("a", "2026-11-01T00:00:00Z", { unread: true })]);
    expect(chatsStore.get()?.map((c) => c.id)).toEqual(["a"]);
    expect(chatStatusStore.get()).toMatchObject({
      a: { unread: true, generating: false },
      child: { generating: true },
    });
  });

  it("a row replaces its entry, or joins at its recent-activity position", () => {
    const rows = [row("new", "2026-11-03T00:00:00Z"), row("old", "2026-11-01T00:00:00Z")];
    expect(upsertChatRow(rows, row("mid", "2026-11-02T00:00:00Z")).map((c) => c.id)).toEqual(["new", "mid", "old"]);
    expect(upsertChatRow(rows, row("oldest", "2026-10-01T00:00:00Z")).map((c) => c.id)).toEqual([
      "new",
      "old",
      "oldest",
    ]);
    expect(upsertChatRow(rows, row("newest", "2026-11-04T00:00:00Z")).map((c) => c.id)).toEqual([
      "newest",
      "new",
      "old",
    ]);
    expect(upsertChatRow(rows, row("old", "2026-11-01T00:00:00Z", { title: "Renamed" }))[1]!.title).toBe("Renamed");
  });

  it("a row before the first list sets status but makes no list", () => {
    applyChatRow(row("a", "2026-11-01T00:00:00Z", { generating: true }));
    expect(chatsStore.get()).toBeNull();
    expect(chatStatusStore.get().a?.generating).toBe(true);
  });

  it("moves a chat's activity forward only", () => {
    applyChatList([row("a", "2026-11-02T00:00:00Z")]);
    bumpChatActivity("a", "2026-11-01T00:00:00Z");
    expect(chatsStore.get()![0]!.last_activity_at).toBe("2026-11-02T00:00:00Z");
    bumpChatActivity("a", "2026-11-03T00:00:00Z");
    expect(chatsStore.get()![0]!.last_activity_at).toBe("2026-11-03T00:00:00Z");
  });

  it("shows a row's flags from its status entry and subtree", () => {
    const r = row("a", "2026-11-01T00:00:00Z", { unread: true });
    const shown = sidebarRow(
      r,
      { a: { generating: false, working: false, unread: false } },
      {
        a: [
          {
            thread_id: "t",
            chat_id: "c",
            parent_thread_id: null,
            agent_name: "x",
            title: "",
            depth: 1,
            status: "running",
          },
        ],
      },
    );
    expect(shown).toMatchObject({ unread: false, generating: false, working: true });
  });

  it("caches trees per chat, and a reconnect or sign-out drops them", () => {
    setSubagentTree("a", []);
    expect(subagentTreesStore.get()).toEqual({ a: [] });
    resetSubagentTrees();
    expect(subagentTreesStore.get()).toEqual({});
    applyChatList([row("a", "2026-11-01T00:00:00Z")]);
    resetSessionState();
    expect(chatsStore.get()).toBeNull();
    expect(chatStatusStore.get()).toEqual({});
  });

  it("loads older ungrouped, project, and archived pages from the server and keeps them across WS head refreshes", async () => {
    const spy = vi.spyOn(chatsApi, "listChatsPage");
    try {
      const head = [
        row("u-2", "2026-11-05T00:00:00Z"),
        row("u-1", "2026-11-04T00:00:00Z"),
        row("p-2", "2026-11-05T00:00:00Z", { project_id: "proj-1" }),
      ];
      applyChatList(head, { hasMore: true, projectHasMore: ["proj-1"] });
      expect(chatPaginationStore.get().recent.hasMore).toBe(true);
      expect(chatPaginationStore.get().projects["proj-1"]?.hasMore).toBe(true);

      spy.mockResolvedValueOnce({
        chats: [row("u-0", "2026-11-03T00:00:00Z")],
        hasMore: false,
        nextCursor: null,
      });
      await loadMoreRecentChats();
      expect(spy).toHaveBeenCalledWith({
        ungroupedOnly: true,
        limit: 50,
        beforeActivity: "2026-11-04T00:00:00Z",
        beforeId: "u-1",
      });
      expect(chatsStore.get()?.map((c) => c.id)).toContain("u-0");
      expect(chatPaginationStore.get().recent.hasMore).toBe(false);

      // A fresh WS thread_list push (still capped at page 1 with has_more=true) preserves the already-fetched u-0.
      applyChatList(
        [
          row("u-3", "2026-11-06T00:00:00Z"),
          row("u-2", "2026-11-05T00:00:00Z"),
          row("p-2", "2026-11-05T00:00:00Z", { project_id: "proj-1" }),
        ],
        { hasMore: true, projectHasMore: ["proj-1"] },
      );
      const idsAfterPush = chatsStore.get()?.map((c) => c.id) ?? [];
      expect(idsAfterPush).toContain("u-3");
      expect(idsAfterPush).toContain("u-1");
      expect(idsAfterPush).toContain("u-0");
      expect(chatPaginationStore.get().recent.hasMore).toBe(false);

      // Deleting an older paged chat removes it immediately.
      removeChatRow("u-0");
      expect(chatsStore.get()?.map((c) => c.id)).not.toContain("u-0");

      // Per-project pagination loads older project threads.
      spy.mockResolvedValueOnce({
        chats: [row("p-1", "2026-11-02T00:00:00Z", { project_id: "proj-1" })],
        hasMore: false,
        nextCursor: null,
      });
      await loadMoreProjectChats("proj-1");
      expect(spy).toHaveBeenLastCalledWith({
        projectId: "proj-1",
        limit: 20,
        beforeActivity: "2026-11-05T00:00:00Z",
        beforeId: "p-2",
      });
      expect(chatsStore.get()?.map((c) => c.id)).toContain("p-1");
      expect(chatPaginationStore.get().projects["proj-1"]?.hasMore).toBe(false);

      // Archived pagination loads older archived threads.
      applyArchivedChatList([row("a-2", "2026-11-04T00:00:00Z", { archived: true })], { hasMore: true });
      spy.mockResolvedValueOnce({
        chats: [row("a-1", "2026-11-01T00:00:00Z", { archived: true })],
        hasMore: true,
        nextCursor: { before_activity: "2026-11-01T00:00:00Z", before_id: "a-1" },
      });
      await loadMoreArchivedChats();
      expect(archivedChatsStore.get()?.map((c) => c.id)).toContain("a-1");

      // Restoring an older paged archived chat in another session drops it from pagedArchivedRows
      // and archivedChatsStore even while archived_thread_list still reports hasMore=true.
      applyChatList([row("a-1", "2026-11-01T00:00:00Z", { archived: false }), row("u-3", "2026-11-06T00:00:00Z")], {
        hasMore: true,
      });
      expect(chatsStore.get()?.map((c) => c.id)).toContain("a-1");
      expect(archivedChatsStore.get()?.map((c) => c.id)).not.toContain("a-1");

      // A subsequent bounded archived_thread_list push with hasMore=true must not resurrect a-1.
      applyArchivedChatList([row("a-2", "2026-11-04T00:00:00Z", { archived: true })], { hasMore: true });
      expect(archivedChatsStore.get()?.map((c) => c.id)).not.toContain("a-1");

      // Restoring via single chat_row also evicts from archivedChatsStore.
      applyChatRow(row("a-2", "2026-11-04T00:00:00Z", { archived: false }));
      expect(archivedChatsStore.get()?.map((c) => c.id)).not.toContain("a-2");
    } finally {
      spy.mockRestore();
    }
  });

  it("retains an addressed older chat hydrated via chat_row before and across bounded thread_list pushes", () => {
    // chat_row arrives inside the sync bracket BEFORE the initial thread_list push.
    applyChatRow(row("old-deep-link", "2026-09-01T00:00:00Z"));
    applyChatRow(row("old-archived-link", "2026-08-01T00:00:00Z", { archived: true }));

    // Initial bounded head lists omit both older chats because hasMore is true.
    applyChatList([row("head-1", "2026-11-05T00:00:00Z")], { hasMore: true });
    applyArchivedChatList([row("arch-head-1", "2026-11-04T00:00:00Z", { archived: true })], { hasMore: true });

    expect(chatsStore.get()?.map((c) => c.id)).toContain("old-deep-link");
    expect(archivedChatsStore.get()?.map((c) => c.id)).toContain("old-archived-link");
    // Pagination cursor stays anchored to the WS head row, not the deep-linked older chat.
    expect(chatPaginationStore.get().recent.cursor?.before_id).toBe("head-1");
    expect(chatPaginationStore.get().archived.cursor?.before_id).toBe("arch-head-1");

    // Subsequent head refresh keeps the hydrated chat while hasMore remains true.
    applyChatList([row("head-2", "2026-11-06T00:00:00Z"), row("head-1", "2026-11-05T00:00:00Z")], { hasMore: true });
    expect(chatsStore.get()?.map((c) => c.id)).toContain("old-deep-link");

    // Renaming the older chat via chat_row updates its title and survives subsequent bounded head refreshes.
    applyChatRow(row("old-deep-link", "2026-09-01T00:00:00Z", { title: "Renamed Older Chat" }));
    applyChatList([row("head-2", "2026-11-06T00:00:00Z"), row("head-1", "2026-11-05T00:00:00Z")], { hasMore: true });
    expect(chatsStore.get()?.find((c) => c.id === "old-deep-link")?.title).toBe("Renamed Older Chat");

    // Deleting it removes it cleanly.
    removeChatRow("old-deep-link");
    expect(chatsStore.get()?.map((c) => c.id)).not.toContain("old-deep-link");
  });

  it("retains the addressed chat when newer chats push it out of the sidebar head, and cleans up on switch or delete", () => {
    // Chat starts inside the bounded sidebar head while open/addressed.
    applyChatList([row("open-chat", "2026-11-04T00:00:00Z", { title: "Initial" })], { hasMore: true });
    setAddressedChatId("open-chat");

    // While still in head, a fresh head push updates the cached copy instead of deleting it.
    applyChatList([row("open-chat", "2026-11-04T00:00:00Z", { title: "Updated In Head" })], { hasMore: true });
    expect(chatsStore.get()?.find((c) => c.id === "open-chat")?.title).toBe("Updated In Head");

    // Another session creates newer chats, pushing open-chat past the bounded head.
    applyChatList([row("newer-1", "2026-11-06T00:00:00Z"), row("newer-2", "2026-11-05T00:00:00Z")], { hasMore: true });
    expect(chatsStore.get()?.find((c) => c.id === "open-chat")?.title).toBe("Updated In Head");

    // Switching away cleans up the old addressed chat on the next head push.
    setAddressedChatId("newer-1");
    applyChatList([row("newer-1", "2026-11-06T00:00:00Z"), row("newer-2", "2026-11-05T00:00:00Z")], { hasMore: true });
    expect(chatsStore.get()?.map((c) => c.id)).not.toContain("open-chat");

    // Deleting the currently addressed chat via removeChatRow also prevents resurrection.
    removeChatRow("newer-1");
    applyChatList([row("newer-2", "2026-11-05T00:00:00Z")], { hasMore: true });
    expect(chatsStore.get()?.map((c) => c.id)).not.toContain("newer-1");
  });

  it("discards in-flight pagination responses after resetChatStores and clears stale paged caches on reconnect", async () => {
    let resolvePage!: (value: chatsApi.ChatListPage) => void;
    const spy = vi.spyOn(chatsApi, "listChatsPage").mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePage = resolve;
        }),
    );
    try {
      applyChatList([row("head-1", "2026-11-05T00:00:00Z")], { hasMore: true });
      const pending = loadMoreRecentChats();
      // User signs out / switches workspaces before the page response lands.
      resetChatStores();
      resolvePage({
        chats: [row("stale-from-old-session", "2026-10-01T00:00:00Z")],
        hasMore: false,
        nextCursor: null,
      });
      await pending;
      expect(chatsStore.get()).toBeNull();
      expect(chatPaginationStore.get().recent.paged).toBe(false);

      // Reconnect invalidates cached older pages so rows deleted/archived offline disappear.
      applyChatList([row("head-2", "2026-11-06T00:00:00Z")], { hasMore: true });
      spy.mockResolvedValueOnce({
        chats: [row("deleted-offline", "2026-10-01T00:00:00Z")],
        hasMore: true,
        nextCursor: { before_activity: "2026-10-01T00:00:00Z", before_id: "deleted-offline" },
      });
      await loadMoreRecentChats();
      expect(chatsStore.get()?.map((c) => c.id)).toContain("deleted-offline");

      invalidatePagedChatCaches();
      applyChatList([row("head-2", "2026-11-06T00:00:00Z")], { hasMore: true });
      expect(chatsStore.get()?.map((c) => c.id)).not.toContain("deleted-offline");
    } finally {
      spy.mockRestore();
    }
  });

  it("marks failed pagination requests and clears the flag on a user retry", async () => {
    const spy = vi.spyOn(chatsApi, "listChatsPage");
    try {
      applyChatList(
        [row("u-head", "2026-11-05T00:00:00Z"), row("p-head", "2026-11-05T00:00:00Z", { project_id: "proj-1" })],
        {
          hasMore: true,
          projectHasMore: ["proj-1"],
        },
      );
      spy.mockRejectedValueOnce(new Error("offline"));
      await loadMoreRecentChats();
      expect(chatPaginationStore.get().recent.failed).toBe(true);
      expect(chatPaginationStore.get().recent.loading).toBe(false);

      spy.mockRejectedValueOnce(new Error("offline"));
      await loadMoreProjectChats("proj-1");
      expect(chatPaginationStore.get().projects["proj-1"]?.failed).toBe(true);
      expect(chatPaginationStore.get().projects["proj-1"]?.loading).toBe(false);

      spy.mockResolvedValueOnce({
        chats: [row("u-0", "2026-11-03T00:00:00Z")],
        hasMore: false,
        nextCursor: null,
      });
      await loadMoreRecentChats();
      expect(chatPaginationStore.get().recent.failed).toBe(false);
    } finally {
      spy.mockRestore();
    }
  });

  it("preserves authoritative socket deletes and updates received while an HTTP page fetch is in flight", async () => {
    let resolveRecent!: (value: chatsApi.ChatListPage) => void;
    let resolveProject!: (value: chatsApi.ChatListPage) => void;
    let resolveArchived!: (value: chatsApi.ChatListPage) => void;
    const spy = vi
      .spyOn(chatsApi, "listChatsPage")
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveRecent = resolve;
          }),
      )
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveProject = resolve;
          }),
      )
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveArchived = resolve;
          }),
      );

    try {
      applyChatList(
        [row("u-head", "2026-11-05T00:00:00Z"), row("p-head", "2026-11-05T00:00:00Z", { project_id: "proj-1" })],
        { hasMore: true, projectHasMore: ["proj-1"] },
      );
      applyArchivedChatList([row("a-head", "2026-11-05T00:00:00Z", { archived: true })], { hasMore: true });

      const recentPending = loadMoreRecentChats();
      const projectPending = loadMoreProjectChats("proj-1");
      const archivedPending = loadMoreArchivedChats();

      // Authoritative socket events arrive while all three HTTP page fetches are in flight:
      // 1. u-del and p-del are deleted.
      removeChatRow("u-del");
      removeChatRow("p-del");
      // 2. u-renamed is renamed, u-archived is archived, p-moved moves to another project.
      applyChatRow(row("u-renamed", "2026-11-01T00:00:00Z", { title: "Fresh Title" }));
      applyChatRow(row("u-archived", "2026-11-01T00:00:00Z", { archived: true }));
      applyChatRow(row("p-moved", "2026-11-01T00:00:00Z", { project_id: "proj-2", title: "Moved" }));
      // 3. a-restored is restored to active.
      applyChatRow(row("a-restored", "2026-11-01T00:00:00Z", { archived: false, title: "Restored" }));

      // Stale HTTP snapshots resolve afterwards.
      resolveRecent({
        chats: [
          row("u-del", "2026-11-01T00:00:00Z"),
          row("u-renamed", "2026-11-01T00:00:00Z", { title: "Stale Title" }),
          row("u-archived", "2026-11-01T00:00:00Z", { archived: false }),
          row("u-ok", "2026-11-01T00:00:00Z"),
        ],
        hasMore: false,
        nextCursor: null,
      });
      resolveProject({
        chats: [
          row("p-del", "2026-11-01T00:00:00Z", { project_id: "proj-1" }),
          row("p-moved", "2026-11-01T00:00:00Z", { project_id: "proj-1", title: "Stale Project" }),
          row("p-ok", "2026-11-01T00:00:00Z", { project_id: "proj-1" }),
        ],
        hasMore: false,
        nextCursor: null,
      });
      resolveArchived({
        chats: [
          row("a-restored", "2026-11-01T00:00:00Z", { archived: true, title: "Stale Archived" }),
          row("a-ok", "2026-11-01T00:00:00Z", { archived: true }),
        ],
        hasMore: false,
        nextCursor: null,
      });

      await Promise.all([recentPending, projectPending, archivedPending]);

      const active = chatsStore.get() ?? [];
      const archived = archivedChatsStore.get() ?? [];

      // Deleted chats are not resurrected.
      expect(active.map((c) => c.id)).not.toContain("u-del");
      expect(active.map((c) => c.id)).not.toContain("p-del");
      // Renamed chat keeps its newer socket title.
      expect(active.find((c) => c.id === "u-renamed")?.title).toBe("Fresh Title");
      // Archived chat is not resurrected in active, and stays in archived.
      expect(active.map((c) => c.id)).not.toContain("u-archived");
      expect(archived.map((c) => c.id)).toContain("u-archived");
      // Moved project chat keeps its newer project_id.
      expect(active.find((c) => c.id === "p-moved")?.project_id).toBe("proj-2");
      // Restored chat is not resurrected in archived, and stays in active.
      expect(archived.map((c) => c.id)).not.toContain("a-restored");
      expect(active.find((c) => c.id === "a-restored")?.title).toBe("Restored");
      // Untouched paged rows merge normally.
      expect(active.map((c) => c.id)).toContain("u-ok");
      expect(active.map((c) => c.id)).toContain("p-ok");
      expect(archived.map((c) => c.id)).toContain("a-ok");
    } finally {
      spy.mockRestore();
    }
  });

  it("keeps chat inventory incomplete across reconnect until both active and archived lists arrive", () => {
    applyChatList([row("active-1", "2026-11-05T00:00:00Z")], { hasMore: true });
    applyArchivedChatList([row("arch-1", "2026-11-04T00:00:00Z", { archived: true })], { hasMore: false });
    expect(isChatInventoryIncomplete(chatPaginationStore.get())).toBe(true);

    // Reconnect invalidates paged caches while keeping stale arrays visible.
    invalidatePagedChatCaches();
    expect(chatsStore.get()?.map((c) => c.id)).toEqual(["active-1"]);
    expect(archivedChatsStore.get()?.map((c) => c.id)).toEqual(["arch-1"]);
    expect(chatPaginationStore.get().awaitingActiveSync).toBe(true);
    expect(chatPaginationStore.get().awaitingArchivedSync).toBe(true);
    expect(isChatInventoryIncomplete(chatPaginationStore.get())).toBe(true);
    expect(
      completeDraftInventory(
        chatsStore.get(),
        archivedChatsStore.get(),
        null,
        isChatInventoryIncomplete(chatPaginationStore.get()),
      ),
    ).toBeNull();

    // Replacement active list arrives first (even with hasMore: false) — still waiting on archived list.
    applyChatList([row("active-2", "2026-11-06T00:00:00Z")], { hasMore: false });
    expect(chatPaginationStore.get().awaitingActiveSync).toBe(false);
    expect(chatPaginationStore.get().awaitingArchivedSync).toBe(true);
    expect(isChatInventoryIncomplete(chatPaginationStore.get())).toBe(true);
    expect(
      completeDraftInventory(
        chatsStore.get(),
        archivedChatsStore.get(),
        null,
        isChatInventoryIncomplete(chatPaginationStore.get()),
      ),
    ).toBeNull();

    // Replacement archived list arrives — inventory is now complete.
    applyArchivedChatList([row("arch-2", "2026-11-05T00:00:00Z", { archived: true })], { hasMore: false });
    expect(chatPaginationStore.get().awaitingActiveSync).toBe(false);
    expect(chatPaginationStore.get().awaitingArchivedSync).toBe(false);
    expect(isChatInventoryIncomplete(chatPaginationStore.get())).toBe(false);
    expect([
      ...completeDraftInventory(
        chatsStore.get(),
        archivedChatsStore.get(),
        null,
        isChatInventoryIncomplete(chatPaginationStore.get()),
      )!,
    ]).toEqual(["active-2", "arch-2"]);

    // Reverse arrival order (archived first, active second) also blocks draft GC until both land.
    invalidatePagedChatCaches();
    applyArchivedChatList([row("arch-3", "2026-11-06T00:00:00Z", { archived: true })], { hasMore: false });
    expect(chatPaginationStore.get().awaitingActiveSync).toBe(true);
    expect(chatPaginationStore.get().awaitingArchivedSync).toBe(false);
    expect(isChatInventoryIncomplete(chatPaginationStore.get())).toBe(true);
    applyChatList([row("active-3", "2026-11-07T00:00:00Z")], { hasMore: true });
    expect(chatPaginationStore.get().awaitingActiveSync).toBe(false);
    expect(isChatInventoryIncomplete(chatPaginationStore.get())).toBe(true);

    // resetChatStores clears both pending sync flags.
    invalidatePagedChatCaches();
    resetChatStores();
    expect(chatPaginationStore.get().awaitingActiveSync).toBe(false);
    expect(chatPaginationStore.get().awaitingArchivedSync).toBe(false);
  });

  it("never adds internal threads to chatsStore, archivedChatsStore, or hydratedChatRows", () => {
    applyChatList([row("personal-1", "2026-11-02T00:00:00Z")], { hasMore: true });
    applyArchivedChatList([row("arch-1", "2026-11-01T00:00:00Z", { archived: true })], { hasMore: true });

    // Pushing an internal active chat_row must not enter chatsStore or hydratedChatRows.
    applyChatRow(row("swarm-lead-1", "2026-11-03T00:00:00Z", { internal: true, title: "research-swarm-2" }));
    expect(chatsStore.get()?.map((c) => c.id)).toEqual(["personal-1"]);
    expect(archivedChatsStore.get()?.map((c) => c.id)).toEqual(["arch-1"]);

    // Pushing an internal archived chat_row must not enter archivedChatsStore either.
    applyChatRow(
      row("swarm-worker-1", "2026-11-03T00:00:00Z", { internal: true, archived: true, title: "fm-implementer-2" }),
    );
    expect(chatsStore.get()?.map((c) => c.id)).toEqual(["personal-1"]);
    expect(archivedChatsStore.get()?.map((c) => c.id)).toEqual(["arch-1"]);

    // Viewing an internal thread via setAddressedChatId must not retain it across list pushes.
    setAddressedChatId("swarm-lead-1");
    applyChatList([row("personal-1", "2026-11-02T00:00:00Z")], { hasMore: true });
    expect(chatsStore.get()?.map((c) => c.id)).toEqual(["personal-1"]);
  });
});
