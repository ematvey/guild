// @vitest-environment happy-dom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { AgentRoutine } from "./agents-api";
import { makeRoutine } from "./test-fixtures";

const chatsApi = vi.hoisted(() => ({
  createChat: vi.fn(),
  sendChatNoStream: vi.fn(),
}));
vi.mock("../../lib/api/chats", () => chatsApi);

const agentsApi = vi.hoisted(() => ({
  createAgentThread: vi.fn(),
  deleteMemberRoutine: vi.fn(),
  getScheduledTaskDeliveryChat: vi.fn(),
  listMemberRoutineRuns: vi.fn(async () => []),
  listMemberRoutines: vi.fn(),
  listRoutineRuns: vi.fn(async () => []),
  listRoutines: vi.fn(async () => []),
  listAgentRuns: vi.fn(async () => []),
  listAgentThreads: vi.fn(async () => []),
  pauseMemberRoutine: vi.fn(),
  resumeMemberRoutine: vi.fn(),
  runMemberRoutine: vi.fn(),
  runRoutine: vi.fn(),
  sendAgentTurn: vi.fn(),
  updateMemberRoutine: vi.fn(),
  updateRoutine: vi.fn(),
}));
vi.mock("./agents-api", () => agentsApi);

import { AgentRoutinesPage } from "./AgentRoutines";
import { applyRoutineList, clearAgentState } from "./agents-store";

afterEach(() => {
  cleanup();
  clearAgentState();
  vi.clearAllMocks();
});

describe("AgentRoutinesPage (member-owned)", () => {
  it("renders the chat-driven header and opens a new thread on +", async () => {
    applyRoutineList([]);
    chatsApi.createChat.mockResolvedValueOnce("chat-routine-1");
    chatsApi.sendChatNoStream.mockResolvedValueOnce(undefined);
    const onOpenChat = vi.fn();

    render(<AgentRoutinesPage agentId="personal" memberOwned canManage onNavigate={vi.fn()} onOpenChat={onOpenChat} />);

    expect(screen.getByText("Create or change scheduled tasks in chat.")).toBeTruthy();
    const createBtn = screen.getByRole("button", { name: "New scheduled task" });
    fireEvent.click(createBtn);

    await waitFor(() => expect(onOpenChat).toHaveBeenCalledWith("chat-routine-1"));
    expect(chatsApi.createChat).toHaveBeenCalledWith("New scheduled task");
    expect(chatsApi.sendChatNoStream).toHaveBeenCalledWith(
      "chat-routine-1",
      undefined,
      expect.stringContaining("create_routine"),
    );
    expect(agentsApi.listMemberRoutines).not.toHaveBeenCalled();
  });

  it("updates live on routine_list frames and never lets a late HTTP seed overwrite WS state", async () => {
    let resolveHttp: (rows: AgentRoutine[]) => void = () => {};
    agentsApi.listMemberRoutines.mockReturnValueOnce(
      new Promise<AgentRoutine[]>((resolve) => {
        resolveHttp = resolve;
      }),
    );

    render(
      <AgentRoutinesPage
        agentId="personal"
        routineId="rt-1"
        memberOwned
        canManage
        onNavigate={vi.fn()}
        onOpenChat={vi.fn()}
      />,
    );

    // Live WebSocket push arrives while HTTP fallback is still in flight.
    act(() =>
      applyRoutineList([
        makeRoutine({
          id: "rt-1",
          name: "Morning digest",
          owner_user_id: "u1",
          enabled: true,
          consecutive_failures: 0,
          auto_paused_at: null,
        }),
      ]),
    );
    expect(screen.getByText("Morning digest")).toBeTruthy();

    // Late HTTP seed resolves with stale data — must NOT overwrite WS state.
    await act(async () => {
      resolveHttp([
        makeRoutine({
          id: "rt-1",
          name: "Stale HTTP title",
          owner_user_id: "u1",
          enabled: true,
        }),
      ]);
    });
    expect(screen.getByText("Morning digest")).toBeTruthy();
    expect(screen.queryByText("Stale HTTP title")).toBeNull();

    // Scheduled failures trigger auto-pause over WebSocket without reload.
    act(() =>
      applyRoutineList([
        makeRoutine({
          id: "rt-1",
          name: "Morning digest",
          owner_user_id: "u1",
          enabled: false,
          consecutive_failures: 3,
          auto_paused_at: "2026-11-03T09:00:12Z",
        }),
      ]),
    );
    expect(screen.getByText("Paused automatically after consecutive failed runs")).toBeTruthy();
    expect(screen.getByText("3 consecutive scheduled runs failed.")).toBeTruthy();
  });
});
