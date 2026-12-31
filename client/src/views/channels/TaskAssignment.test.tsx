// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { createTask, type TaskSwarmState } from "../../lib/api/channel-tasks";
import type { AgentSwarm } from "../../lib/api/swarms";
import { setSyncedSwarms } from "../../lib/workspace-sync-store";
import { ChannelBoardView } from "./ChannelBoardView";
import { TaskSharedWork } from "./TaskSharedWork";

vi.mock("../../lib/api/channel-tasks", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/api/channel-tasks")>()),
  createTask: vi.fn().mockResolvedValue({ id: "new" }),
}));
const swarm = { id: "research", label: "Research" } as AgentSwarm;
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  setSyncedSwarms([]);
});
describe("Task swarm choices", () => {
  it("assigns a swarm on quick add and clears the selection on the next task", async () => {
    setSyncedSwarms([swarm]);
    const v = render(<ChannelBoardView tasks={[]} loaded onSelectTask={vi.fn()} />);
    const title = v.getByLabelText("New task in Queued");
    fireEvent.change(title, { target: { value: "Check counts" } });
    fireEvent.pointerDown(v.getByLabelText("Assign new task"), { button: 0, ctrlKey: false });
    fireEvent.click(await v.findByText("Research"));
    fireEvent.submit(title.closest("form")!);
    await waitFor(() =>
      expect(createTask).toHaveBeenCalledWith({
        title: "Check counts",
        status: "queued",
        assignee_type: "swarm",
        assignee_id: "research",
      }),
    );
    await waitFor(() => expect((title as HTMLInputElement).value).toBe(""));
    fireEvent.change(title, { target: { value: "New task" } });
    fireEvent.submit(title.closest("form")!);
    expect(createTask).toHaveBeenLastCalledWith({ title: "New task", status: "queued" });
  });
  it("exposes dependencies, revision evidence and disputes", () => {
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
    const v = render(<TaskSharedWork swarm={state} />);
    expect(v.getByText("Depends on Count")).toBeTruthy();
    expect(v.getByText(/1 open dispute/)).toBeTruthy();
    expect(v.getByText(/First draft/)).toBeTruthy();
    expect(v.getByText("Evidence · Ledger")).toBeTruthy();
    expect(v.queryByText("Agent activity")).toBeNull();
  });
});
