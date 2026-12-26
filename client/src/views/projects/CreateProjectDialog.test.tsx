// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import * as foldersApi from "../../lib/api/folders";
import * as machinesApi from "../../lib/api/machines";
import * as projectsApi from "../../lib/api/projects";
import type { Project } from "../../lib/api/projects";
import type { SpaceSummary } from "../../lib/api/spaces";
import { applyMachineList } from "../../lib/machines-store";
import { applySpaceList } from "../spaces/spaces-store";
import { CreateProjectDialog } from "./CreateProjectDialog";

function makeSpace(id: string, name: string): SpaceSummary {
  return {
    id,
    org_id: "o",
    name,
    description: "",
    visibility: "private",
    kind: "standalone",
    owner_user_id: "u",
    owner_label: "Alice",
    document_count: 1,
    indexing_count: 0,
    failed_count: 0,
    total_size_bytes: 0,
    access_level: "owner",
    can_edit: true,
    can_delete: true,
    agent_writable: true,
    created_at: "2026-11-01T00:00:00Z",
    updated_at: "2026-11-01T00:00:00Z",
  };
}

function makeMachine(roots: { id: string; label: string; folder: string }[]) {
  return {
    machine_id: "machine-alice",
    name: "WORKSTATION-A",
    os: "linux",
    first_connected_at: "2026-11-01T00:00:00Z",
    last_connected_at: "2026-11-01T00:00:00Z",
    last_seen_at: "2026-11-01T00:00:00Z",
    connected: true,
    roots: roots.map((root) => ({ ...root, created_at: "2026-11-01T00:00:00Z" })),
  };
}

function makeCreatedProject(name: string): Project {
  return {
    id: "018f0b7c-0000-7000-8000-000000000099",
    name,
    folder: "",
    machine_id: "",
    machine_label: null,
    access_level: "owner",
    can_manage: true,
    created_at: "2026-11-01T00:00:00Z",
  };
}

afterEach(() => {
  cleanup();
  applySpaceList([]);
  applyMachineList([]);
  vi.restoreAllMocks();
});

describe("CreateProjectDialog", () => {
  it("explains the difference between a Space and a local folder", () => {
    applySpaceList([], false);
    applyMachineList([]);

    render(<CreateProjectDialog open onOpenChange={() => {}} />);

    expect(screen.getByText(/Searchable knowledge stored on Guild/)).toBeDefined();
    expect(screen.getByText(/A folder on your own device/)).toBeDefined();
    expect(screen.getByText("On Guild")).toBeDefined();
    expect(screen.getByText("On your device")).toBeDefined();
  });

  it("creates a project with a selected Space and an existing local folder", async () => {
    const spaceId = "018f0b7c-0000-7000-8000-000000000061";
    const rootId = "018f0b7c-0000-7000-8000-000000000062";
    applySpaceList([makeSpace(spaceId, "Discovery Space")], true);
    applyMachineList([makeMachine([{ id: rootId, label: "Alice Root", folder: "/home/alice/root" }])]);
    const createProjectSpy = vi
      .spyOn(projectsApi, "createProject")
      .mockResolvedValue(makeCreatedProject("Both Project"));

    render(<CreateProjectDialog open onOpenChange={() => {}} />);

    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Both Project" } });
    fireEvent.click(screen.getByRole("button", { name: /Discovery Space/ }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Local folder" }));
    fireEvent.click(screen.getByRole("button", { name: /Alice Root/ }));
    fireEvent.click(screen.getByRole("button", { name: "Create project" }));

    await waitFor(() =>
      expect(createProjectSpy).toHaveBeenCalledWith({
        name: "Both Project",
        space_ids: [spaceId],
        local_folder_root_ids: [rootId],
      }),
    );
  });

  it("creates a folder-only project and adds a new local folder inline", async () => {
    const rootId = "018f0b7c-0000-7000-8000-000000000063";
    applySpaceList([], false);
    applyMachineList([makeMachine([])]);
    vi.spyOn(foldersApi, "remoteHome").mockResolvedValue("/home/alice");
    vi.spyOn(foldersApi, "listRemoteDir").mockImplementation(async (_machineId, path) =>
      path.replace(/\/+$/, "").endsWith("/work") ? [] : [{ name: "work", is_dir: true }],
    );
    vi.spyOn(machinesApi, "addMachineRoot").mockResolvedValue({
      root: {
        id: rootId,
        label: "work",
        folder: "/home/alice/work/",
        created_at: "2026-11-01T00:00:00Z",
      },
      machine: makeMachine([{ id: rootId, label: "work", folder: "/home/alice/work/" }]),
    });
    const createProjectSpy = vi
      .spyOn(projectsApi, "createProject")
      .mockResolvedValue(makeCreatedProject("Folder Only"));

    render(<CreateProjectDialog open onOpenChange={() => {}} />);

    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Folder Only" } });
    fireEvent.click(screen.getByRole("checkbox", { name: "Local folder" }));
    fireEvent.click(screen.getByRole("button", { name: /New folder/ }));
    await waitFor(() => expect(screen.getByText("work")).toBeDefined());
    fireEvent.click(screen.getByText("work"));
    await waitFor(() => expect(screen.getByText("Empty folder.")).toBeDefined());
    fireEvent.click(screen.getByRole("button", { name: /Add folder/ }));

    await waitFor(() => expect(machinesApi.addMachineRoot).toHaveBeenCalledWith("machine-alice", "/home/alice/work/"));
    await waitFor(() => expect(screen.getByRole("button", { name: /work/ })).toBeDefined());
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Create project" }));
    });

    await waitFor(() =>
      expect(createProjectSpy).toHaveBeenCalledWith({
        name: "Folder Only",
        space_ids: [],
        local_folder_root_ids: [rootId],
      }),
    );
  });
});
