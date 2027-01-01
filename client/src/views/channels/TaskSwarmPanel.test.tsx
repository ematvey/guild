// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { reviewTask, steerTaskSwarm, type ChannelTask, type TaskSwarmState } from "../../lib/api/channel-tasks";
import { TaskReviewBar } from "./TaskSwarmPanel";

vi.mock("../../lib/api/channel-tasks", () => ({
  reviewTask: vi.fn(),
  steerTaskSwarm: vi.fn(),
}));

const task = { id: "task", status: "needs_review" } as ChannelTask;
const swarm = {
  task_id: "task",
  members: [
    { id: "worker", handle: "analyst", role: "worker", status: "idle" },
    { id: "lead", handle: "lead", role: "lead", status: "idle" },
  ],
  review: {
    revision: 3,
    can_review: true,
    assignments: [
      {
        id: "result",
        worker: "analyst",
        supervisor: "lead",
        brief: "Check renewals",
        state: "completed",
        result: "Paid only",
        acknowledged: true,
        stale_since: 2,
      },
    ],
    revisions: [],
  },
} as unknown as TaskSwarmState;

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("Scoped steering and evidence", () => {
  it("previews a single recipient and requires renewed confirmation after evidence changes", async () => {
    const view = render(<TaskReviewBar task={task} swarm={swarm} />);
    fireEvent.click(view.getByText("Steer work"));
    fireEvent.pointerDown(view.getByLabelText("Instruction scope"), { button: 0, ctrlKey: false });
    fireEvent.click(await view.findByText("Participant · @analyst"));
    fireEvent.change(view.getByLabelText("Steering instruction"), { target: { value: "Use paid accounts" } });
    view.rerender(<TaskReviewBar task={task} swarm={{ ...swarm, review: { ...swarm.review!, revision: 4 } }} />);
    const send = view.getByRole("button", { name: "Send instruction" });
    expect(send.hasAttribute("disabled")).toBe(true);
    fireEvent.click(view.getByRole("button", { name: "Use latest version" }));
    fireEvent.click(send);
    await waitFor(() =>
      expect(steerTaskSwarm).toHaveBeenCalledWith("task", "worker", "worker", "Use paid accounts", 4),
    );
  });
  it("requires justification for stale results and binds feedback to the selected assignment", async () => {
    const view = render(<TaskReviewBar task={task} swarm={swarm} />);
    expect(view.getByRole("button", { name: "Approve & complete" }).hasAttribute("disabled")).toBe(true);
    fireEvent.click(view.getByText(/Check renewals/));
    fireEvent.click(view.getByText("Request changes to this result"));
    await waitFor(() => expect(document.activeElement).toBe(view.getByLabelText("Review feedback")));
    fireEvent.change(view.getByLabelText("Review feedback"), { target: { value: "Check enrollment" } });
    fireEvent.click(view.getByText("Send feedback"));
    await waitFor(() =>
      expect(reviewTask).toHaveBeenCalledWith("task", "request_changes", "Check enrollment", 3, "result"),
    );
  });
  it("keeps review actions private to the designated reviewer", () => {
    const view = render(
      <TaskReviewBar task={task} swarm={{ ...swarm, review: { ...swarm.review!, can_review: false } }} />,
    );
    expect(view.queryByText("Approve & complete")).toBeNull();
    expect(view.queryByText("Request changes to this result")).toBeNull();
  });
});
