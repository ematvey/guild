// @vitest-environment happy-dom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ConversationDetail } from "./agents-api";

const api = vi.hoisted(() => ({
  getConversation: vi.fn(),
  listConversations: vi.fn(),
}));
vi.mock("./agents-api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./agents-api")>()),
  ...api,
}));

import { ConversationPage } from "../../../../controlcenter/src/agents/ActivityPage";
import { applyActivityConversation } from "./agents-store";
import { agentsRoutePath, parseAgentsRoute, type AgentsRoute } from "./agents-route";

const detail: ConversationDetail = {
  conversation: {
    id: "c1",
    title: "Quarterly numbers",
    owner: { id: "u1", email: "ada@example.com", display_name: "Ada Lovelace" },
    agent: { id: "a1", name: "Echo" },
    thread: {
      id: "t1",
      chat_id: "c1",
      type: "subagent",
      parent_thread_id: "t0",
      parent_chat_id: "c0",
      parent_title: "Parent work",
    },
    created_at: "2026-11-01T10:00:00Z",
    last_activity_at: "2026-11-01T10:02:00Z",
    messages: 2,
    runs: 1,
    open_runs: 0,
    failed_runs: 0,
    archived: false,
    deleted: false,
    tokens_in: 100,
    tokens_out: 50,
    cost_usd: 0.01,
    errors: 0,
    calls: 1,
    tool_calls: 0,
  },
  events: [
    {
      id: "e1",
      chat_id: "c1",
      seq: 1,
      created_at: "2026-11-01T09:59:59Z",
      event: { type: "user_message", content: "Summarize the quarter", attachments: [] },
    },
  ],
  items: [],
  has_more: false,
};

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("Activity conversation", () => {
  it("renders the thread with the chat pane and links to the parent conversation", async () => {
    api.getConversation.mockResolvedValue(detail);
    const onNavigate = vi.fn();
    render(<ConversationPage chatId="c1" role="admin" onNavigate={onNavigate} />);

    expect(await screen.findByText("Summarize the quarter")).toBeTruthy();
    expect(screen.getByText("Ada Lovelace · Echo")).toBeTruthy();
    expect(screen.queryByRole("textbox")).toBeNull();
    fireEvent.click(screen.getByText("Parent thread"));
    expect(onNavigate).toHaveBeenCalledWith({ view: "chat", chatId: "c0" });
  });

  it("returns to the originating agent Activity filters after a reload", async () => {
    api.getConversation.mockResolvedValue(detail);
    const route = {
      view: "agent",
      agentId: "a1",
      tab: "activity",
      filters: { period: "30d", background: true, q: "Quarterly numbers", limit: 100 },
    } satisfies AgentsRoute;
    const reloaded = parseAgentsRoute(
      agentsRoutePath({ view: "chat", chatId: "c1", activityReturn: agentsRoutePath(route) }),
    );
    expect(reloaded?.view).toBe("chat");
    if (reloaded?.view !== "chat") throw new Error("Expected a conversation route");

    const onNavigate = vi.fn();
    render(
      <ConversationPage chatId="c1" role="admin" onNavigate={onNavigate} activityReturn={reloaded.activityReturn} />,
    );
    await screen.findByText("Summarize the quarter");
    fireEvent.click(screen.getByRole("button", { name: "Back to Activity" }));
    expect(onNavigate).toHaveBeenCalledWith(route);
  });

  it("keeps socket events over a late HTTP seed", async () => {
    let seed!: (value: ConversationDetail) => void;
    api.getConversation.mockReturnValueOnce(
      new Promise<ConversationDetail>((resolve) => {
        seed = resolve;
      }),
    );
    render(<ConversationPage chatId="c1" role="admin" onNavigate={() => {}} />);
    act(() =>
      applyActivityConversation({
        type: "activity_conversation",
        chat_id: "c1",
        detail: {
          ...detail,
          events: [
            { ...detail.events[0]!, event: { type: "user_message", content: "New socket message", attachments: [] } },
          ],
        },
      }),
    );
    await act(async () => seed(detail));
    expect(screen.getByText("New socket message")).toBeTruthy();
    expect(screen.queryByText("Summarize the quarter")).toBeNull();
  });

  it("clears the selected transcript if access is revoked", async () => {
    api.getConversation.mockResolvedValue(detail);
    render(<ConversationPage chatId="c1" role="admin" onNavigate={() => {}} />);
    await screen.findByText("Summarize the quarter");
    act(() => applyActivityConversation({ type: "activity_conversation", chat_id: "c1", detail: null }));
    await waitFor(() => expect(screen.queryByText("Summarize the quarter")).toBeNull());
    expect(screen.getByText("This conversation is unavailable.")).toBeTruthy();
  });
});
