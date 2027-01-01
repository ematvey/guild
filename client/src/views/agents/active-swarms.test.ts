import { expect, it } from "vitest";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { AgentSwarm } from "../../lib/api/swarms";
import { activeSwarmRows, templateMembers } from "./active-swarms";

it("keeps a linked direct conversation distinct from its task's own peers", () => {
  const template = {
    participants: [{ id: "a" }, { id: "a" }],
    instances: [
      { id: "run", task_id: "task", slug: "pair-1", posts: [], peers: [{ working: false }, { working: true }] },
    ],
  } as unknown as AgentSwarm;
  const task = {
    id: "task",
    assignee_type: "swarm",
    swarm_instance_slug: "pair-2",
    swarm_total: 3,
    swarm_working: 2,
  } as ChannelTask;
  const rows = activeSwarmRows([template], [task, { ...task, assignee_type: "profile" }]);
  expect(rows.map((r) => [r.route, r.working, r.total])).toEqual([
    ["run:run", 1, 2],
    ["task:task", 2, 3],
  ]);
  expect(templateMembers(template)).toHaveLength(1);
});
