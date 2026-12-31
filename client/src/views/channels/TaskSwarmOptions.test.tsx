// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { createTask, type TaskSwarmState, type TaskComment } from "../../lib/api/channel-tasks";
import type { AgentSwarm } from "../../lib/api/swarms";
import { setSyncedSwarms } from "../../lib/workspace-sync-store";
import { ChannelBoardView } from "./ChannelBoardView";
import { TaskSwarmOptionsDialog, swarmAssignment } from "./TaskSwarmOptions";
import { TaskSharedWork } from "./TaskSharedWork";

vi.mock("../../lib/api/channel-tasks", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/api/channel-tasks")>()),
  createTask: vi.fn().mockResolvedValue({ id: "new" }),
}));
const swarm = { id: "research", label: "Research", coordination: "parallel" } as AgentSwarm;
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  setSyncedSwarms([]);
});
describe("Task swarm choices", () => {
  it("sets task-specific options on quick add and clears them on the next task", async () => {
    setSyncedSwarms([swarm]);
    const v = render(<ChannelBoardView tasks={[]} loaded onSelectTask={vi.fn()} />);
    const title = v.getByLabelText("New task in Queued");
    fireEvent.change(title, { target: { value: "Check counts" } });
    fireEvent.click(v.getByLabelText("Choose swarm for new task"));
    const mode = v.getByRole("combobox", { name: "Collaboration" });
    fireEvent.change(mode, { target: { value: "shared_workspace" } });
    fireEvent.click(v.getByText("Use swarm"));
    fireEvent.submit(title.closest("form")!);
    await waitFor(() =>
      expect(createTask).toHaveBeenCalledWith({
        title: "Check counts",
        status: "queued",
        assignee_type: "swarm",
        assignee_id: "research",
        coordination: "parallel",
        collaboration: "shared_workspace",
      }),
    );
    await waitFor(() => expect((title as HTMLInputElement).value).toBe(""));
    fireEvent.change(title, { target: { value: "New task" } });
    fireEvent.submit(title.closest("form")!);
    expect(createTask).toHaveBeenLastCalledWith({ title: "New task", status: "queued" });
  });
  it("guards incompatible choices, including when replacing an existing executor", () => {
    const submit = vi.fn();
    const v = render(<TaskSwarmOptionsDialog swarms={[swarm]} onConfirm={submit} onCancel={vi.fn()} />);
    fireEvent.change(v.getByRole("combobox", { name: "Collaboration" }), { target: { value: "independent_check" } });
    expect(v.getByText("Use swarm").hasAttribute("disabled")).toBe(true);
    fireEvent.change(v.getByRole("combobox", { name: "Coordination" }), { target: { value: "solo" } });
    expect(v.queryByRole("combobox", { name: "Collaboration" })).toBeNull();
    fireEvent.click(v.getByText("Use swarm"));
    expect(swarmAssignment(submit.mock.calls[0]![0])).toEqual({
      assignee_type: "swarm",
      assignee_id: swarm.id,
      coordination: "solo",
      collaboration: "adaptive",
    });
  });
  it("exposes dependencies, revision evidence, disputes and exact message navigation", () => {
    const onJump = vi.fn();
    const message = {
      id: "c",
      kind: "comment",
      sender_handle: "analyst",
      body: "Check the denominator",
      created_at: "2026-01-01T00:00:00Z",
    } as TaskComment;
    const state = {
      work_items: [
        { id: "a", title: "Count", state: "done" },
        { id: "b", title: "Verify", state: "blocked", depends_on: ["a"] },
      ],
      artifacts: [
        {
          id: "doc",
          title: "Report",
          kind: "artifact",
          revision: 2,
          evidence: "Ledger",
          versions: [{ revision: 1, title: "First draft" }],
          disputes: [{ id: "d", revision: 1, body: "Check totals", resolved_at: null }],
        },
      ],
    } as unknown as TaskSwarmState;
    const v = render(<TaskSharedWork swarm={state} comments={[message]} onJump={onJump} />);
    expect(v.getByText("Depends on Count")).toBeTruthy();
    expect(v.getByText(/1 open dispute/)).toBeTruthy();
    expect(v.getByText(/First draft/)).toBeTruthy();
    expect(v.getByText("Evidence · Ledger")).toBeTruthy();
    fireEvent.click(v.getByText(/Open message/));
    expect(onJump).toHaveBeenCalledWith(message);
  });
});
