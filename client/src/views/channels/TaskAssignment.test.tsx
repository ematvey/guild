// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { createTask } from "../../lib/api/channel-tasks";
import type { AgentSwarm } from "../../lib/api/swarms";
import { setSyncedSwarms } from "../../lib/workspace-sync-store";
import { ChannelBoardView } from "./ChannelBoardView";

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
});
