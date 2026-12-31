// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import type { WorkProfile } from "@guild/wire/rest";
import { ColumnWorkflowDialog, type BoardStatusWithWorkflow } from "./ColumnWorkflowDialog";

const mockUpsertBoardStatus = vi.fn();
const mockUpsertBoardStatusByBoard = vi.fn();
const mockListBoardStatusesByBoard = vi.fn();

vi.mock("../../lib/api/channel-tasks", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/channel-tasks")>(
    "../../lib/api/channel-tasks",
  );
  return {
    ...actual,
    upsertBoardStatus: (...args: unknown[]) => mockUpsertBoardStatus(...args),
  };
});

vi.mock("../../lib/api/boards", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/boards")>(
    "../../lib/api/boards",
  );
  return {
    ...actual,
    upsertBoardStatusByBoard: (...args: unknown[]) => mockUpsertBoardStatusByBoard(...args),
    listBoardStatusesByBoard: (...args: unknown[]) => mockListBoardStatusesByBoard(...args),
  };
});

vi.mock("../spaces/editor/CompactMarkdownEditor", () => ({
  CompactMarkdownEditor: ({
    value,
    onChange,
    ariaLabel,
  }: {
    value: string;
    onChange: (md: string) => void;
    ariaLabel?: string;
  }) => (
    <textarea
      data-testid="compact-md-editor"
      aria-label={ariaLabel}
      value={value}
      onChange={(e) => onChange(e.target.value)}
    />
  ),
}));

afterEach(() => {
  cleanup();
  mockUpsertBoardStatus.mockReset();
  mockUpsertBoardStatusByBoard.mockReset();
  mockListBoardStatusesByBoard.mockReset();
});

const PROFILES = [
  {
    id: "prof-1",
    slug: "researcher",
    label: "Researcher",
    description: "",
  },
] as unknown as WorkProfile[];

function makeColumn(overrides: Partial<BoardStatusWithWorkflow> = {}): BoardStatusWithWorkflow {
  return {
    slug: "in_progress",
    label: "In Progress",
    color: "blue",
    position: 2000,
    description: "Work in flight",
    listener_profile_ids: [],
    listeners: [],
    workflow_rules: [],
    ...overrides,
  };
}

describe("ColumnWorkflowDialog", () => {
  it("preserves unsaved edits when background WS updates pass a fresh column object", () => {
    const col1 = makeColumn();
    const { getByLabelText, rerender } = render(
      <ColumnWorkflowDialog
        open
        onOpenChange={() => {}}
        boardId="board-1"
        column={col1}
        allColumns={[{ slug: "in_progress", label: "In Progress" }]}
        profiles={PROFILES}
        onSaved={() => {}}
        onOpenBoardSettings={() => {}}
      />,
    );

    const nameInput = getByLabelText("Column name") as HTMLTextAreaElement;
    fireEvent.change(nameInput, { target: { value: "Active Work" } });
    expect(nameInput.value).toBe("Active Work");

    // Simulate background WS tasksRevision re-fetching boardStatuses with a new object reference.
    rerender(
      <ColumnWorkflowDialog
        open
        onOpenChange={() => {}}
        boardId="board-1"
        column={makeColumn({ label: "In Progress" })}
        allColumns={[{ slug: "in_progress", label: "In Progress" }]}
        profiles={PROFILES}
        onSaved={() => {}}
        onOpenBoardSettings={() => {}}
      />,
    );

    expect(nameInput.value).toBe("Active Work");
  });

  it("uses CompactMarkdownEditor for rule instructions and saves via upsertBoardStatusByBoard when boardId is set", async () => {
    const updated = [makeColumn({ label: "Active" })];
    mockUpsertBoardStatusByBoard.mockResolvedValue(updated[0]);
    mockListBoardStatusesByBoard.mockResolvedValue(updated);
    const onSaved = vi.fn();

    const { getByLabelText, getByRole, getByTestId } = render(
      <ColumnWorkflowDialog
        open
        onOpenChange={() => {}}
        boardId="board-1"
        column={makeColumn()}
        allColumns={[{ slug: "in_progress", label: "In Progress" }]}
        profiles={PROFILES}
        onSaved={onSaved}
        onOpenBoardSettings={() => {}}
      />,
    );

    fireEvent.click(getByRole("button", { name: /add rule/i }));
    const editor = getByTestId("compact-md-editor") as HTMLTextAreaElement;
    fireEvent.change(editor, { target: { value: "**Always** verify tests" } });

    const nameInput = getByLabelText("Column name") as HTMLTextAreaElement;
    fireEvent.change(nameInput, { target: { value: "Active" } });

    fireEvent.click(getByRole("button", { name: /^save$/i }));

    await waitFor(() => {
      expect(mockUpsertBoardStatusByBoard).toHaveBeenCalledTimes(1);
    });
    expect(mockUpsertBoardStatusByBoard).toHaveBeenCalledWith(
      "board-1",
      "in_progress",
      expect.objectContaining({
        label: "Active",
        workflow_rules: expect.arrayContaining([
          expect.objectContaining({
            instructions: "**Always** verify tests",
          }),
        ]),
      }),
    );
    expect(mockUpsertBoardStatus).not.toHaveBeenCalled();
    expect(onSaved).toHaveBeenCalledWith(updated);
  });
});
