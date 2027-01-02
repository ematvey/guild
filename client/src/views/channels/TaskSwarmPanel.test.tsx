// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { reviewTask, type ChannelTask } from "../../lib/api/channel-tasks";
import { getSwarmInstance, setSwarmInstancePaused, updateSwarmPeer, type SwarmInstance } from "../../lib/api/swarms";
import { TaskReviewBar, TaskSwarmRoster } from "./TaskSwarmPanel";

vi.mock("../../lib/api/channel-tasks", () => ({
  reviewTask: vi.fn(),
}));

vi.mock("../../lib/api/swarms", () => ({
  addSwarmPeer: vi.fn(),
  getSwarmInstance: vi.fn(),
  setSwarmInstancePaused: vi.fn(),
  updateSwarmPeer: vi.fn(),
}));

const task = { id: "task", status: "needs_review" } as ChannelTask;

const swarm: SwarmInstance = {
  id: "inst-1",
  task_id: "task",
  slug: "review-1",
  assigned: true,
  paused: false,
  total_turns: 4,
  total_peers: 5,
  dormant_count: 3,
  peers: [
    { id: "peer-1", handle: "analyst", working: true, status: "working", turn_count: 2 },
    { id: "peer-2", handle: "reviewer", working: false, status: "idle", turn_count: 2 },
  ],
  posts: [],
};

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("TaskReviewBar and TaskSwarmRoster", () => {
  it("submits pure task review approvals and change requests", async () => {
    const view = render(<TaskReviewBar task={task} />);
    fireEvent.click(view.getByText("Request changes"));
    await waitFor(() => expect(document.activeElement).toBe(view.getByLabelText("Review feedback")));
    fireEvent.change(view.getByLabelText("Review feedback"), { target: { value: "Check enrollment" } });
    fireEvent.click(view.getByText("Send feedback"));
    await waitFor(() => expect(reviewTask).toHaveBeenCalledWith("task", "request_changes", "Check enrollment"));
  });

  it("supports unified whole-swarm pause, per-peer pause, and on-demand dormant peer expansion", async () => {
    const onReload = vi.fn();
    vi.mocked(setSwarmInstancePaused).mockResolvedValue({ ...swarm, paused: true });
    vi.mocked(updateSwarmPeer).mockResolvedValue({ ...swarm.peers[0]!, status: "paused", working: false });
    vi.mocked(getSwarmInstance).mockResolvedValue({
      ...swarm,
      peers: [
        ...swarm.peers,
        { id: "peer-old", handle: "dormant-1", working: false, status: "idle", dormant: true, turn_count: 1 },
      ],
    });

    const view = render(
      <TaskSwarmRoster
        instanceId="inst-1"
        swarm={swarm}
        profiles={[]}
        onReload={onReload}
        onOpenChat={vi.fn()}
        onSteerHandle={vi.fn()}
      />,
    );

    // Whole-swarm pause uses unified /api/v1/swarm-instances endpoint.
    fireEvent.click(view.getByRole("button", { name: "Pause" }));
    await waitFor(() => expect(setSwarmInstancePaused).toHaveBeenCalledWith("inst-1", true));

    // Per-peer pause.
    fireEvent.click(view.getByRole("button", { name: "Pause @analyst" }));
    await waitFor(() => expect(updateSwarmPeer).toHaveBeenCalledWith("inst-1", "peer-1", "paused"));

    // Dormant peer expansion.
    const showAll = view.getByRole("button", { name: "+ 3 dormant · Show all" });
    fireEvent.click(showAll);
    await waitFor(() => {
      expect(getSwarmInstance).toHaveBeenCalledWith("inst-1", { includeDormant: true });
      expect(view.getByText("@dormant-1")).toBeTruthy();
    });
  });
});
