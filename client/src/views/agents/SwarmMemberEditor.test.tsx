// @vitest-environment happy-dom
import { useState } from "react";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { SwarmProfileSummary } from "../../lib/api/swarms";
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

function NewMemberHarness({ save }: { save: (p: unknown) => void }) {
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
      modelChoices={[{ value: "model-a", label: "Model A" }]}
      integrations={[{ label: "Docs", value: "docs" }]}
    />
  );
}

it("keeps the role, handle, instructions, and switch tools in the new template member draft", () => {
  const save = vi.fn();
  render(<NewMemberHarness save={save} />);
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "QA Tester" } });
  fireEvent.change(screen.getByLabelText("Agent instructions"), { target: { value: "Check the work." } });
  fireEvent.click(screen.getByRole("switch", { name: "Machine" }));
  expect(save.mock.lastCall?.[0]).toMatchObject({
    slug: "qa-tester",
    session_mode: "per_task",
    available_in_work: false,
    system_prompt: "Check the work.",
    mcp_policy: { mode: "all_allowed", include_machine_tools: false },
  });
  expect(getProfile).not.toHaveBeenCalled();
});

it("loads hydrated swarm member immediately without fetching getProfile and allows editing its handle", () => {
  const save = vi.fn();
  const initial: SwarmProfileSummary = {
    id: "m1",
    swarm_id: "team-swarm",
    slug: "research-lead",
    label: "Research Lead",
    role_summary: "Plans workflow",
    runtime_kind: "external_harness",
    harness: "agy",
    external_harness: "agy",
    model_route: "gemini-4-neon",
    system_prompt: "Lead the research swarm.",
    mcp_policy: { mode: "all_allowed", include_machine_tools: true, include_space_tools: true },
  };
  render(
    <SwarmMemberEditor
      id="m1"
      existing
      templateId="team-swarm"
      initial={initial}
      onChange={save}
      modelChoices={[]}
      integrations={[]}
    />,
  );
  expect(getProfile).not.toHaveBeenCalled();
  const handleInput = screen.getByLabelText("Handle") as HTMLInputElement;
  expect(handleInput.disabled).toBe(false);
  expect(handleInput.value).toBe("research-lead");
  fireEvent.change(handleInput, { target: { value: "lead" } });
  expect(save.mock.lastCall?.[0]).toMatchObject({ slug: "lead", label: "Research Lead" });
});

it("refuses to edit a global profile as an existing template member when falling back to getProfile", async () => {
  vi.mocked(getProfile).mockResolvedValue({ id: "a", label: "Global" } as ProfileRow);
  render(
    <SwarmMemberEditor
      id="a"
      existing
      templateId="team-swarm"
      onChange={() => {}}
      modelChoices={[]}
      integrations={[]}
    />,
  );
  expect(await screen.findByText(/Could not load this agent/i)).toBeTruthy();
});
