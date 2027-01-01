// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { AgentResponsibility } from "./AgentResponsibility";
import { AgentMemoryWorkspace } from "./AgentMemoryWorkspace";
import type { AgentMemoryFile, ProfileRow } from "../org/runtime/runtime-api";
import { makeRoutine } from "./test-fixtures";

const mocks = vi.hoisted(() => ({ pause: vi.fn(), restore: vi.fn(), routines: vi.fn(), people: vi.fn() }));
vi.mock("./agents-store", () => ({ useMemberRoutines: mocks.routines }));
vi.mock("./agents-api", () => ({ pauseMemberRoutine: mocks.pause, resumeMemberRoutine: vi.fn() }));
vi.mock("../../lib/api/spaces", () => ({ listSpaceAccessPeople: mocks.people }));
vi.mock("../org/runtime/runtime-api", () => ({ previousMemoryRevision: mocks.restore }));
vi.mock("../channels/ChannelMentions", () => ({ navigateInternalPath: vi.fn() }));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it("shows only this profile's schedules, leaves other triggers active and uses a separate sponsor", async () => {
  mocks.routines.mockReturnValue([
    { ...makeRoutine({ id: "daily", name: "Daily", enabled: true }), profile_id: "p" },
    { ...makeRoutine({ name: "Other" }), profile_id: "other" },
    { ...makeRoutine({ name: "Default" }), profile_id: null },
  ]);
  mocks.people.mockResolvedValue([{ id: "alice", label: "Alice" }]);
  const onSponsor = vi.fn();
  render(
    <AgentResponsibility
      profile={{ id: "p", allowed_teams: ["Research"] } as ProfileRow}
      defaultProfileId="other"
      isAdmin
      sponsor=""
      onSponsor={onSponsor}
    />,
  );
  fireEvent.keyDown(screen.getByLabelText("Sponsor"), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: "Alice" }));
  expect(onSponsor).toHaveBeenCalledWith("alice");
  expect(screen.queryByText("Other")).toBeNull();
  expect(screen.queryByText("Default")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Pause" }));
  await waitFor(() => expect(mocks.pause).toHaveBeenCalledWith("daily"));
});

it("restores a previous version into an unsaved draft and refuses stale saves", async () => {
  const file = {
    id: "f",
    profile_id: "p",
    path: "MEMORY.md",
    updated_at: "2026-10-10T00:00:00Z",
    content: "Current note",
    title: "Memory",
    updated_by: "user",
  } as AgentMemoryFile;
  mocks.restore.mockResolvedValue({ previous: { ...file, revision: 1, content: "Prior note" } });
  const onSaveFile = vi.fn();
  const props = {
    dreamRuns: [],
    lastDreamAt: null,
    loading: false,
    dreaming: false,
    isAdmin: true,
    onSaveFile,
    onDeleteFile: vi.fn(),
    onDreamNow: vi.fn(),
  };
  const { rerender } = render(<AgentMemoryWorkspace files={[file]} {...props} />);
  fireEvent.click(screen.getByRole("button", { name: "History" }));
  fireEvent.click(await screen.findByRole("button", { name: "Restore to draft" }));
  expect((screen.getByLabelText("Edit MEMORY.md") as HTMLTextAreaElement).value).toBe("Prior note");
  expect(onSaveFile).not.toHaveBeenCalled();
  rerender(
    <AgentMemoryWorkspace
      files={[{ ...file, updated_at: "2026-11-11T00:00:00Z", content: "Changed elsewhere" }]}
      {...props}
    />,
  );
  expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
});
