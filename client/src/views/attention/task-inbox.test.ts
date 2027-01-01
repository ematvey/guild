import { describe, expect, it } from "vitest";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import { taskInboxItems } from "./task-inbox";

describe("Task responsibility", () => {
  it("routes open questions, blocks and review independently of the executor", () => {
    const task = {
      id: "task",
      status: "needs_review",
      owner_user_id: "alice",
      reviewer_user_id: "bob",
      assignee_type: "swarm",
      assignee_id: "analysts",
      open_decisions: [{ assignment_id: "a", comment_id: "c" }],
    } as ChannelTask;
    expect(taskInboxItems(task, "alice").map((item) => item.key)).toEqual(["decision:task:a:c"]);
    expect(taskInboxItems(task, "bob").map((item) => item.key)).toEqual(["task:task"]);
    expect(taskInboxItems(task, "carol")).toEqual([]);
    const moved = { ...task, status: "blocked", owner_user_id: "carol" };
    expect(taskInboxItems(moved, "alice")).toEqual([]);
    expect(taskInboxItems(moved, "carol")).toHaveLength(2);
    expect(taskInboxItems({ ...moved, owner_user_id: undefined }, "alice")).toHaveLength(2);
  });
});
