import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { AgentRow } from "../../../../control-center/src/agents/AgentsDirectory";
import type { Agent } from "./agents-api";
import { makeAgent } from "./test-fixtures";

const agent: Agent = makeAgent({
  owner_label: "Owner",
  name: "Researcher",
  description: "Finds primary sources and summarizes them.",
  model_alias: "Auto",
  tools: ["read_file"],
  created_at: "2026-10-22T10:00:00.000Z",
  updated_at: "2026-10-22T10:00:00.000Z",
});

describe("agent description", () => {
  it("renders the description on the directory row", () => {
    const html = renderToStaticMarkup(
      <AgentRow agent={agent} onNavigate={() => {}} />,
    );
    expect(html).toContain("Finds primary sources and summarizes them.");
  });

  it("renders no description element when the description is empty", () => {
    const html = renderToStaticMarkup(
      <AgentRow agent={{ ...agent, description: "" }} onNavigate={() => {}} />,
    );
    expect(html).not.toContain("line-clamp-2");
  });
});
