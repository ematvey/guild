// @vitest-environment happy-dom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ChatSubagentNode } from "../../../lib/api/chats";

vi.mock("../../../lib/session", () => ({
  HAS_SHELL: false,
  HAS_ENGINE: false,
  apiUrl: (path: string) => path,
  serverUrl: () => "http://localhost:18080",
  serverBase: () => "",
  getToken: () => null,
  guildSurfaceHeaders: () => ({}),
  refreshSession: async () => false,
}));

import { SubagentsPanel } from "./SubagentsPanel";

const CHAT_ID = "00000000-0000-4000-8000-000000000101";
const CHILD_ID = "00000000-0000-4000-8000-000000000202";
const SUB_ID = "00000000-0000-4000-8000-000000000303";

let fetchMock: ReturnType<typeof vi.fn>;

function makeNode(over: Partial<ChatSubagentNode> = {}): ChatSubagentNode {
  return {
    thread_id: CHILD_ID,
    chat_id: CHILD_ID,
    parent_thread_id: CHAT_ID,
    agent_name: "Assistant",
    title: "researcher",
    depth: 1,
    status: "running",
    run_id: SUB_ID,
    role: "researcher",
    mode: "async",
    run_status: "running",
    child_chat_id: CHILD_ID,
    prompt: "Inspect build logs",
    created_at: "2026-01-01T00:00:00Z",
    ...over,
  };
}

beforeEach(() => {
  fetchMock = vi.fn();
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("SubagentsPanel", () => {
  it("renders nothing when the thread has no child subagent runs and performs zero HTTP fetches", () => {
    const rootOnly: ChatSubagentNode[] = [
      {
        thread_id: CHAT_ID,
        chat_id: CHAT_ID,
        parent_thread_id: null,
        agent_name: "Assistant",
        title: "Root thread",
        depth: 0,
        status: "running",
      },
    ];
    const { container } = render(<SubagentsPanel chatId={CHAT_ID} nodes={rootOnly} onOpenChat={() => {}} />);
    expect(container.firstChild).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("renders active subagents from pushed WebSocket nodes with transcript link, steer input, and cancel action", async () => {
    const onOpenChat = vi.fn();
    render(<SubagentsPanel chatId={CHAT_ID} nodes={[makeNode()]} onOpenChat={onOpenChat} />);

    expect(screen.getByText("researcher")).toBeTruthy();
    expect(screen.getByText("async")).toBeTruthy();
    expect(screen.getByText("Inspect build logs")).toBeTruthy();
    expect(fetchMock).not.toHaveBeenCalled();

    const transcriptLink = screen.getByRole("link", { name: /Open transcript/i });
    expect(transcriptLink.getAttribute("href")).toBe(`/thread/${CHILD_ID}`);
    fireEvent.click(transcriptLink);
    expect(onOpenChat).toHaveBeenCalledWith(CHILD_ID);

    // Inline steer input
    fireEvent.click(screen.getByRole("button", { name: "Steer" }));
    const steerInput = screen.getByPlaceholderText(/Send guidance to researcher/i);
    fireEvent.change(steerInput, { target: { value: "Focus on linker errors" } });

    fetchMock.mockResolvedValueOnce(Response.json({ steered: true }));
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    await waitFor(() => {
      const steerCall = fetchMock.mock.calls.find(
        ([url, init]) => String(url) === `/api/v1/subagents/${SUB_ID}/steer` && init?.method === "POST",
      );
      expect(steerCall).toBeTruthy();
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("updates live from pushed WebSocket state without any interval polling", async () => {
    vi.useFakeTimers();
    const { rerender } = render(
      <SubagentsPanel
        chatId={CHAT_ID}
        nodes={[
          makeNode({
            role: "verifier",
            mode: "sync",
            prompt: "Run checks",
            status: "running",
            run_status: "running",
          }),
        ]}
        onOpenChat={() => {}}
      />,
    );

    expect(screen.getByText("verifier")).toBeTruthy();
    expect(screen.getByText("1 active · 1 total")).toBeTruthy();

    // Advancing timers must NEVER trigger polling fetches.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15000);
    });
    expect(fetchMock).not.toHaveBeenCalled();

    // Pushed WebSocket update transitions subagent to terminal completed state.
    rerender(
      <SubagentsPanel
        chatId={CHAT_ID}
        nodes={[
          makeNode({
            role: "verifier",
            mode: "sync",
            prompt: "Run checks",
            status: "succeeded",
            run_status: "completed",
            result_summary: "All green",
          }),
        ]}
        onOpenChat={() => {}}
      />,
    );

    expect(screen.getByText("All green")).toBeTruthy();
    expect(screen.getByText("1 total")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Steer" })).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("strips markdown syntax from subagent preview summaries", () => {
    render(
      <SubagentsPanel
        chatId={CHAT_ID}
        nodes={[
          makeNode({
            role: "runner",
            mode: "sync",
            prompt: "Check python version",
            status: "succeeded",
            run_status: "completed",
            result_summary: "**Command:** `python3 --version` **stdout:** ``` Python 3.11.2 ``` **stderr:** *(empty)*",
          }),
        ]}
        onOpenChat={() => {}}
      />,
    );

    expect(screen.getByText("Command: python3 --version stdout: Python 3.11.2 stderr: (empty)")).toBeTruthy();
  });

  it("renders Starting label and Steer / Cancel controls while spawning without polling", async () => {
    vi.useFakeTimers();
    render(
      <SubagentsPanel
        chatId={CHAT_ID}
        nodes={[
          makeNode({
            thread_id: SUB_ID,
            chat_id: CHAT_ID,
            child_chat_id: undefined,
            role: "planner",
            mode: "async",
            prompt: "Draft migration plan",
            status: "queued",
            run_status: "spawning",
          }),
        ]}
        onOpenChat={() => {}}
      />,
    );

    expect(screen.getByText("Starting")).toBeTruthy();
    expect(screen.getByText("1 active · 1 total")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Steer" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Cancel" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: /Open transcript/i })).toBeNull();

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("renders Waiting for approval label and Steer / Cancel controls while waiting_approval without polling", async () => {
    vi.useFakeTimers();
    render(
      <SubagentsPanel
        chatId={CHAT_ID}
        nodes={[
          makeNode({
            role: "deployer",
            mode: "sync",
            prompt: "Run deploy check",
            status: "running",
            run_status: "waiting_approval",
          }),
        ]}
        onOpenChat={() => {}}
      />,
    );

    expect(screen.getByText("Waiting for approval")).toBeTruthy();
    expect(screen.getByText("1 active · 1 total")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Steer" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Cancel" })).toBeTruthy();

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("collapses older completed subagents behind Show all and loads them on demand", async () => {
    const rootWithHidden: ChatSubagentNode = {
      thread_id: CHAT_ID,
      chat_id: CHAT_ID,
      parent_thread_id: null,
      agent_name: "Assistant",
      title: "Root thread",
      depth: 0,
      status: "running",
      total_children: 15,
      hidden_completed_count: 4,
    };
    const recentDone = makeNode({
      run_id: "run-recent",
      role: "recent-worker",
      status: "succeeded",
      run_status: "completed",
      result_summary: "Recent finished",
    });

    render(<SubagentsPanel chatId={CHAT_ID} nodes={[rootWithHidden, recentDone]} onOpenChat={() => {}} />);

    expect(screen.getByText("15 total")).toBeTruthy();
    const expandBtn = screen.getByRole("button", { name: "+ 4 older completed · Show all" });

    fetchMock.mockResolvedValueOnce(
      Response.json({
        subagents: [
          {
            id: "run-older-1",
            org_id: "org-1",
            parent_chat_id: CHAT_ID,
            child_chat_id: "child-older-1",
            role: "archived-researcher",
            mode: "async",
            depth: 1,
            prompt: "Old audit",
            status: "completed",
            result_text: "Archived result",
            created_at: "2025-12-31T00:00:00Z",
          },
        ],
        active_count: 0,
        completed_count: 15,
        total_count: 15,
        hidden_completed_count: 0,
        has_more_completed: false,
      }),
    );

    fireEvent.click(expandBtn);
    await waitFor(() => {
      expect(screen.getByText("archived-researcher")).toBeTruthy();
      expect(screen.getByText("Archived result")).toBeTruthy();
    });
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining(`/api/v1/threads/${CHAT_ID}/subagents?include_all=1`),
      expect.anything(),
    );
  });
});
