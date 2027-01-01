// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { AgentMemoryFile } from "../org/runtime/runtime-api";
import { AgentMemoryWorkspace } from "./AgentMemoryWorkspace";

afterEach(cleanup);

function makeFile(overrides: Partial<AgentMemoryFile>): AgentMemoryFile {
  return {
    id: "file-a",
    org_id: "org-1",
    profile_id: "profile-a",
    path: "MEMORY.md",
    title: "Memory",
    content: "Agent A memory content",
    created_at: "2026-12-30T09:00:00Z",
    updated_at: "2026-12-30T10:00:00Z",
    updated_by: "agent",
    ...overrides,
  };
}

describe("AgentMemoryWorkspace", () => {
  it("resets an unsaved draft when activeFile switches to another file ID with the same path", () => {
    const fileA = makeFile({ id: "mem-agent-a", path: "MEMORY.md", content: "Agent A baseline" });
    const fileB = makeFile({ id: "mem-agent-b", path: "MEMORY.md", content: "Agent B baseline" });

    const { rerender } = render(
      <AgentMemoryWorkspace
        files={[fileA]}
        dreamRuns={[]}
        lastDreamAt={null}
        loading={false}
        dreaming={false}
        isAdmin={true}
        onSaveFile={vi.fn()}
        onDeleteFile={vi.fn()}
        onDreamNow={vi.fn()}
      />,
    );

    // Switch to Edit mode and create an unsaved draft on Agent A's MEMORY.md.
    fireEvent.click(screen.getByRole("tab", { name: "Edit" }));
    const textarea = screen.getByLabelText("Edit MEMORY.md") as HTMLTextAreaElement;
    expect(textarea.value).toBe("Agent A baseline");
    fireEvent.change(textarea, { target: { value: "Agent A unsaved secret draft" } });
    expect(textarea.value).toBe("Agent A unsaved secret draft");

    // Live sync for the SAME file ID preserves the local unsaved draft.
    const fileASynced = { ...fileA, content: "Agent A updated remotely" };
    rerender(
      <AgentMemoryWorkspace
        files={[fileASynced]}
        dreamRuns={[]}
        lastDreamAt={null}
        loading={false}
        dreaming={false}
        isAdmin={true}
        onSaveFile={vi.fn()}
        onDeleteFile={vi.fn()}
        onDreamNow={vi.fn()}
      />,
    );
    expect((screen.getByLabelText("Edit MEMORY.md") as HTMLTextAreaElement).value).toBe("Agent A unsaved secret draft");

    // Switching to another agent's MEMORY.md (different id, same path) MUST NOT leak the draft.
    rerender(
      <AgentMemoryWorkspace
        files={[fileB]}
        dreamRuns={[]}
        lastDreamAt={null}
        loading={false}
        dreaming={false}
        isAdmin={true}
        onSaveFile={vi.fn()}
        onDeleteFile={vi.fn()}
        onDreamNow={vi.fn()}
      />,
    );
    expect((screen.getByLabelText("Edit MEMORY.md") as HTMLTextAreaElement).value).toBe("Agent B baseline");
  });
});

it("keeps the original revision when a draft is reopened after a remote edit", () => {
  const original = makeFile({});
  const other = makeFile({ id: "file-b", path: "other.md", content: "Second note" });
  const props = {
    files: [original, other],
    dreamRuns: [],
    lastDreamAt: null,
    loading: false,
    dreaming: false,
    isAdmin: true,
    viewMode: "edit" as const,
    onSaveFile: vi.fn(),
    onDeleteFile: vi.fn(),
    onDreamNow: vi.fn(),
  };
  const { rerender } = render(<AgentMemoryWorkspace {...props} selectedPath={original.path} />);
  fireEvent.change(screen.getByLabelText("Edit MEMORY.md"), { target: { value: "Unsaved draft" } });
  rerender(<AgentMemoryWorkspace {...props} selectedPath={other.path} />);
  expect((screen.getByLabelText("Edit other.md") as HTMLTextAreaElement).value).toBe(other.content);
  const revised = { ...original, updated_at: "2026-12-31T09:00:00Z", content: "Remote edit" };
  rerender(<AgentMemoryWorkspace {...props} files={[revised, other]} selectedPath={original.path} />);
  const editor = screen.getByLabelText("Edit MEMORY.md") as HTMLTextAreaElement;
  expect(editor.value).toBe("Unsaved draft");
  expect(screen.getByText(/changed elsewhere/)).toBeTruthy();
  fireEvent.keyDown(editor, { code: "KeyS", ctrlKey: true });
  expect(props.onSaveFile).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Revert" }));
  expect(editor.value).toBe("Remote edit");
  fireEvent.change(editor, { target: { value: "Revised draft" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(props.onSaveFile).toHaveBeenCalledWith(original.path, "Revised draft", original.title, revised);
});
