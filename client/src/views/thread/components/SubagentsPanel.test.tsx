// @vitest-environment happy-dom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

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
  it("renders nothing when the thread has no subagents", async () => {
    fetchMock.mockResolvedValueOnce(Response.json({ subagents: [] }));
    const { container } = render(<SubagentsPanel chatId={CHAT_ID} onOpenChat={() => {}} />);
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(container.firstChild).toBeNull();
  });

  it("renders active subagents with transcript link, steer input, and cancel action", async () => {
    fetchMock.mockResolvedValueOnce(
      Response.json({
        subagents: [
          {
            id: SUB_ID,
            org_id: "00000000-0000-4000-8000-000000000001",
            parent_chat_id: CHAT_ID,
            child_chat_id: CHILD_ID,
            role: "researcher",
            prompt: "Inspect build logs",
            mode: "async",
            depth: 1,
            status: "running",
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:00:00Z",
          },
        ],
      }),
    );

    const onOpenChat = vi.fn();
    render(<SubagentsPanel chatId={CHAT_ID} onOpenChat={onOpenChat} />);

    expect(await screen.findByText("researcher")).toBeTruthy();
    expect(screen.getByText("async")).toBeTruthy();
    expect(screen.getByText("Inspect build logs")).toBeTruthy();

    const transcriptLink = screen.getByRole("link", { name: /Open transcript/i });
    expect(transcriptLink.getAttribute("href")).toBe(`/thread/${CHILD_ID}`);
    fireEvent.click(transcriptLink);
    expect(onOpenChat).toHaveBeenCalledWith(CHILD_ID);

    // Inline steer input
    fireEvent.click(screen.getByRole("button", { name: "Steer" }));
    const steerInput = screen.getByPlaceholderText(/Send guidance to researcher/i);
    fireEvent.change(steerInput, { target: { value: "Focus on linker errors" } });

    fetchMock.mockResolvedValueOnce(Response.json({ steered: true }));
    fetchMock.mockResolvedValueOnce(Response.json({ subagents: [] }));
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    await waitFor(() => {
      const steerCall = fetchMock.mock.calls.find(
        ([url, init]) => String(url) === `/api/v1/subagents/${SUB_ID}/steer` && init?.method === "POST",
      );
      expect(steerCall).toBeTruthy();
    });
  });

  it("stops polling once all subagents reach terminal status", async () => {
    vi.useFakeTimers();
    fetchMock
      .mockResolvedValueOnce(
        Response.json({
          subagents: [
            {
              id: SUB_ID,
              org_id: "00000000-0000-4000-8000-000000000001",
              parent_chat_id: CHAT_ID,
              role: "verifier",
              prompt: "Run checks",
              mode: "sync",
              depth: 1,
              status: "running",
              created_at: "2026-01-01T00:00:00Z",
              updated_at: "2026-01-01T00:00:00Z",
            },
          ],
        }),
      )
      .mockResolvedValueOnce(
        Response.json({
          subagents: [
            {
              id: SUB_ID,
              org_id: "00000000-0000-4000-8000-000000000001",
              parent_chat_id: CHAT_ID,
              role: "verifier",
              prompt: "Run checks",
              mode: "sync",
              depth: 1,
              status: "completed",
              result_text: "All green",
              created_at: "2026-01-01T00:00:00Z",
              updated_at: "2026-01-01T00:00:05Z",
            },
          ],
        }),
      );

    render(<SubagentsPanel chatId={CHAT_ID} onOpenChat={() => {}} />);

    // Initial fetch completes with a running subagent.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(screen.getByText("verifier")).toBeTruthy();

    // After 3s, poll fires and receives terminal "completed" state.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(3000);
    });
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(screen.getByText("All green")).toBeTruthy();

    // No further polling after terminal status.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(9000);
    });
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("strips markdown syntax from subagent preview summaries", async () => {
    fetchMock.mockResolvedValueOnce(
      Response.json({
        subagents: [
          {
            id: SUB_ID,
            org_id: "00000000-0000-4000-8000-000000000001",
            parent_chat_id: CHAT_ID,
            role: "runner",
            prompt: "Check python version",
            mode: "sync",
            depth: 1,
            status: "completed",
            result_text: "**Command:** `python3 --version` **stdout:** ``` Python 3.11.2 ``` **stderr:** *(empty)*",
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:00:05Z",
          },
        ],
      }),
    );

    render(<SubagentsPanel chatId={CHAT_ID} onOpenChat={() => {}} />);

    expect(await screen.findByText("Command: python3 --version stdout: Python 3.11.2 stderr: (empty)")).toBeTruthy();
  });

  it("renders Starting label and Steer / Cancel controls while spawning and keeps polling", async () => {
    vi.useFakeTimers();
    fetchMock
      .mockResolvedValueOnce(
        Response.json({
          subagents: [
            {
              id: SUB_ID,
              org_id: "00000000-0000-4000-8000-000000000001",
              parent_chat_id: CHAT_ID,
              role: "planner",
              prompt: "Draft migration plan",
              mode: "async",
              depth: 1,
              status: "spawning",
              created_at: "2026-01-01T00:00:00Z",
              updated_at: "2026-01-01T00:00:00Z",
            },
          ],
        }),
      )
      .mockResolvedValueOnce(
        Response.json({
          subagents: [
            {
              id: SUB_ID,
              org_id: "00000000-0000-4000-8000-000000000001",
              parent_chat_id: CHAT_ID,
              role: "planner",
              prompt: "Draft migration plan",
              mode: "async",
              depth: 1,
              status: "spawning",
              created_at: "2026-01-01T00:00:00Z",
              updated_at: "2026-01-01T00:00:01Z",
            },
          ],
        }),
      );

    render(<SubagentsPanel chatId={CHAT_ID} onOpenChat={() => {}} />);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(screen.getByText("Starting")).toBeTruthy();
    expect(screen.getByText("1 active · 1 total")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Steer" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Cancel" })).toBeTruthy();

    await act(async () => {
      await vi.advanceTimersByTimeAsync(3000);
    });
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("renders Waiting for approval label and Steer / Cancel controls while waiting_approval and keeps polling", async () => {
    vi.useFakeTimers();
    fetchMock
      .mockResolvedValueOnce(
        Response.json({
          subagents: [
            {
              id: SUB_ID,
              org_id: "00000000-0000-4000-8000-000000000001",
              parent_chat_id: CHAT_ID,
              role: "deployer",
              prompt: "Run deploy check",
              mode: "sync",
              depth: 1,
              status: "waiting_approval",
              created_at: "2026-01-01T00:00:00Z",
              updated_at: "2026-01-01T00:00:00Z",
            },
          ],
        }),
      )
      .mockResolvedValueOnce(
        Response.json({
          subagents: [
            {
              id: SUB_ID,
              org_id: "00000000-0000-4000-8000-000000000001",
              parent_chat_id: CHAT_ID,
              role: "deployer",
              prompt: "Run deploy check",
              mode: "sync",
              depth: 1,
              status: "waiting_approval",
              created_at: "2026-01-01T00:00:00Z",
              updated_at: "2026-01-01T00:00:01Z",
            },
          ],
        }),
      );

    render(<SubagentsPanel chatId={CHAT_ID} onOpenChat={() => {}} />);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(screen.getByText("Waiting for approval")).toBeTruthy();
    expect(screen.getByText("1 active · 1 total")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Steer" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Cancel" })).toBeTruthy();

    await act(async () => {
      await vi.advanceTimersByTimeAsync(3000);
    });
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });
});
