import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import type { ThreadProvenance } from "../thread/provenance";
import { ChildThreadHeader } from "./ChildThreadHeader";

const subagentProvenance: ThreadProvenance = {
  task: {
    id: "task-4",
    identifier: "RES-4",
    title: "Benchmark memory footprints",
    channelId: "ch-1",
    projectId: null,
  },
  ancestors: [{ chatId: "swarm-chat", label: "research-swarm-3" }],
  currentLabel: "research-lead-4",
  subtitle: null,
};

describe("ChildThreadHeader", () => {
  it("renders a slash-separated hierarchy with task, ancestor, and current slug", () => {
    const html = renderToStaticMarkup(
      <ChildThreadHeader provenance={subagentProvenance} onOpenChat={() => {}} onOpenTask={() => {}} />,
    );
    expect(html).toContain("RES-4");
    expect(html).toContain("Benchmark memory footprints");
    expect(html).toContain("research-swarm-3");
    expect(html).toContain("research-lead-4");
    expect(html).toContain("/");
    // No redundant status text or back arrow label.
    expect(html).not.toContain("Running");
    expect(html).not.toContain("Succeeded");
  });

  it("renders optional distinct subtitle only when provided", () => {
    const html = renderToStaticMarkup(
      <ChildThreadHeader
        provenance={{ ...subagentProvenance, subtitle: "Q3 revenue analysis" }}
        onOpenChat={() => {}}
      />,
    );
    expect(html).toContain("Q3 revenue analysis");
  });

  it("renders board segment before task when board is present", () => {
    const html = renderToStaticMarkup(
      <ChildThreadHeader
        provenance={{
          ...subagentProvenance,
          board: { id: "board-1", boardKey: "RES", name: "Research" },
        }}
        onOpenChat={() => {}}
        onOpenBoard={() => {}}
        onOpenTask={() => {}}
      />,
    );
    const boardIdx = html.indexOf(">RES<");
    const taskIdx = html.indexOf(">RES-4<");
    expect(boardIdx).toBeGreaterThan(-1);
    expect(taskIdx).toBeGreaterThan(boardIdx);
    expect(html).toContain('aria-label="Open board RES: Research"');
  });

  it("renders a clickable swarm root without nesting under board or task", () => {
    const html = renderToStaticMarkup(
      <ChildThreadHeader
        provenance={{
          board: { id: "board-1", boardKey: "EVAL", name: "Eval" },
          task: {
            id: "task-2",
            identifier: "EVAL-2",
            title: "Cutover",
            channelId: null,
            projectId: null,
          },
          swarm: { id: "inst-2", slug: "eval-guild-swarm-2", label: "Eval Swarm" },
          ancestors: [],
          currentLabel: "operator-1",
          subtitle: null,
        }}
        onOpenChat={() => {}}
        onOpenSwarm={() => {}}
      />,
    );
    expect(html).toContain("<button");
    expect(html).toContain('aria-label="Open swarm eval-guild-swarm-2"');
    expect(html).toContain("eval-guild-swarm-2");
    expect(html).toContain("operator-1");
    expect(html).not.toContain("EVAL-2");
  });

  it("renders nothing when provenance is empty or null", () => {
    expect(
      renderToStaticMarkup(
        <ChildThreadHeader
          provenance={{ task: null, ancestors: [], currentLabel: "Plain chat", subtitle: null }}
          onOpenChat={() => {}}
        />,
      ),
    ).toBe("");
    expect(renderToStaticMarkup(<ChildThreadHeader provenance={null} onOpenChat={() => {}} />)).toBe("");
  });
});
