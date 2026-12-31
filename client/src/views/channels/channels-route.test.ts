import { beforeEach, describe, expect, it } from "vitest";
import { CHANNELS_HOME, channelsRoutePath, parseChannelsRoute } from "./channels-route";
import {
  addOptimisticChannelMessage,
  addOptimisticThreadReply,
  applyChannelList,
  applyChannelMessages,
  applyChannelState,
  applyChannelThreadReplies,
  channelsStore,
  markChannelReadLocal,
  removeOptimisticThreadReply,
  resetChannelsStore,
  settleOptimisticChannelMessage,
  settleOptimisticThreadReply,
} from "./channels-store";
import {
  applyRoutePatch,
  canonicalSurfacePath,
  chatRoutePath,
  isOrgRoute,
  isPersonalSettingsRoute,
  parseChatRoute,
} from "../thread/route";
import { routePath } from "../thread/hooks/use-thread-route";
import { isOrgSection } from "../settings/section-nav";
import {
  applyChannelTasks,
  applyGlobalTasks,
  applyProjectTasks,
  channelTasksStore,
  removeChannelTask,
  resetChannelTasksStore,
  upsertChannelTask,
} from "./channel-tasks-store";
import { routeMessage } from "../../lib/socket-client";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { ChannelMessage, ChannelSummary } from "../../lib/api/channels";

function makeChannel(overrides: Partial<ChannelSummary> = {}): ChannelSummary {
  return {
    id: "ch-1",
    name: "general",
    topic: "Team updates",
    owner_user_id: "u-1",
    owner_label: "Alice",
    visibility: "org",
    access_level: "owner",
    archived: false,
    last_seq: 1,
    last_message_at: "2026-01-01T10:00:00Z",
    unread_count: 0,
    member_count: 3,
    created_at: "2026-01-01T09:00:00Z",
    updated_at: "2026-01-01T10:00:00Z",
    ...overrides,
  };
}

function makeMessage(overrides: Partial<ChannelMessage> = {}): ChannelMessage {
  return {
    id: "m-1",
    channel_id: "ch-1",
    seq: 1,
    author_user_id: "u-1",
    author_label: "Alice",
    author_avatar_url: null,
    body: "Hello channel",
    created_at: "2026-01-01T10:00:00Z",
    ...overrides,
  };
}

function makeTask(overrides: Partial<ChannelTask> = {}): ChannelTask {
  return {
    id: "task-1",
    channel_id: "ch-1",
    project_id: null,
    title: "Draft release notes",
    description: "Summarize shipped features",
    status: "queued",
    assignee_type: null,
    assignee_id: null,
    assignee_label: "",
    claimed_by_type: null,
    claimed_by_id: null,
    claimed_by_label: "",
    claim_version: 0,
    parent_task_id: null,
    blocked_by_task_id: null,
    source_message_id: null,
    chat_id: null,
    position: 0,
    created_by_user_id: "u-1",
    created_by_label: "Alice",
    created_at: "2026-01-01T10:00:00Z",
    updated_at: "2026-01-01T10:00:00Z",
    ...overrides,
  };
}

describe("channels route", () => {
  it("parses and formats /channels, /channels/<id>, /channels/<id>/t/<msg_id>, and /channels/<id>/board[/<task_id>]", () => {
    expect(parseChannelsRoute([])).toEqual(CHANNELS_HOME);
    expect(channelsRoutePath(CHANNELS_HOME)).toBe("/channels");

    expect(parseChannelsRoute(["ch-123"])).toEqual({
      channelId: "ch-123",
      view: "messages",
      threadRootId: null,
      taskId: null,
    });
    expect(channelsRoutePath({ channelId: "ch-123" })).toBe("/channels/ch-123");
    expect(channelsRoutePath({ channelId: "ch-123", view: "messages", threadRootId: null })).toBe(
      "/channels/ch-123",
    );

    expect(parseChannelsRoute(["ch-123", "t", "msg-9"])).toEqual({
      channelId: "ch-123",
      view: "messages",
      threadRootId: "msg-9",
      taskId: null,
    });
    expect(channelsRoutePath({ channelId: "ch-123", threadRootId: "msg-9" })).toBe("/channels/ch-123/t/msg-9");

    expect(parseChannelsRoute(["ch-123", "board"])).toEqual({
      channelId: "ch-123",
      view: "board",
      threadRootId: null,
      taskId: null,
    });
    expect(channelsRoutePath({ channelId: "ch-123", view: "board" })).toBe("/channels/ch-123/board");
    expect(channelsRoutePath({ channelId: "ch-123", view: "board", taskId: null })).toBe(
      "/channels/ch-123/board",
    );

    expect(parseChannelsRoute(["ch-123", "board", "task-7"])).toEqual({
      channelId: "ch-123",
      view: "board",
      threadRootId: null,
      taskId: "task-7",
    });
    expect(channelsRoutePath({ channelId: "ch-123", view: "board", taskId: "task-7" })).toBe(
      "/channels/ch-123/board/task-7",
    );

    expect(channelsRoutePath({ channelId: "a/b", threadRootId: "m/1" })).toBe("/channels/a%2Fb/t/m%2F1");
    expect(channelsRoutePath({ channelId: "a/b", view: "board", taskId: "t/1" })).toBe(
      "/channels/a%2Fb/board/t%2F1",
    );

    expect(parseChannelsRoute(["ch-123", "board", "settings"])).toEqual({
      channelId: "ch-123",
      view: "board",
      threadRootId: null,
      taskId: null,
      settingsOpen: true,
    });
    expect(channelsRoutePath({ channelId: "ch-123", view: "board", settingsOpen: true })).toBe(
      "/channels/ch-123/board/settings",
    );

    expect(parseChannelsRoute(["ch-123", "board", "settings", "in_progress"])).toEqual({
      channelId: "ch-123",
      view: "board",
      threadRootId: null,
      taskId: null,
      settingsOpen: true,
      settingsColumn: "in_progress",
    });
    expect(
      channelsRoutePath({
        channelId: "ch-123",
        view: "board",
        settingsOpen: true,
        settingsColumn: "in_progress",
      }),
    ).toBe("/channels/ch-123/board/settings/in_progress");
  });

  it("integrates with parseChatRoute, applyRoutePatch, chatRoutePath, and routePath", () => {
    const home = parseChatRoute("/channels");
    expect(home.channels).toEqual(CHANNELS_HOME);
    expect(home.chatId).toBeNull();
    expect(routePath(home)).toBe("/channels");

    const open = parseChatRoute("/channels/ch-42");
    expect(open.channels).toEqual({ channelId: "ch-42", view: "messages", threadRootId: null, taskId: null });
    expect(routePath(open)).toBe("/channels/ch-42");
    expect(
      chatRoutePath(null, null, null, null, "chats", null, null, false, null, open.usage, null, null, open.channels),
    ).toBe("/channels/ch-42");

    const thread = parseChatRoute("/channels/ch-42/t/msg-7");
    expect(thread.channels).toEqual({ channelId: "ch-42", view: "messages", threadRootId: "msg-7", taskId: null });
    expect(routePath(thread)).toBe("/channels/ch-42/t/msg-7");
    expect(canonicalSurfacePath(thread, "/channels/ch-42/t/msg-7")).toBeNull();
    expect(canonicalSurfacePath(thread, "/channels/ch-42/t/msg-7/extra")).toBe("/channels/ch-42/t/msg-7");

    const board = parseChatRoute("/channels/ch-42/board");
    expect(board.channels).toEqual({ channelId: "ch-42", view: "board", threadRootId: null, taskId: null });
    expect(routePath(board)).toBe("/channels/ch-42/board");
    expect(canonicalSurfacePath(board, "/channels/ch-42/board")).toBeNull();

    const boardTask = parseChatRoute("/channels/ch-42/board/task-99");
    expect(boardTask.channels).toEqual({
      channelId: "ch-42",
      view: "board",
      threadRootId: null,
      taskId: "task-99",
    });
    expect(routePath(boardTask)).toBe("/channels/ch-42/board/task-99");
    expect(canonicalSurfacePath(boardTask, "/channels/ch-42/board/task-99")).toBeNull();
    expect(canonicalSurfacePath(boardTask, "/channels/ch-42/board/task-99/extra")).toBe(
      "/channels/ch-42/board/task-99",
    );

    // Trailing segments normalize to canonical `/channels/<id>`.
    expect(canonicalSurfacePath(open, "/channels/ch-42/extra")).toBe("/channels/ch-42");
    expect(canonicalSurfacePath(open, "/channels/ch-42")).toBeNull();
  });

  it("supports /attention and /org/executors routes", () => {
    const attn = parseChatRoute("/attention");
    expect(attn.attentionPage).toBe(true);
    expect(attn.chatId).toBeNull();
    expect(routePath(attn)).toBe("/attention");
    expect(isPersonalSettingsRoute(attn)).toBe(false);

    // Navigating from /attention to a channel clears attentionPage.
    const toChannel = applyRoutePatch(attn, { channels: { channelId: "ch-1", threadRootId: null } });
    expect(toChannel.attentionPage).toBeUndefined();
    expect(toChannel.channels).toEqual({ channelId: "ch-1", threadRootId: null });

    // Navigating from a channel to /attention clears channels.
    const backToAttn = applyRoutePatch(toChannel, { attentionPage: true });
    expect(backToAttn.attentionPage).toBe(true);
    expect(backToAttn.channels).toBeUndefined();

    // Team Executors org settings route.
    expect(isOrgSection("executors")).toBe(true);
    const execRoute = parseChatRoute("/org/executors");
    expect(execRoute.tab).toBe("settings");
    expect(execRoute.settingsSection).toBe("executors");
    expect(isOrgRoute(execRoute)).toBe(true);
    expect(routePath(execRoute)).toBe("/org/executors");
  });

  it("replaces other surfaces when opening channels and clears channels when navigating away", () => {
    const thread = parseChatRoute("/thread/c-1");
    const ch = applyRoutePatch(thread, { channels: { channelId: "ch-1", threadRootId: null } });
    expect(ch.channels).toEqual({ channelId: "ch-1", threadRootId: null });
    expect(ch.chatId).toBeNull();
    expect(ch.newChat).toBe(false);

    const backToChat = applyRoutePatch(ch, { chatId: "c-2" });
    expect(backToChat.channels).toBeUndefined();
    expect(backToChat.chatId).toBe("c-2");

    const toSpaces = applyRoutePatch(ch, { spaces: { spaceId: "sp-1" } });
    expect(toSpaces.channels).toBeUndefined();
    expect(toSpaces.spaces).toEqual({ spaceId: "sp-1" });

    const toProjects = applyRoutePatch(ch, { projectsPage: true });
    expect(toProjects.channels).toBeUndefined();
    expect(toProjects.projectsPage).toBe(true);
  });
});

describe("channels store", () => {
  beforeEach(() => {
    resetChannelsStore();
  });

  it("applies channel_list, channel_state, and live channel_messages with deduplication", () => {
    const ch = makeChannel({ id: "ch-1", unread_count: 2, last_seq: 2 });
    applyChannelList([ch]);
    expect(channelsStore.get().channels).toEqual([ch]);

    applyChannelState({
      channel: ch,
      messages: [makeMessage({ id: "m-2", seq: 2, body: "Second" }), makeMessage({ id: "m-1", seq: 1, body: "First" })],
      has_more: true,
    });
    expect(channelsStore.get().messagesByChannel["ch-1"]?.map((m) => m.seq)).toEqual([1, 2]);
    expect(channelsStore.get().hasMoreByChannel["ch-1"]).toBe(true);

    // Duplicate seq/id is deduplicated and new message is appended in order.
    applyChannelMessages({
      channel_id: "ch-1",
      messages: [
        makeMessage({ id: "m-2", seq: 2, body: "Second" }),
        makeMessage({ id: "m-3", seq: 3, body: "Third", created_at: "2026-01-01T10:02:00Z" }),
      ],
    });
    expect(channelsStore.get().messagesByChannel["ch-1"]?.map((m) => m.id)).toEqual(["m-1", "m-2", "m-3"]);
    expect(channelsStore.get().channels?.[0]?.last_seq).toBe(3);

    markChannelReadLocal("ch-1", 3);
    expect(channelsStore.get().channels?.[0]?.unread_count).toBe(0);
  });

  it("supports optimistic send and settles without duplicating a socket echo", () => {
    const ch = makeChannel({ id: "ch-1", last_seq: 1 });
    applyChannelState({
      channel: ch,
      messages: [makeMessage({ id: "m-1", seq: 1 })],
      has_more: false,
    });

    const temp = makeMessage({ id: "client-uuid-1", seq: 0, body: "Optimistic" });
    addOptimisticChannelMessage("ch-1", temp);
    expect(channelsStore.get().messagesByChannel["ch-1"]?.map((m) => m.id)).toEqual(["m-1", "client-uuid-1"]);

    const confirmed = makeMessage({ id: "m-2", seq: 2, body: "Optimistic" });
    // Even if socket echo arrives first, settling removes the temp id and dedupes.
    applyChannelMessages({ channel_id: "ch-1", messages: [confirmed] });
    settleOptimisticChannelMessage("ch-1", "client-uuid-1", confirmed);
    expect(channelsStore.get().messagesByChannel["ch-1"]?.map((m) => m.id)).toEqual(["m-1", "m-2"]);
  });

  it("separates thread replies from top-level messages and updates parent reply_count and last_reply_at", () => {
    const ch = makeChannel({ id: "ch-1", last_seq: 1 });
    applyChannelState({
      channel: ch,
      messages: [makeMessage({ id: "m-1", seq: 1, reply_count: 0, last_reply_at: null })],
      has_more: false,
    });

    // Live reply arrives over WebSocket.
    const r1 = makeMessage({
      id: "r-1",
      seq: 2,
      parent_message_id: "m-1",
      body: "First reply",
      created_at: "2026-01-01T10:05:00Z",
    });
    applyChannelMessages({ channel_id: "ch-1", messages: [r1] });

    const state1 = channelsStore.get();
    expect(state1.messagesByChannel["ch-1"]?.map((m) => m.id)).toEqual(["m-1"]);
    expect(state1.repliesByRoot["m-1"]?.map((m) => m.id)).toEqual(["r-1"]);
    expect(state1.messagesByChannel["ch-1"]?.[0]?.reply_count).toBe(1);
    expect(state1.messagesByChannel["ch-1"]?.[0]?.last_reply_at).toBe("2026-01-01T10:05:00Z");

    // Optimistic thread reply + settle + duplicate socket echo does not double-count.
    const tempReply = makeMessage({
      id: "tmp-r-2",
      seq: 0,
      parent_message_id: "m-1",
      body: "Second reply",
      created_at: "2026-01-01T10:06:00Z",
    });
    addOptimisticThreadReply("m-1", tempReply);
    expect(channelsStore.get().repliesByRoot["m-1"]?.map((m) => m.id)).toEqual(["r-1", "tmp-r-2"]);

    const confirmedReply = makeMessage({
      id: "r-2",
      seq: 3,
      parent_message_id: "m-1",
      body: "Second reply",
      created_at: "2026-01-01T10:06:00Z",
    });
    settleOptimisticThreadReply("ch-1", "m-1", "tmp-r-2", confirmedReply);
    applyChannelMessages({ channel_id: "ch-1", messages: [confirmedReply] });

    const state2 = channelsStore.get();
    expect(state2.repliesByRoot["m-1"]?.map((m) => m.id)).toEqual(["r-1", "r-2"]);
    expect(state2.messagesByChannel["ch-1"]?.[0]?.reply_count).toBe(2);
    expect(state2.messagesByChannel["ch-1"]?.[0]?.last_reply_at).toBe("2026-01-01T10:06:00Z");

    // Failed optimistic reply removal.
    const failedReply = makeMessage({ id: "tmp-r-fail", seq: 0, parent_message_id: "m-1", body: "Fail" });
    addOptimisticThreadReply("m-1", failedReply);
    removeOptimisticThreadReply("m-1", "tmp-r-fail");
    expect(channelsStore.get().repliesByRoot["m-1"]?.map((m) => m.id)).toEqual(["r-1", "r-2"]);

    // REST page hydration marks loaded and merges without duplicates.
    applyChannelThreadReplies("m-1", [r1, confirmedReply], false);
    expect(channelsStore.get().loadedRepliesByRoot["m-1"]).toBe(true);
    expect(channelsStore.get().hasMoreRepliesByRoot["m-1"]).toBe(false);
    expect(channelsStore.get().repliesByRoot["m-1"]?.map((m) => m.id)).toEqual(["r-1", "r-2"]);
  });
});

describe("channel tasks store", () => {
  beforeEach(() => {
    resetChannelTasksStore();
  });

  it("applies channel, project, and global snapshots in normalized byId store, upserts, removes, and resets", () => {
    const t2 = makeTask({ id: "task-2", position: 2, title: "Second" });
    const t1 = makeTask({ id: "task-1", position: 1, title: "First" });
    const p1 = makeTask({ id: "task-p1", channel_id: null, project_id: "proj-1", position: 0, title: "Proj task" });

    applyChannelTasks("ch-1", [t2, t1]);
    expect(channelTasksStore.get().loadedChannels["ch-1"]).toBe(true);
    expect(Object.keys(channelTasksStore.get().byId).sort()).toEqual(["task-1", "task-2"]);

    // Project tasks preserve channel tasks, and channel snapshots preserve standalone & project tasks.
    const s1 = makeTask({ id: "task-s1", channel_id: null, project_id: null, position: 0, title: "Standalone" });
    upsertChannelTask(s1);
    applyProjectTasks("proj-1", [p1]);
    expect(channelTasksStore.get().loadedProjects["proj-1"]).toBe(true);
    expect(channelTasksStore.get().byId["task-p1"]?.project_id).toBe("proj-1");
    expect(channelTasksStore.get().byId["task-1"]).toBeDefined();
    expect(channelTasksStore.get().byId["task-s1"]).toBeDefined();

    // Channel-scoped snapshot replaces only ch-1 tasks and preserves standalone & project tasks.
    applyChannelTasks("ch-1", [t1]);
    expect(channelTasksStore.get().byId["task-1"]).toBeDefined();
    expect(channelTasksStore.get().byId["task-2"]).toBeUndefined();
    expect(channelTasksStore.get().byId["task-p1"]).toBeDefined();
    expect(channelTasksStore.get().byId["task-s1"]).toBeDefined();

    // Upserting a task for an unvisited project does not prematurely mark that project as loaded.
    upsertChannelTask(makeTask({ id: "task-p2", channel_id: null, project_id: "proj-2", title: "Other proj" }));
    expect(channelTasksStore.get().loadedProjects["proj-2"]).toBeUndefined();

    // Upsert updates existing task in place and inserts new tasks.
    upsertChannelTask(makeTask({ id: "task-1", position: 1, title: "First updated", status: "in_progress" }));
    upsertChannelTask(makeTask({ id: "task-3", position: 0, title: "Urgent", status: "blocked" }));
    expect(channelTasksStore.get().byId["task-1"]?.status).toBe("in_progress");
    expect(channelTasksStore.get().byId["task-3"]?.status).toBe("blocked");

    // Remove supports both 2-arg (channelId, taskId) and 1-arg (taskId).
    removeChannelTask("ch-1", "task-3");
    expect(channelTasksStore.get().byId["task-3"]).toBeUndefined();
    removeChannelTask("task-p1");
    expect(channelTasksStore.get().byId["task-p1"]).toBeUndefined();

    // Global snapshot replaces all visible tasks and marks globalLoaded.
    applyGlobalTasks([t1, p1]);
    expect(channelTasksStore.get().globalLoaded).toBe(true);
    expect(Object.keys(channelTasksStore.get().byId).sort()).toEqual(["task-1", "task-p1"]);

    // Reset clears all state.
    resetChannelTasksStore();
    expect(channelTasksStore.get().byId).toEqual({});
    expect(channelTasksStore.get().globalLoaded).toBe(false);
    expect(channelTasksStore.get().loadedChannels).toEqual({});
    expect(channelTasksStore.get().loadedProjects).toEqual({});
  });

  it("routes channel_tasks WebSocket frames through routeMessage", () => {
    const received: Array<{ channel_id: string | null; tasks: ChannelTask[] }> = [];
    const task = makeTask({ id: "task-ws-1", status: "needs_review" });

    routeMessage(
      { type: "channel_tasks", channel_id: "ch-1", tasks: [task] },
      {
        onThreadList: () => {},
        onChatStatus: () => {},
        onFrame: () => {},
        onSync: () => {},
        onChannelTasks: (payload) => {
          received.push(payload);
          if (payload.channel_id == null) applyGlobalTasks(payload.tasks);
          else applyChannelTasks(payload.channel_id, payload.tasks);
        },
      },
    );

    expect(received).toEqual([{ channel_id: "ch-1", tasks: [task] }]);
    expect(channelTasksStore.get().byId["task-ws-1"]).toEqual(task);
  });
});
