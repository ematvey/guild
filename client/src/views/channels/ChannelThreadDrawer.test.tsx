// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, waitFor } from "@testing-library/react";
import type { ChannelMessage, ChannelSummary } from "../../lib/api/channels";
import {
  applyChannelState,
  applyChannelThreadReplies,
  channelsStore,
  resetChannelsStore,
} from "./channels-store";
import { ChannelThreadDrawer } from "./ChannelThreadDrawer";

const mockListChannelMessages = vi.fn();

vi.mock("../../lib/api/channels", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/channels")>("../../lib/api/channels");
  return {
    ...actual,
    listChannelMessages: (...args: unknown[]) => mockListChannelMessages(...args),
    listChannelMembers: vi.fn().mockResolvedValue([]),
  };
});

function makeChannel(id = "ch-1"): ChannelSummary {
  return {
    id,
    name: "general",
    topic: "",
    owner_user_id: "u-1",
    owner_label: "Alice",
    visibility: "org",
    access_level: "owner",
    archived: false,
    last_seq: 10,
    last_message_at: "2026-01-01T19:00:00Z",
    unread_count: 0,
    member_count: 2,
    created_at: "2026-01-01T18:00:00Z",
    updated_at: "2026-01-01T19:00:00Z",
  };
}

function makeMessage(overrides: Partial<ChannelMessage> = {}): ChannelMessage {
  return {
    id: "msg-root",
    channel_id: "ch-1",
    seq: 1,
    author_user_id: "u-1",
    author_label: "Alice",
    author_avatar_url: null,
    body: "Root message",
    created_at: "2026-01-01T18:55:00Z",
    ...overrides,
  };
}

const VIEWER = {
  id: "u-1",
  displayName: "Alice",
  email: "alice@example.com",
  role: "member",
  avatarUrl: null,
};

afterEach(() => {
  cleanup();
  resetChannelsStore();
  mockListChannelMessages.mockReset();
});

describe("channels-store applyChannelState reply cache invalidation", () => {
  it("invalidates loadedRepliesByRoot when channel_state reports higher reply_count than cached", () => {
    applyChannelThreadReplies("msg-root", [], false);
    expect(channelsStore.get().loadedRepliesByRoot["msg-root"]).toBe(true);

    applyChannelState({
      channel: makeChannel("ch-1"),
      messages: [makeMessage({ id: "msg-root", reply_count: 1, last_reply_at: "2026-01-01T19:00:00Z" })],
      has_more: false,
    });

    expect(channelsStore.get().loadedRepliesByRoot["msg-root"]).toBe(false);
  });

  it("keeps loadedRepliesByRoot true when cached replies already satisfy reply_count", () => {
    const reply = makeMessage({
      id: "msg-reply-1",
      seq: 2,
      parent_message_id: "msg-root",
      body: "Already cached reply",
    });
    applyChannelThreadReplies("msg-root", [reply], false);
    expect(channelsStore.get().loadedRepliesByRoot["msg-root"]).toBe(true);

    applyChannelState({
      channel: makeChannel("ch-1"),
      messages: [makeMessage({ id: "msg-root", reply_count: 1, last_reply_at: "2026-01-01T19:00:00Z" })],
      has_more: false,
    });

    expect(channelsStore.get().loadedRepliesByRoot["msg-root"]).toBe(true);
  });
});

describe("ChannelThreadDrawer stale reply refresh", () => {
  it("re-fetches replies when loaded is true with 0 cached replies but rootMessage has reply_count > 0", async () => {
    // Simulate drawer having been opened earlier when reply_count was 0.
    applyChannelThreadReplies("msg-root", [], false);
    expect(channelsStore.get().loadedRepliesByRoot["msg-root"]).toBe(true);

    const serverReply = makeMessage({
      id: "msg-reply-1",
      seq: 2,
      parent_message_id: "msg-root",
      author_user_id: null,
      author_profile_id: "prof-1",
      author_label: "Assistant",
      body: "Here is the reply from the server",
      created_at: "2026-01-01T19:00:00Z",
    });
    mockListChannelMessages.mockResolvedValue({
      messages: [serverReply],
      has_more: false,
      last_seq: 2,
    });

    const rootMessage = makeMessage({
      id: "msg-root",
      reply_count: 1,
      last_reply_at: "2026-01-01T19:00:00Z",
    });

    const { getByText } = render(
      <ChannelThreadDrawer
        channelId="ch-1"
        rootMessageId="msg-root"
        rootMessage={rootMessage}
        viewer={VIEWER}
        onClose={() => {}}
      />,
    );

    await waitFor(() => {
      expect(getByText("Here is the reply from the server")).toBeTruthy();
    });

    expect(mockListChannelMessages).toHaveBeenCalledTimes(1);
    expect(mockListChannelMessages).toHaveBeenCalledWith("ch-1", { parentMessageId: "msg-root" });
  });

  it("does not loop infinitely when server genuinely returns fewer replies than reply_count", async () => {
    applyChannelThreadReplies("msg-root", [], false);
    mockListChannelMessages.mockResolvedValue({
      messages: [],
      has_more: false,
      last_seq: 0,
    });

    const rootMessage = makeMessage({
      id: "msg-root",
      reply_count: 2,
      last_reply_at: "2026-01-01T19:00:00Z",
    });

    const { rerender } = render(
      <ChannelThreadDrawer
        channelId="ch-1"
        rootMessageId="msg-root"
        rootMessage={rootMessage}
        viewer={VIEWER}
        onClose={() => {}}
      />,
    );

    await waitFor(() => {
      expect(mockListChannelMessages).toHaveBeenCalledTimes(1);
    });

    // Re-render with the same reply_count: must not trigger another fetch.
    rerender(
      <ChannelThreadDrawer
        channelId="ch-1"
        rootMessageId="msg-root"
        rootMessage={{ ...rootMessage }}
        viewer={VIEWER}
        onClose={() => {}}
      />,
    );

    // Flush microtasks to verify no extra fetch was scheduled.
    await new Promise((r) => setTimeout(r, 20));
    expect(mockListChannelMessages).toHaveBeenCalledTimes(1);

    // When reply_count genuinely increases to 3, it fetches once more.
    rerender(
      <ChannelThreadDrawer
        channelId="ch-1"
        rootMessageId="msg-root"
        rootMessage={{ ...rootMessage, reply_count: 3 }}
        viewer={VIEWER}
        onClose={() => {}}
      />,
    );

    await waitFor(() => {
      expect(mockListChannelMessages).toHaveBeenCalledTimes(2);
    });
  });

  it("renders msg-<id> & data-msg-seq anchors and highlights #msg-* hashTarget replies", async () => {
    const serverReply = makeMessage({
      id: "msg-reply-9",
      seq: 9,
      parent_message_id: "msg-root",
      body: "Deep-linked reply",
      created_at: "2026-01-01T19:01:00Z",
    });
    applyChannelThreadReplies("msg-root", [serverReply], false);

    const scrollIntoViewMock = vi.fn();
    Element.prototype.scrollIntoView = scrollIntoViewMock;

    const { container } = render(
      <ChannelThreadDrawer
        channelId="ch-1"
        rootMessageId="msg-root"
        rootMessage={makeMessage({ id: "msg-root", seq: 1, reply_count: 1 })}
        viewer={VIEWER}
        hashTarget={{ kind: "msg", value: "msg-reply-9" }}
        onClose={() => {}}
      />,
    );

    const rootEl = container.querySelector("#msg-msg-root");
    const replyEl = container.querySelector("#msg-msg-reply-9");
    expect(rootEl?.getAttribute("data-msg-seq")).toBe("1");
    expect(replyEl?.getAttribute("data-msg-seq")).toBe("9");
    await waitFor(() => {
      expect(replyEl?.className).toContain("bg-blue-500/10");
    });
    expect(scrollIntoViewMock).toHaveBeenCalled();
  });
});
