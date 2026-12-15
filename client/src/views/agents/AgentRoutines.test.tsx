// @vitest-environment happy-dom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { applyWorkProfiles, resetWorkProfiles } from "../thread/work-profiles-store";
import type { AgentRoutine, AgentRun } from "./agents-api";
import { makeRoutine, makeRun } from "./test-fixtures";

const chatsApi = vi.hoisted(() => ({
  createChat: vi.fn(),
  sendChatNoStream: vi.fn(),
}));
vi.mock("../../lib/api/chats", () => chatsApi);

const agentsApi = vi.hoisted(() => ({
  createAgentThread: vi.fn(),
  deleteMemberRoutine: vi.fn(),
  getScheduledTaskDeliveryChat: vi.fn(),
  listMemberRoutineRuns: vi.fn(async (): Promise<AgentRun[]> => []),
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
  resetWorkProfiles();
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

  it("shows profile picker when profiles exist, defaults to is_default_routine, and submits profile_id", async () => {
    applyRoutineList([
      makeRoutine({
        id: "rt-1",
        name: "Morning digest",
        owner_user_id: "u1",
        enabled: true,
      }),
    ]);
    const profiles = [
      {
        id: "prof-thread",
        org_id: "o1",
        slug: "default",
        label: "Guild Assistant",
        description: "",
        harness_id: "h1",
        model_route: "claude-sonnet-4",
        available_in_work: true,
        is_default_thread: true,
        is_default_routine: false,
        revision: 1,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
      {
        id: "prof-routine",
        org_id: "o1",
        slug: "nightly-runner",
        label: "Nightly Runner",
        description: "",
        harness_id: "h1",
        model_route: "gpt-5",
        available_in_work: true,
        is_default_thread: false,
        is_default_routine: true,
        revision: 1,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
    ];
    applyWorkProfiles(profiles);
    chatsApi.createChat.mockResolvedValueOnce("chat-routine-2");
    chatsApi.sendChatNoStream.mockResolvedValueOnce(undefined);
    agentsApi.updateMemberRoutine.mockResolvedValueOnce({
      ...makeRoutine({
        id: "rt-1",
        name: "Morning digest",
        owner_user_id: "u1",
        enabled: true,
      }),
      profile_id: "prof-thread",
    });

    const onOpenChat = vi.fn();
    const { unmount } = render(
      <AgentRoutinesPage agentId="personal" memberOwned canManage onNavigate={vi.fn()} onOpenChat={onOpenChat} />,
    );

    expect(screen.queryByRole("combobox", { name: "Task profile" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "New scheduled task" }));
    await waitFor(() => expect(onOpenChat).toHaveBeenCalledWith("chat-routine-2"));
    expect(chatsApi.createChat).toHaveBeenCalledWith("New scheduled task", null, "prof-routine");

    unmount();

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

    await screen.findByText("Morning digest");
    expect(screen.queryByRole("combobox", { name: "Task profile" })).toBeNull();
  });

  it("opens the internal run thread from a routine run row and detail", async () => {
    applyRoutineList([
      makeRoutine({
        id: "rt-1",
        name: "Morning digest",
        owner_user_id: "u1",
        enabled: true,
        delivery_chat_id: "delivery-chat-1",
      }),
    ]);
    agentsApi.listMemberRoutineRuns.mockResolvedValue([
      makeRun({
        id: "run-1",
        routine_id: "rt-1",
        chat_id: "run-chat-1",
        status: "succeeded",
        summary: "Digest sent",
      }),
    ]);
    const onOpenChat = vi.fn();

    const { unmount } = render(
      <AgentRoutinesPage
        agentId="personal"
        routineId="rt-1"
        memberOwned
        canManage
        onNavigate={vi.fn()}
        onOpenChat={onOpenChat}
      />,
    );

    await screen.findByText("Digest sent");
    fireEvent.click(screen.getByTitle("Open run thread"));
    expect(onOpenChat).toHaveBeenCalledWith("run-chat-1");
    expect(onOpenChat).not.toHaveBeenCalledWith("delivery-chat-1");
    onOpenChat.mockClear();
    unmount();

    render(
      <AgentRoutinesPage
        agentId="personal"
        routineId="rt-1"
        routineRunId="run-1"
        memberOwned
        canManage
        onNavigate={vi.fn()}
        onOpenChat={onOpenChat}
      />,
    );

    await screen.findByRole("button", { name: "Open run thread" });
    fireEvent.click(screen.getByRole("button", { name: "Open run thread" }));
    expect(onOpenChat).toHaveBeenCalledWith("run-chat-1");
  });
});
