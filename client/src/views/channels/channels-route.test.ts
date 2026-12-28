import { beforeEach, describe, expect, it } from "vitest";
import { CHANNELS_HOME, channelsRoutePath, parseChannelsRoute } from "./channels-route";
import {
  addOptimisticChannelMessage,
  applyChannelList,
  applyChannelMessages,
  applyChannelState,
  channelsStore,
  markChannelReadLocal,
  resetChannelsStore,
  settleOptimisticChannelMessage,
} from "./channels-store";
import { applyRoutePatch, canonicalSurfacePath, chatRoutePath, parseChatRoute } from "../thread/route";
import { routePath } from "../thread/hooks/use-thread-route";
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
  it("parses and formats /channels and /channels/<id>", () => {
    expect(parseChannelsRoute([])).toEqual(CHANNELS_HOME);
    expect(channelsRoutePath(CHANNELS_HOME)).toBe("/channels");

    expect(parseChannelsRoute(["ch-123"])).toEqual({ channelId: "ch-123" });
    expect(channelsRoutePath({ channelId: "ch-123" })).toBe("/channels/ch-123");

    expect(channelsRoutePath({ channelId: "a/b" })).toBe("/channels/a%2Fb");
  });

  it("integrates with parseChatRoute, applyRoutePatch, chatRoutePath, and routePath", () => {
    const home = parseChatRoute("/channels");
    expect(home.channels).toEqual(CHANNELS_HOME);
    expect(home.chatId).toBeNull();
    expect(routePath(home)).toBe("/channels");

    const open = parseChatRoute("/channels/ch-42");
    expect(open.channels).toEqual({ channelId: "ch-42" });
    expect(routePath(open)).toBe("/channels/ch-42");
    expect(
      chatRoutePath(null, null, null, null, "chats", null, null, false, null, open.usage, null, null, open.channels),
    ).toBe("/channels/ch-42");

    // Trailing segments normalize to canonical `/channels/<id>`.
    expect(canonicalSurfacePath(open, "/channels/ch-42/extra")).toBe("/channels/ch-42");
    expect(canonicalSurfacePath(open, "/channels/ch-42")).toBeNull();
  });

  it("replaces other surfaces when opening channels and clears channels when navigating away", () => {
    const thread = parseChatRoute("/thread/c-1");
    const ch = applyRoutePatch(thread, { channels: { channelId: "ch-1" } });
    expect(ch.channels).toEqual({ channelId: "ch-1" });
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
});
