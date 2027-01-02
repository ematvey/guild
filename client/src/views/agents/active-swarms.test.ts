import { expect, it } from "vitest";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { AgentSwarm } from "../../lib/api/swarms";
import {
  formatTurnElapsed,
  splitMiddleDrop,
  swarmDraftRecipients,
  activeSwarmRows,
  templateMembers,
  swarmDisplayHandle,
} from "./active-swarms";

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
  const { handles, text } = swarmDraftRecipients(
    "@builder-1 @tester-1 check `@builder-1` and a@builder-1.example.com",
    ["builder-1"],
  );
  expect([...handles]).toEqual(["builder-1", "tester-1"]);
  expect(text).toBe("@tester-1 check `@builder-1` and a@builder-1.example.com");
});

it("drops the middle of large messages without splitting fenced code blocks", () => {
  const short = "Line 1\nLine 2\nLine 3";
  expect(splitMiddleDrop(short)).toBeNull();

  const longWithFence = [
    "Live cutover completed on :8080.",
    "",
    "```sql",
    "SELECT 1;",
    "SELECT 2;",
    "SELECT 3;",
    "SELECT 4;",
    "SELECT 5;",
    "SELECT 6;",
    "SELECT 7;",
    "SELECT 8;",
    "```",
    "",
    "All 18 queries matched checks/parity-report.md (e812a50).",
  ].join("\n");
  const folded = splitMiddleDrop(longWithFence);
  expect(folded).not.toBeNull();
  expect(folded?.head).toBe("Live cutover completed on :8080.");
  expect(folded?.tail).toBe("All 18 queries matched checks/parity-report.md (e812a50).");
  expect(folded?.omittedLines).toBeGreaterThanOrEqual(10);
});

it("formats live turn elapsed duration concisely", () => {
  const base = Date.parse("2027-01-02T10:00:00Z");
  expect(formatTurnElapsed("2027-01-02T09:59:30Z", base)).toBe("<1m");
  expect(formatTurnElapsed("2027-01-02T09:57:00Z", base)).toBe("3m");
  expect(formatTurnElapsed("2027-01-02T08:45:00Z", base)).toBe("1h 15m");
  expect(formatTurnElapsed(null, base)).toBe("");
});

it("includes ad-hoc and template-detached direct instances alongside template instances without duplicates", () => {
  const template = {
    id: "tpl-1",
    label: "Review",
    team_name: "Core",
    participants: [],
    instances: [
      {
        id: "inst-tpl",
        swarm_id: "tpl-1",
        slug: "review-1",
        label: "Review Run",
        posts: [],
        peers: [{ working: true, status: "working" }],
      },
    ],
  } as unknown as AgentSwarm;
  const directInstances = [
    {
      id: "inst-tpl",
      swarm_id: "tpl-1",
      slug: "review-1",
      label: "Review Run",
      posts: [],
      peers: [{ working: true, status: "working" }],
    },
    {
      id: "inst-adhoc",
      slug: "triage",
      label: "Ad-Hoc Triage",
      personal: true,
      posts: [],
      peers: [{ working: false, status: "idle" }],
    },
  ] as unknown as AgentSwarm["instances"];
  const rows = activeSwarmRows([template], [], directInstances);
  expect(rows.map((r) => [r.route, r.slug, r.personal])).toEqual([
    ["run:inst-tpl", "Review Run", false],
    ["run:inst-adhoc", "Ad-Hoc Triage", true],
  ]);
});
