// The worked-for row: one collapsible group per contiguous thinking/tool
// run, with the live or settled label on the header.

import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import type { RenderBlock } from "../lib/thread-reducer";
import {
  LivePhaseRow,
  START_WAIT_DELAY_MS,
  WorkedForBlock,
  groupTranscriptEntries,
  viewEntries,
  workPhaseLabel,
} from "./worked-for-block";

const tool = (n: number, start: string, end: string): RenderBlock => ({
  kind: "tool",
  text: "",
  key: `t${n}`,
  tool: { callId: `c${n}`, name: "sh", args: "", executor: "server", status: "done", ts: start, endTs: end },
});

const run = [
  tool(1, "2026-10-15T12:00:00.000Z", "2026-10-15T12:00:03.000Z"),
  tool(2, "2026-10-15T12:00:03.000Z", "2026-10-15T12:00:07.000Z"),
];

describe("WorkedForBlock", () => {
  it("shows the settled label, collapsed by default", () => {
    const html = renderToStaticMarkup(
      <WorkedForBlock run={run} active={false} stopping={false}>
        <span>detail</span>
      </WorkedForBlock>,
    );
    expect(html).toContain("Agent worked for 7s");
    expect(html).not.toContain("step");
    expect(html).not.toContain("detail");
  });

  it("keeps the live label without a step count", () => {
    const html = renderToStaticMarkup(
      <WorkedForBlock run={[run[0]!]} active stopping={false}>
        <span>detail</span>
      </WorkedForBlock>,
    );
    expect(html).toContain("Agent is working");
    expect(html).not.toContain("step");
  });
});

describe("workPhaseLabel and LivePhaseRow", () => {
  const startIso = "2026-10-15T12:00:00.000Z";
  const startMs = Date.parse(startIso);

  it("hides starting phase during the first 5s and never shows 'Starting...'", () => {
    expect(workPhaseLabel("starting", false, startMs, startIso)).toBeNull();
    expect(workPhaseLabel("starting", false, startMs + START_WAIT_DELAY_MS, startIso)).toBeNull();
    expect(
      renderToStaticMarkup(<LivePhaseRow phase="starting" stopping={false} turnStart={new Date().toISOString()} />),
    ).toBe("");
  });

  it("shows 'Waiting for the agent to start' when starting exceeds 5s", () => {
    expect(workPhaseLabel("starting", false, startMs + START_WAIT_DELAY_MS + 1, startIso)).toBe(
      "Waiting for the agent to start",
    );
    const oldStart = new Date(Date.now() - START_WAIT_DELAY_MS - 1000).toISOString();
    const html = renderToStaticMarkup(<LivePhaseRow phase="starting" stopping={false} turnStart={oldStart} />);
    expect(html).toContain("Waiting for the agent to start");
  });

  it("renders recalling_memory, compacting, working with duration, and stopping labels", () => {
    expect(workPhaseLabel("recalling_memory", false, startMs + 2000, startIso)).toBe("Recalling memory");
    expect(workPhaseLabel("compacting", false, startMs + 2000, startIso)).toBe("Compacting context");
    expect(workPhaseLabel("working", false, startMs + 7000, startIso)).toBe("Agent is working 7s");
    expect(workPhaseLabel("starting", true, startMs + 500, startIso)).toBe("Agent is stopping");
    expect(workPhaseLabel(null, false, startMs + 10000, startIso)).toBeNull();
  });
});

describe("groupTranscriptEntries", () => {
  it("folds an active turn's work and prose into one live agent_turn, and keeps settled work + final answer grouped", () => {
    const blocks: RenderBlock[] = [
      { kind: "user", text: "hi", key: "u1", ts: "2026-10-15T12:00:00.000Z" },
      tool(1, "2026-10-15T12:00:01.000Z", "2026-10-15T12:00:02.000Z"),
      { kind: "text", text: "step 1", key: "m1", ts: "2026-10-15T12:00:03.000Z" },
      tool(2, "2026-10-15T12:00:04.000Z", "2026-10-15T12:00:05.000Z"),
      { kind: "text", text: "step 2", key: "m2", ts: "2026-10-15T12:00:06.000Z" },
    ];
    const activeGroups = groupTranscriptEntries(viewEntries(blocks, true), true);
    expect(activeGroups.map((g) => g.kind)).toEqual(["item", "agent_turn"]);
    expect(activeGroups[1]?.kind === "agent_turn" ? activeGroups[1].entries.length : 0).toBe(1);
    expect(activeGroups[1]?.kind === "agent_turn" ? activeGroups[1].active : false).toBe(true);

    const settledGroups = groupTranscriptEntries(viewEntries(blocks, false), false);
    expect(settledGroups.map((g) => g.kind)).toEqual(["item", "agent_turn"]);
    expect(settledGroups[1]?.kind === "agent_turn" ? settledGroups[1].entries.length : 0).toBe(2);
    expect(settledGroups[1]?.kind === "agent_turn" ? settledGroups[1].active : false).toBe(false);
  });

  it("puts each posted delivery message in its own agent_turn group", () => {
    const blocks: RenderBlock[] = [
      { kind: "text", text: "digest 1", key: "p1", ts: "2026-10-15T12:00:00.000Z", posted: true },
      { kind: "text", text: "digest 2", key: "p2", ts: "2026-10-15T13:00:00.000Z", posted: true },
    ];
    const groups = groupTranscriptEntries(viewEntries(blocks, false), false);
    expect(groups.map((g) => g.kind)).toEqual(["agent_turn", "agent_turn"]);
    expect(groups.every((g) => g.kind === "agent_turn" && !g.active)).toBe(true);
  });
});
