// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import type { ChannelTask, TaskComment } from "../../lib/api/channel-tasks";
import type { SwarmInstance } from "../../lib/api/swarms";
import { applyWorkspaceSync, workspaceSyncStore } from "../../lib/workspace-sync-store";
import { applyGlobalTasks, resetChannelTasksStore } from "./channel-tasks-store";
import { ChannelTaskDrawer } from "./ChannelTaskDrawer";

const mockPostTaskComment = vi.fn();
const mockGetTaskSwarm = vi.fn();
const mockListTaskComments = vi.fn();
const mockGetBoard = vi.fn().mockResolvedValue(null);
const mockListSwarms = vi.fn().mockResolvedValue([]);

vi.mock("../../lib/api/channel-tasks", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/channel-tasks")>("../../lib/api/channel-tasks");
  return {
    ...actual,
    postTaskComment: (...args: unknown[]) => mockPostTaskComment(...args),
    getTaskSwarm: (...args: unknown[]) => mockGetTaskSwarm(...args),
    listTaskComments: (...args: unknown[]) => mockListTaskComments(...args),
    listBoardStatuses: vi.fn().mockResolvedValue([]),
  };
});

vi.mock("../../lib/api/boards", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/boards")>("../../lib/api/boards");
  return {
    ...actual,
    listBoards: vi.fn().mockResolvedValue([]),
    getBoard: (...args: unknown[]) => mockGetBoard(...args),
    listBoardStatusesByBoard: vi.fn().mockResolvedValue([]),
  };
});

vi.mock("../../lib/api/swarms", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/swarms")>("../../lib/api/swarms");
  return {
    ...actual,
    listSwarms: (...args: unknown[]) => mockListSwarms(...args),
  };
});

vi.mock("../../lib/api/channels", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/channels")>("../../lib/api/channels");
  return {
    ...actual,
    listChannelMembers: vi.fn().mockResolvedValue([]),
  };
});

vi.mock("../access/access-api", () => ({
  listAccessPeople: vi.fn().mockResolvedValue([]),
}));

vi.mock("../spaces/editor/CompactMarkdownEditor", () => ({
  CompactMarkdownEditor: ({ value, onChange }: { value: string; onChange: (md: string) => void }) => (
    <textarea data-testid="task-desc-editor" value={value} onChange={(e) => onChange(e.target.value)} />
  ),
}));

function makeTask(overrides: Partial<ChannelTask> = {}): ChannelTask {
  return {
    id: "task-1",
    channel_id: null,
    project_id: null,
    board_id: "board-1",
    title: "Investigate swarm comments",
    description: "Details",
    status: "in_progress",
    position: 1000,
    assignee_type: "swarm",
    assignee_id: "swarm-1",
    assignee_label: "Research Swarm",
    swarm_instance_slug: "research-swarm-1",
    swarm_instance_id: "inst-1",
    claimed_by_user_id: null,
    claimed_by_profile_id: null,
    claimed_by_label: "",
    claim_version: 1,
    chat_id: "chat-lead",
    source_message_id: null,
    parent_task_id: null,
    blocked_by_task_id: null,
    created_by_user_id: "u-1",
    created_by_label: "Alice",
    created_at: "2026-01-01T18:00:00Z",
    updated_at: "2026-01-01T18:05:00Z",
    ...overrides,
  } as ChannelTask;
}

const SWARM_STATE: SwarmInstance = {
  id: "inst-1",
  task_id: "task-1",
  slug: "research-swarm-1",
  assigned: true,
  paused: false,
  total_turns: 2,
  total_peers: 2,
  dormant_count: 0,
  dm_count: 0,
  peers: [
    {
      id: "m-lead",
      instance_id: "inst-1",
      profile_id: "prof-lead",
      profile_slug: "research-lead",
      profile_label: "Research Lead",
      handle: "research-lead-1",
      working: false,
      status: "idle",
      chat_id: "chat-lead",
      brief: "",
      model_override: "",
      model_route: "gpt-5",
      runtime_kind: "hosted",
      harness: "codex",
      machine_id: "",
      turn_count: 1,
      last_activity_at: "2026-01-01T18:04:00Z",
      created_at: "2026-01-01T18:00:00Z",
    },
    {
      id: "m-worker",
      instance_id: "inst-1",
      profile_id: "prof-worker",
      profile_slug: "worker",
      profile_label: "Worker",
      handle: "worker-1",
      working: true,
      status: "working",
      chat_id: "chat-worker-1",
      brief: "",
      model_override: "",
      model_route: "gpt-5",
      runtime_kind: "hosted",
      harness: "codex",
      machine_id: "",
      turn_count: 1,
      last_activity_at: "2026-01-01T18:05:00Z",
      created_at: "2026-01-01T18:01:00Z",
    },
  ],
  posts: [],
};

afterEach(() => {
  cleanup();
  resetChannelTasksStore();
  mockGetTaskSwarm.mockReset();
  mockPostTaskComment.mockReset();
  mockListTaskComments.mockReset();
  mockGetBoard.mockReset().mockResolvedValue(null);
  mockListSwarms.mockReset().mockResolvedValue([]);
  workspaceSyncStore.set({
    boards: null,
    swarms: null,
    swarmInstances: null,
    teamExecutors: null,
    profileMemory: {},
    taskDetails: {},
    taskDetailReconnectEpoch: 0,
    boardStatuses: {},
  });
  window.localStorage?.clear?.();
  window.history.replaceState(null, "", "/");
});

describe("ChannelTaskDrawer", () => {
  it("shows a loading spinner instead of 'Task not found.' while loaded is false", () => {
    const { queryByText } = render(
      <ChannelTaskDrawer taskId="task-missing" tasks={[]} loaded={false} onClose={() => {}} />,
    );
    expect(queryByText("Task not found.")).toBeNull();
  });

  it("applies live task_detail swarm roster and comments over WS without refetching on tasksRevision", async () => {
    const task = makeTask();
    mockGetTaskSwarm.mockResolvedValue(SWARM_STATE);
    let resolveSeed!: (comments: TaskComment[]) => void;
    mockListTaskComments.mockReturnValueOnce(
      new Promise<TaskComment[]>((resolve) => {
        resolveSeed = resolve;
      }),
    );

    const { getByText } = render(<ChannelTaskDrawer taskId={task.id} tasks={[task]} loaded onClose={() => {}} />);

    await waitFor(() => {
      expect(mockGetTaskSwarm).toHaveBeenCalledTimes(1);
      expect(mockListTaskComments).toHaveBeenCalledTimes(1);
    });

    applyGlobalTasks([task]);

    const liveComment: TaskComment = {
      id: "c-live-1",
      task_id: task.id,
      kind: "comment",
      author_user_id: "u-1",
      author_profile_id: null,
      author_label: "Alice",
      author_avatar_url: null,
      body: "Pushed directly over WebSocket",
      created_at: "2026-01-01T18:10:00Z",
    };
    applyWorkspaceSync("task_detail", task.id, {
      task_id: task.id,
      comments: [liveComment],
      swarm: SWARM_STATE,
    });

    await waitFor(() => {
      expect(getByText("Pushed directly over WebSocket")).toBeTruthy();
      expect(mockGetTaskSwarm).toHaveBeenCalledTimes(1);
      expect(mockListTaskComments).toHaveBeenCalledTimes(1);
    });
    await act(async () => resolveSeed([]));
    expect(getByText("Pushed directly over WebSocket")).toBeTruthy();
  });

  it("treats an assigned swarm as one opaque actor without exposing internal peers on the card", async () => {
    const task = makeTask({ assignee_type: "swarm", assignee_id: "template", swarm_instance_slug: "review-1" });
    const swarm: SwarmInstance = {
      ...SWARM_STATE,
      posts: [
        {
          id: 1,
          author: "@worker-1",
          sender_handle: "worker-1",
          body: "Peer finding",
          created_at: "2026-01-01T18:10:00Z",
        },
      ],
    };
    mockGetTaskSwarm.mockResolvedValue(swarm);
    mockListTaskComments.mockResolvedValue([]);
    const view = render(<ChannelTaskDrawer taskId={task.id} tasks={[task]} loaded onClose={() => {}} />);
    await waitFor(() => expect(mockListTaskComments).toHaveBeenCalledWith(task.id));
    expect(view.queryByText("Peer finding")).toBeNull();
    expect(view.queryByText("@worker-1")).toBeNull();
    expect(view.queryByText("Add participant")).toBeNull();
    expect(view.getAllByRole("button", { name: /Open swarm/i }).length).toBeGreaterThan(0);
    act(() => applyWorkspaceSync("task_detail", task.id, { task_id: task.id, comments: [], swarm }));
    expect(view.queryByText("Peer finding")).toBeNull();
    expect(view.queryByText("@worker-1")).toBeNull();
  });

  it("attributes swarm-assigned task comments to the opaque swarm actor and deduplicates thread links", async () => {
    const task = makeTask({ assignee_type: "swarm", assignee_id: "template", swarm_instance_slug: "review-1" });
    const onOpenChat = vi.fn();
    mockGetTaskSwarm.mockResolvedValue(SWARM_STATE);
    const workerComment: TaskComment = {
      id: "c-worker",
      task_id: task.id,
      kind: "comment",
      author_user_id: null,
      author_profile_id: "prof-worker",
      author_label: "Worker",
      author_avatar_url: null,
      body: "Worker progress update",
      created_at: "2026-01-01T18:05:00Z",
    };
    mockListTaskComments.mockResolvedValue([workerComment]);

    const { getAllByRole, queryByRole } = render(
      <ChannelTaskDrawer taskId={task.id} tasks={[task]} loaded onClose={() => {}} onOpenChat={onOpenChat} />,
    );

    await waitFor(() => {
      expect(queryByRole("button", { name: /open lead thread/i })).toBeNull();
      expect(queryByRole("button", { name: /^open thread$/i })).toBeNull();
      expect(getAllByRole("button", { name: /^open swarm$/i }).length).toBeGreaterThan(0);
    });
  });

  it("matches #event-<id> deep links, renders event permalink on audit rows, and exposes resizable properties rail", async () => {
    const task = makeTask();
    mockGetTaskSwarm.mockResolvedValue(SWARM_STATE);
    const auditEvent = {
      id: "evt-42",
      task_id: task.id,
      kind: "event" as const,
      author_user_id: "u-1",
      author_profile_id: null,
      author_label: "Alice",
      author_avatar_url: null,
      body: "created task",
      created_at: "2026-01-01T18:00:00Z",
      metadata: {
        event_type: "task_created",
        title: "Investigate swarm comments",
      },
    };
    mockListTaskComments.mockResolvedValue([auditEvent]);

    const scrollIntoViewMock = vi.fn();
    Element.prototype.scrollIntoView = scrollIntoViewMock;

    const { container, getByRole } = render(
      <ChannelTaskDrawer
        taskId={task.id}
        tasks={[task]}
        loaded
        hashTarget={{ kind: "event", value: "evt-42" }}
        onClose={() => {}}
      />,
    );

    await waitFor(() => {
      const eventEl = container.querySelector("#event-evt-42");
      expect(eventEl).toBeTruthy();
      expect(eventEl?.className).toContain("bg-blue-500/10");
    });
    expect(container.querySelector('a[href="#event-evt-42"]')).toBeTruthy();
    expect(scrollIntoViewMock).toHaveBeenCalled();

    const storageMap = new Map<string, string>();
    const storageMock = {
      getItem: (k: string) => storageMap.get(k) ?? null,
      setItem: (k: string, v: string) => {
        storageMap.set(k, v);
      },
      removeItem: (k: string) => {
        storageMap.delete(k);
      },
      clear: () => storageMap.clear(),
    };
    const origStorage = Object.getOwnPropertyDescriptor(window, "localStorage");
    Object.defineProperty(window, "localStorage", {
      value: storageMock,
      configurable: true,
    });
    try {
      const separator = getByRole("separator", { name: "Resize properties rail" });
      fireEvent.mouseDown(separator, { clientX: 500 });
      fireEvent.mouseMove(document, { clientX: 400 });
      fireEvent.mouseUp(document);
      expect(storageMap.get("guild.channel.taskPropertiesWidth")).toBe("388");

      fireEvent.mouseDown(separator, { clientX: 500 });
      fireEvent.mouseMove(document, { clientX: 100 });
      fireEvent.mouseUp(document);
      expect(storageMap.get("guild.channel.taskPropertiesWidth")).toBe("440");

      fireEvent.mouseDown(separator, { clientX: 100 });
      fireEvent.mouseMove(document, { clientX: 600 });
      fireEvent.mouseUp(document);
      expect(storageMap.get("guild.channel.taskPropertiesWidth")).toBe("240");

      expect(separator.parentElement?.hasAttribute("data-scrollable")).toBe(false);
      expect(separator.parentElement?.querySelector("[data-scrollable]")).toBeTruthy();
    } finally {
      if (origStorage) {
        Object.defineProperty(window, "localStorage", origStorage);
      }
    }
  });

  it("dispatches hashchange on permalink click and applies board/swarms snapshots on workspace_sync without refetching", async () => {
    const task = makeTask();
    mockGetTaskSwarm.mockResolvedValue(SWARM_STATE);
    const comment: TaskComment = {
      id: "c-link",
      task_id: task.id,
      kind: "comment",
      author_user_id: "u-1",
      author_profile_id: null,
      author_label: "Alice",
      author_avatar_url: null,
      body: "Permalink target",
      created_at: "2026-01-01T18:05:00Z",
    };
    mockListTaskComments.mockResolvedValue([comment]);

    const scrollIntoViewMock = vi.fn();
    Element.prototype.scrollIntoView = scrollIntoViewMock;

    const hashChanges = vi.fn();
    window.addEventListener("hashchange", hashChanges);

    const { container } = render(<ChannelTaskDrawer taskId={task.id} tasks={[task]} loaded onClose={() => {}} />);

    try {
      await waitFor(() => {
        expect(container.querySelector('a[href="#comment-c-link"]')).toBeTruthy();
        expect(mockGetBoard).toHaveBeenCalledTimes(1);
        expect(mockListSwarms).toHaveBeenCalledTimes(1);
      });

      fireEvent.click(container.querySelector('a[href="#comment-c-link"]')!);
      expect(window.location.hash).toBe("#comment-c-link");
      expect(hashChanges).toHaveBeenCalledTimes(1);

      applyWorkspaceSync("boards", "board-1", [
        {
          id: "board-1",
          org_id: "org-1",
          board_key: "ENG",
          name: "Engineering",
          description: "",
          member_profile_ids: [],
          member_swarm_ids: [],
          task_count: 1,
          next_task_number: 2,
          created_at: "2026-01-01T00:00:00Z",
          updated_at: "2026-01-01T00:00:00Z",
        },
      ]);
      applyWorkspaceSync("swarms", undefined, []);

      await waitFor(() => {
        expect(mockGetBoard).toHaveBeenCalledTimes(1);
        expect(mockListSwarms).toHaveBeenCalledTimes(1);
      });
    } finally {
      window.removeEventListener("hashchange", hashChanges);
    }
  });
});
