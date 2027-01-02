import { swarmDraftRecipients } from "./active-swarms";
import { expect, it } from "vitest";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { AgentSwarm } from "../../lib/api/swarms";
import { activeSwarmRows, templateMembers, swarmDisplayHandle } from "./active-swarms";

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

it("shortens only shared prefixes and keeps roles and ordinals", () => {
  const display = swarmDisplayHandle(["team-ops-builder-1", "team-ops-builder-2"]);
  expect(display("team-ops-builder-2")).toBe("builder-2");
  expect(display("other-builder-2")).toBe("other-builder-2");
  expect(swarmDisplayHandle(["alpha-builder-1", "beta-builder-1"])("alpha-builder-1")).toBe("alpha-builder-1");
});

it("keeps code and email intact when retargeting a message", () => {
  const { handles, text } = swarmDraftRecipients("@builder-1 @tester-1 check `@builder-1` and a@builder-1.example", [
    "builder-1",
  ]);
  expect([...handles]).toEqual(["builder-1", "tester-1"]);
  expect(text).toBe("@tester-1 check `@builder-1` and a@builder-1.example");
});
