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

describe("channels route", () => {
  it("parses and formats /channels, /channels/<id>, and /channels/<id>/t/<msg_id>", () => {
    expect(parseChannelsRoute([])).toEqual(CHANNELS_HOME);
    expect(channelsRoutePath(CHANNELS_HOME)).toBe("/channels");

    expect(parseChannelsRoute(["ch-123"])).toEqual({ channelId: "ch-123", threadRootId: null });
    expect(channelsRoutePath({ channelId: "ch-123" })).toBe("/channels/ch-123");
    expect(channelsRoutePath({ channelId: "ch-123", threadRootId: null })).toBe("/channels/ch-123");

    expect(parseChannelsRoute(["ch-123", "t", "msg-9"])).toEqual({
      channelId: "ch-123",
      threadRootId: "msg-9",
    });
    expect(channelsRoutePath({ channelId: "ch-123", threadRootId: "msg-9" })).toBe("/channels/ch-123/t/msg-9");

    expect(channelsRoutePath({ channelId: "a/b", threadRootId: "m/1" })).toBe("/channels/a%2Fb/t/m%2F1");
  });

  it("integrates with parseChatRoute, applyRoutePatch, chatRoutePath, and routePath", () => {
    const home = parseChatRoute("/channels");
    expect(home.channels).toEqual(CHANNELS_HOME);
    expect(home.chatId).toBeNull();
    expect(routePath(home)).toBe("/channels");

    const open = parseChatRoute("/channels/ch-42");
    expect(open.channels).toEqual({ channelId: "ch-42", threadRootId: null });
    expect(routePath(open)).toBe("/channels/ch-42");
    expect(
      chatRoutePath(null, null, null, null, "chats", null, null, false, null, open.usage, null, null, open.channels),
    ).toBe("/channels/ch-42");

    const thread = parseChatRoute("/channels/ch-42/t/msg-7");
    expect(thread.channels).toEqual({ channelId: "ch-42", threadRootId: "msg-7" });
    expect(routePath(thread)).toBe("/channels/ch-42/t/msg-7");
    expect(canonicalSurfacePath(thread, "/channels/ch-42/t/msg-7")).toBeNull();
    expect(canonicalSurfacePath(thread, "/channels/ch-42/t/msg-7/extra")).toBe("/channels/ch-42/t/msg-7");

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
