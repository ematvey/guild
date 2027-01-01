// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import type { ChannelTask, TaskComment, TaskSwarmState } from "../../lib/api/channel-tasks";
import { applyWorkspaceSync, workspaceSyncStore } from "../../lib/workspace-sync-store";
import { applyGlobalTasks, resetChannelTasksStore } from "./channel-tasks-store";
import { ChannelTaskDrawer } from "./ChannelTaskDrawer";

import { ApiError } from "../../lib/api/request";
import { AttentionPage } from "../attention/AttentionPage";
import { applyInboxMentions, resetInboxMentionsStore } from "../attention/inbox-mentions-store";
import { decisionTarget, taskInboxItems } from "../attention/task-inbox";
import { parseChatRoute } from "../thread/route";
import { routePath } from "../thread/hooks/use-thread-route";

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

const SWARM_STATE: TaskSwarmState = {
  task_id: "task-1",
  paused: false,
  max_turns: 20,
  total_turns: 2,
  dm_count: 0,
  members: [
    {
      id: "m-lead",
      task_id: "task-1",
      profile_id: "prof-lead",
      profile_slug: "research-lead",
      profile_label: "Research Lead",
      handle: "research-lead-1",
      role: "lead",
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
      updated_at: "2026-01-01T18:04:00Z",
    },
    {
      id: "m-worker",
      task_id: "task-1",
      profile_id: "prof-worker",
      profile_slug: "worker",
      profile_label: "Worker",
      handle: "worker-1",
      role: "worker",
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
      updated_at: "2026-01-01T18:05:00Z",
    },
  ],
};

afterEach(() => {
  cleanup();
  resetChannelTasksStore();
  mockGetTaskSwarm.mockReset();
  mockPostTaskComment.mockReset();
  resetInboxMentionsStore();
  mockListTaskComments.mockReset();
  mockGetBoard.mockReset().mockResolvedValue(null);
  mockListSwarms.mockReset().mockResolvedValue([]);
  workspaceSyncStore.set({
    boards: null,
    swarms: null,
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
  const question = {
    assignment_id: "a1",
    comment_id: "c1",
    worker_handle: "worker-1",
    body: "Should trials count?",
    created_at: "2026-01-01T18:01:00Z",
  };

  it("routes each waiting assignment to its own question independently of Task status", () => {
    const second = { ...question, assignment_id: "a2", comment_id: "c2" };
    const task = makeTask({ open_decisions: [question, second] });
    const rows = taskInboxItems(task);
    expect(rows.map((row) => row.key)).toEqual(["decision:task-1:a1:c1", "decision:task-1:a2:c2"]);
    const key = rows[1]!.key;
    const route = parseChatRoute("/attention", "?filter=tasks");
    const path = routePath({ ...route, attentionItemKey: key, hashTarget: decisionTarget(key) });
    expect(path).toBe("/attention/decision%3Atask-1%3Aa2%3Ac2?filter=tasks#comment-c2");
    const url = new URL(path, "https://example.test");
    expect(parseChatRoute(url.pathname, url.search, url.hash)).toMatchObject({
      attentionItemKey: key,
      hashTarget: { kind: "comment", value: "c2" },
    });
    expect(taskInboxItems({ ...task, status: "blocked", open_decisions: [second] }).map((row) => row.key)).toEqual([
      key,
      "task:task-1",
    ]);
    expect(taskInboxItems({ ...task, open_decisions: [] })).toEqual([]);
  });

  it("keeps the decision draft and assignment on a concurrent answer and conflict", async () => {
    const task = makeTask({ open_decisions: [question] });
    mockGetTaskSwarm.mockResolvedValue(SWARM_STATE);
    mockListTaskComments.mockResolvedValue([
      {
        id: question.comment_id,
        task_id: task.id,
        kind: "comment",
        author_profile_id: "prof-worker",
        author_label: "Worker",
        sender_handle: question.worker_handle,
        body: question.body,
        created_at: question.created_at,
      },
    ]);
    mockPostTaskComment.mockRejectedValue(new ApiError("conflict", "Already answered", 409));
    applyGlobalTasks([task]);
    applyInboxMentions([]);
    const select = vi.fn();
    const view = render(
      <AttentionPage
        selectedItemKey={taskInboxItems(task)[0]!.key}
        onSelectItemKey={select}
        onOpenChannel={vi.fn()}
        onOpenChat={vi.fn()}
      />,
    );
    fireEvent.click(await view.findByRole("button", { name: "Answer question" }));
    const draft = view.getByLabelText("Add task comment") as HTMLTextAreaElement;
    fireEvent.change(draft, { target: { value: "Exclude trials." } });
    act(() => applyGlobalTasks([{ ...task, open_decisions: [] }]));
    fireEvent.click(view.getByRole("button", { name: "Post comment" }));
    await waitFor(() => {
      expect(mockPostTaskComment).toHaveBeenCalledWith(task.id, "Exclude trials.", "c1", "a1");
      expect(view.getByText("Answering @worker-1")).toBeTruthy();
      expect(draft.value).toBe("Exclude trials.");
    });
    expect(select).not.toHaveBeenCalled();
    fireEvent.click(view.getByRole("button", { name: "Cancel reply" }));
    expect(select).toHaveBeenCalledWith(null, { replace: true });
  });

  it("shows a loading spinner instead of 'Task not found.' while loaded is false", () => {
    const { queryByText } = render(
      <ChannelTaskDrawer taskId="task-missing" tasks={[]} loaded={false} onClose={() => {}} />,
    );
    expect(queryByText("Task not found.")).toBeNull();
  });

  it("applies live task_detail swarm roster and comments over WS without refetching on tasksRevision", async () => {
    workspaceSyncStore.set({
      boards: null,
      swarms: null,
      teamExecutors: null,
      profileMemory: {},
      taskDetails: {},
      taskDetailReconnectEpoch: 0,
      boardStatuses: {},
    });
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

    // Simulate incoming WS channel_tasks frame bumping tasksRevision: must NOT refetch over HTTP.
    applyGlobalTasks([task]);

    // Simulate live WS workspace_sync(task_detail) snapshot with a new comment.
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
      comments_with_dms: [liveComment],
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

  it("restores the DM permalink on initial load without waiting for a socket change", async () => {
    const task = makeTask();
    mockGetTaskSwarm.mockResolvedValue({ ...SWARM_STATE, dm_count: 1 });
    mockListTaskComments.mockImplementation(async (_id, includeDMs) =>
      includeDMs
        ? [
            {
              id: "seed-dm",
              task_id: task.id,
              kind: "comment",
              body: "Finding",
              author_label: "Worker",
              recipient_handle: "builder",
              created_at: "2026-01-01T18:10:00Z",
            },
          ]
        : [],
    );
    Element.prototype.scrollIntoView = vi.fn();
    window.history.replaceState(null, "", "#comment-seed-dm");
    try {
      const { container } = render(<ChannelTaskDrawer taskId={task.id} tasks={[task]} loaded onClose={() => {}} />);
      await waitFor(() => expect(container.querySelector("#comment-seed-dm")).toBeTruthy());
      expect(mockListTaskComments).toHaveBeenCalledTimes(1);
    } finally {
      window.history.replaceState(null, "", window.location.pathname);
    }
  });

  it("opens a linked peer message from the live snapshot and aligns a long message at the top", async () => {
    mockGetTaskSwarm.mockResolvedValue(SWARM_STATE);
    mockListTaskComments.mockResolvedValue([]);
    const task = makeTask();
    const scroll = vi.fn();
    Element.prototype.scrollIntoView = scroll;
    window.history.replaceState(null, "", "#comment-peer");
    try {
      const { container } = render(<ChannelTaskDrawer taskId={task.id} tasks={[task]} loaded onClose={() => {}} />);
      applyWorkspaceSync("task_detail", task.id, {
        task_id: task.id,
        comments: [],
        comments_with_dms: [
          {
            id: "peer",
            task_id: task.id,
            kind: "comment",
            body: "Peer finding",
            author_label: "Worker",
            author_user_id: null,
            author_profile_id: "prof-worker",
            author_avatar_url: null,
            recipient_handle: "builder",
            created_at: "2026-01-01T18:10:00Z",
          },
        ],
        swarm: { ...SWARM_STATE, dm_count: 1 },
      });
      await waitFor(() => expect(container.querySelector("#comment-peer")).toBeTruthy());
      Object.defineProperty(container.querySelector("#comment-peer"), "offsetHeight", { value: 3000 });
      window.dispatchEvent(new Event("hashchange"));
      expect(scroll).toHaveBeenCalledWith({ behavior: "smooth", block: "start" });
    } finally {
      window.history.replaceState(null, "", window.location.pathname);
    }
  });

  it("omits privileged callout and resolves participant comment thread via swarm.members", async () => {
    const task = makeTask();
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
      sender_handle: "worker-1",
      body: "Worker progress update",
      created_at: "2026-01-01T18:05:00Z",
    };
    mockListTaskComments.mockResolvedValue([workerComment]);

    const { getAllByRole, queryByRole } = render(
      <ChannelTaskDrawer taskId={task.id} tasks={[task]} loaded onClose={() => {}} onOpenChat={onOpenChat} />,
    );

    await waitFor(() => {
      expect(queryByRole("button", { name: /open lead thread/i })).toBeNull();
      expect(getAllByRole("button", { name: /^open thread$/i }).length).toBeGreaterThan(0);
    });

    const openThreadButtons = getAllByRole("button", { name: /^open thread$/i });
    fireEvent.click(openThreadButtons[0]!);
    expect(onOpenChat).toHaveBeenCalledWith("chat-worker-1", null);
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

      // Clamps to max 440px when dragged far left.
      fireEvent.mouseDown(separator, { clientX: 500 });
      fireEvent.mouseMove(document, { clientX: 100 });
      fireEvent.mouseUp(document);
      expect(storageMap.get("guild.channel.taskPropertiesWidth")).toBe("440");

      // Clamps to min 240px when dragged far right.
      fireEvent.mouseDown(separator, { clientX: 100 });
      fireEvent.mouseMove(document, { clientX: 600 });
      fireEvent.mouseUp(document);
      expect(storageMap.get("guild.channel.taskPropertiesWidth")).toBe("240");

      // ResizeHandle sits on the non-scrolling outer wrapper, sibling to the scrollable child.
      expect(separator.parentElement?.hasAttribute("data-scrollable")).toBe(false);
      expect(separator.parentElement?.querySelector("[data-scrollable]")).toBeTruthy();
    } finally {
      if (origStorage) {
        Object.defineProperty(window, "localStorage", origStorage);
      }
    }
  });

  it("dispatches hashchange on permalink click and applies board/swarms snapshots on workspace_sync without refetching", async () => {
    workspaceSyncStore.set({
      boards: null,
      swarms: null,
      teamExecutors: null,
      profileMemory: {},
      taskDetails: {},
      taskDetailReconnectEpoch: 0,
      boardStatuses: {},
    });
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

      // Live workspace_sync pushes snapshots directly into the store without HTTP refetching.
      await waitFor(() => {
        expect(mockGetBoard).toHaveBeenCalledTimes(1);
        expect(mockListSwarms).toHaveBeenCalledTimes(1);
      });
    } finally {
      window.removeEventListener("hashchange", hashChanges);
    }
  });
});
