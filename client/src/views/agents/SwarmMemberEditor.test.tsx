// @vitest-environment happy-dom
import { useState } from "react";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { getProfile, type ProfileRow } from "../org/runtime/runtime-api";
import { memberInput, SwarmMemberEditor } from "./SwarmMemberEditor";

vi.mock("../org/runtime/runtime-api", () => ({ getProfile: vi.fn() }));
vi.mock("../spaces/editor/CompactMarkdownEditor", () => ({
  CompactMarkdownEditor: ({ value, onChange }: { value: string; onChange: (v: string) => void }) => (
    <textarea aria-label="Agent instructions" value={value} onChange={(e) => onChange(e.target.value)} />
  ),
}));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function Test({ save }: { save: (p: unknown) => void }) {
  const [value, setValue] = useState(memberInput());
  return (
    <SwarmMemberEditor
      id="draft"
      value={value}
      existing={false}
      onChange={(p) => {
        save(p);
        setValue(p);
      }}
      modelChoices={[]}
      integrations={[{ label: "Docs", value: "docs" }]}
    />
  );
}
it("keeps the role, model and tools in the new template member draft", () => {
  const save = vi.fn();
  render(<Test save={save} />);
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "QA Tester" } });
  fireEvent.change(screen.getByLabelText("Model"), { target: { value: "model-a" } });
  fireEvent.change(screen.getByLabelText("Agent instructions"), { target: { value: "Check the work." } });
  fireEvent.change(screen.getByLabelText("MCP integrations"), { target: { value: "selected" } });
  fireEvent.click(screen.getByLabelText("Docs"));
  fireEvent.click(screen.getByLabelText("Machine"));
  expect(save.mock.lastCall?.[0]).toMatchObject({
    slug: "qa-tester",
    session_mode: "per_task",
    available_in_work: false,
    model_route: "model-a",
    system_prompt: "Check the work.",
    mcp_policy: { mode: "selected", integrations: ["docs"], include_machine_tools: false },
  });
  expect(getProfile).not.toHaveBeenCalled();
});
it("refuses to edit a global profile as an existing template member", async () => {
  vi.mocked(getProfile).mockResolvedValue({ id: "a", label: "Global" } as ProfileRow);
  render(
    <SwarmMemberEditor
      id="a"
      existing
      templateId="team-swarm"
      onChange={vi.fn()}
      modelChoices={[]}
      integrations={[]}
    />,
  );
  await screen.findByText(/Could not load/);
  expect(screen.queryByLabelText("Name")).toBeNull();
});
