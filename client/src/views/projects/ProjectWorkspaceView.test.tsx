// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import * as chatsApi from "../../lib/api/chats";
import * as foldersApi from "../../lib/api/folders";
import * as machinesApi from "../../lib/api/machines";
import * as projectsApi from "../../lib/api/projects";
import * as spacesApi from "../../lib/api/spaces";
import type { ChatSummary } from "../../lib/api/chats";
import type { Project } from "../../lib/api/projects";
import type { SpaceSummary } from "../../lib/api/spaces";
import { applyMachineList } from "../../lib/machines-store";
import { applySpaceList } from "../spaces/spaces-store";
import {
  applyArchivedChatList,
  applyChatList,
  archivedProjectsStore,
  projectsStore,
  resetChatStores,
} from "../thread/chat-stores";
import { ProjectWorkspaceView } from "./ProjectWorkspaceView";

function makeProject(id: string, overrides: Partial<Project> = {}): Project {
  return {
    id,
    name: "Roadmap",
    folder: "",
    machine_id: "",
    machine_label: null,
    access_level: "owner",
    can_manage: true,
    created_at: "2026-11-01T00:00:00Z",
    ...overrides,
  };
}

function makeChat(id: string, projectId: string, at: string): ChatSummary {
  return {
    id,
    org_id: "o",
    user_id: "u",
    title: `Chat ${id}`,
    project_id: projectId,
    created_at: at,
    last_activity_at: at,
    generating: false,
    unread: false,
    working: false,
    blocked: false,
    machine_online: false,
    type: "user",
    archived: false,
    deleted: false,
  } as ChatSummary;
}

afterEach(() => {
  cleanup();
  resetChatStores();
  applySpaceList([]);
  applyMachineList([]);
  vi.restoreAllMocks();
});

describe("ProjectWorkspaceView", () => {
  it("renders linked spaces from socket-pushed project state and updates live without HTTP refetches", () => {
    const listSpacesSpy = vi.spyOn(projectsApi, "listProjectSpaces");
    const projectId = "018f0b7c-0000-7000-8000-000000000010";
    const spaceId = "018f0b7c-0000-7000-8000-000000000020";

    projectsStore.set([
      makeProject(projectId, {
        linked_space_count: 1,
        linked_spaces: [
          {
            space_id: spaceId,
            name: "Initial Space",
            visibility: "private",
            document_count: 2,
            can_edit: true,
            agent_writable: true,
            created_at: "2026-11-01T00:00:00Z",
          },
        ],
      }),
    ]);
    archivedProjectsStore.set([]);
    applyChatList([]);

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    expect(screen.getByText("Initial Space")).toBeDefined();
    expect(screen.getByText("2 docs")).toBeDefined();
    expect(listSpacesSpy).not.toHaveBeenCalled();

    // Simulate a pushed project_list ServerFrame after the linked Space is renamed and gets a new doc.
    act(() => {
      projectsStore.set([
        makeProject(projectId, {
          linked_space_count: 1,
          linked_spaces: [
            {
              space_id: spaceId,
              name: "Renamed Space",
              visibility: "private",
              document_count: 5,
              can_edit: true,
              agent_writable: true,
              created_at: "2026-11-01T00:00:00Z",
            },
          ],
        }),
      ]);
    });

    expect(screen.getByText("Renamed Space")).toBeDefined();
    expect(screen.getByText("5 docs")).toBeDefined();
    expect(listSpacesSpy).not.toHaveBeenCalled();
  });

  it("renders local folder links with paths for the owner and a stub for other members", () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000011";
    projectsStore.set([
      makeProject(projectId, {
        local_folder_count: 2,
        local_folders: [
          {
            root_id: "018f0b7c-0000-7000-8000-000000000021",
            owner_user_id: "018f0b7c-0000-7000-8000-000000000031",
            owner_label: "alice@example.com",
            label: "Alice Work",
            mine: true,
            folder: "/home/alice/work",
            machine_id: "machine-alice",
            machine_name: "WORKSTATION-A",
            created_at: "2026-11-01T00:00:00Z",
          },
          {
            root_id: "018f0b7c-0000-7000-8000-000000000022",
            owner_user_id: "018f0b7c-0000-7000-8000-000000000032",
            owner_label: "Bob",
            label: "Bob Notes",
            mine: false,
            created_at: "2026-11-01T00:00:00Z",
          },
        ],
      }),
    ]);
    archivedProjectsStore.set([]);
    applyChatList([]);

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    expect(screen.getByText("Alice Work")).toBeDefined();
    expect(screen.getByText("WORKSTATION-A · /home/alice/work")).toBeDefined();
    expect(screen.getByText("Bob Notes")).toBeDefined();
    expect(screen.getByText("On Bob's machine")).toBeDefined();
    expect(screen.queryByText(/Bob Notes's/)).toBeNull();
    // Project owner (can_manage=true) can unlink collaborator folders too.
    expect(screen.getByRole("button", { name: "Unlink Bob Notes" })).toBeDefined();
  });

  it("hides unlink on another member's folder for non-manager collaborators", () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000019";
    projectsStore.set([
      makeProject(projectId, {
        access_level: "read",
        can_manage: false,
        local_folder_count: 1,
        local_folders: [
          {
            root_id: "018f0b7c-0000-7000-8000-000000000029",
            owner_user_id: "018f0b7c-0000-7000-8000-000000000031",
            owner_label: "Alice",
            label: "Alice Work",
            mine: false,
            created_at: "2026-11-01T00:00:00Z",
          },
        ],
      }),
    ]);
    archivedProjectsStore.set([]);
    applyChatList([]);

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    expect(screen.getByText("On Alice's machine")).toBeDefined();
    expect(screen.queryByRole("button", { name: "Unlink Alice Work" })).toBeNull();
  });

  it("adds a new local folder on a connected device and links it to the project", async () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000012";
    const rootId = "018f0b7c-0000-7000-8000-000000000023";
    const machine = {
      machine_id: "machine-alice",
      name: "WORKSTATION-A",
      os: "linux",
      first_connected_at: "2026-11-01T00:00:00Z",
      last_connected_at: "2026-11-01T00:00:00Z",
      last_seen_at: "2026-11-01T00:00:00Z",
      connected: true,
      roots: [],
    };
    projectsStore.set([makeProject(projectId, { name: "New Folder Project", linked_spaces: [] })]);
    archivedProjectsStore.set([]);
    applyChatList([]);
    applyMachineList([machine]);

    vi.spyOn(foldersApi, "remoteHome").mockResolvedValue("/home/alice");
    vi.spyOn(foldersApi, "listRemoteDir").mockImplementation(async (_machineId, path) =>
      path.replace(/\/+$/, "").endsWith("/work") ? [] : [{ name: "work", is_dir: true }],
    );
    const addRootSpy = vi.spyOn(machinesApi, "addMachineRoot").mockResolvedValue({
      root: {
        id: rootId,
        label: "work",
        folder: "/home/alice/work/",
        created_at: "2026-11-01T00:00:00Z",
      },
      machine: { ...machine, roots: [] },
    });
    const linkFolderSpy = vi.spyOn(projectsApi, "linkProjectLocalFolder").mockResolvedValue({
      root_id: rootId,
      owner_user_id: "018f0b7c-0000-7000-8000-000000000031",
      owner_label: "Alice",
      label: "work",
      mine: true,
      folder: "/home/alice/work/",
      machine_id: machine.machine_id,
      machine_name: machine.name,
      created_at: "2026-11-01T00:00:00Z",
    });

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    fireEvent.pointerDown(screen.getByRole("button", { name: /Link folder/i }));
    fireEvent.click(screen.getByRole("menuitem", { name: /New folder/ }));
    await waitFor(() => expect(screen.getByText("work")).toBeDefined());
    fireEvent.click(screen.getByText("work"));
    await waitFor(() => expect(screen.getByText("Empty folder.")).toBeDefined());
    fireEvent.click(screen.getByRole("button", { name: /Add folder/i }));

    await waitFor(() => expect(addRootSpy).toHaveBeenCalledWith("machine-alice", "/home/alice/work/"));
    await waitFor(() => expect(linkFolderSpy).toHaveBeenCalledWith(projectId, rootId));
    expect(await screen.findByText("WORKSTATION-A · /home/alice/work/")).toBeDefined();
  });

  it("allows loading older active chats in an archived project", async () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000030";
    const listPageSpy = vi.spyOn(chatsApi, "listChatsPage").mockResolvedValueOnce({
      chats: [makeChat("c-old", projectId, "2026-10-01T00:00:00Z")],
      hasMore: false,
      nextCursor: null,
    });

    projectsStore.set([]);
    archivedProjectsStore.set([makeProject(projectId, { name: "Archived Proj" })]);
    applyChatList([makeChat("c-1", projectId, "2026-11-01T00:00:00Z")], {
      projectHasMore: [projectId],
    });

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    const showMore = screen.getByRole("button", { name: "Show more" });
    await act(async () => {
      fireEvent.click(showMore);
    });

    expect(listPageSpy).toHaveBeenCalledWith({
      projectId,
      limit: 20,
      beforeActivity: "2026-11-01T00:00:00Z",
      beforeId: "c-1",
    });
    expect(screen.getByText("Chat c-old")).toBeDefined();
  });

  it("drives the Link space picker from the live Spaces store without HTTP listSpaces fetches", () => {
    const listSpacesSpy = vi.spyOn(spacesApi, "listSpaces");
    const projectId = "018f0b7c-0000-7000-8000-000000000040";
    const makeSpace = (id: string, name: string): SpaceSummary => ({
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
    });

    projectsStore.set([makeProject(projectId, { name: "Picker Project", linked_spaces: [] })]);
    archivedProjectsStore.set([]);
    applyChatList([]);
    applySpaceList([makeSpace("sp-1", "Initial Picker Space")]);

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    fireEvent.pointerDown(screen.getAllByRole("button", { name: "Link space" })[0]!);
    expect(screen.getByText("Initial Picker Space")).toBeDefined();
    expect(listSpacesSpy).not.toHaveBeenCalled();

    // Another session renames the Space and creates a new Space -> space_list updates the open picker live.
    act(() => {
      applySpaceList([makeSpace("sp-1", "Renamed Picker Space"), makeSpace("sp-2", "Fresh Space")]);
    });

    expect(screen.getByText("Renamed Picker Space")).toBeDefined();
    expect(screen.getByText("Fresh Space")).toBeDefined();
    expect(listSpacesSpy).not.toHaveBeenCalled();
  });

  it("uses the same searchable bounded picker for Link folder and Link space", () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000045";
    const makeSpace = (i: number): SpaceSummary => ({
      id: `sp-${i}`,
      org_id: "o",
      name: `Space ${i}`,
      description: "",
      visibility: "private",
      kind: "standalone",
      owner_user_id: "u",
      owner_label: "Alice",
      document_count: i,
      indexing_count: 0,
      failed_count: 0,
      total_size_bytes: 0,
      access_level: "owner",
      can_edit: true,
      can_delete: true,
      agent_writable: true,
      created_at: "2026-11-01T00:00:00Z",
      updated_at: "2026-11-01T00:00:00Z",
    });
    projectsStore.set([makeProject(projectId, { name: "Picker Limit", linked_spaces: [] })]);
    archivedProjectsStore.set([]);
    applyChatList([]);
    applySpaceList(
      Array.from({ length: 7 }, (_, i) => makeSpace(i + 1)),
      true,
    );
    applyMachineList([
      {
        machine_id: "machine-alice",
        name: "WORKSTATION-A",
        os: "linux",
        first_connected_at: "2026-11-01T00:00:00Z",
        last_connected_at: "2026-11-01T00:00:00Z",
        last_seen_at: "2026-11-01T00:00:00Z",
        connected: true,
        roots: Array.from({ length: 7 }, (_, i) => ({
          id: `root-${i + 1}`,
          label: `Root ${i + 1}`,
          folder: `/home/alice/root-${i + 1}`,
          created_at: "2026-11-01T00:00:00Z",
        })),
      },
    ]);

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    fireEvent.pointerDown(screen.getByRole("button", { name: "Link folder" }));
    expect(screen.getByPlaceholderText("Filter folders…")).toBeDefined();
    expect(screen.getByText("Root 1")).toBeDefined();
    expect(screen.queryByText("Root 6")).toBeNull();
    expect(screen.getByText("Showing 5 of 7 folders. Type to search the rest.")).toBeDefined();
    fireEvent.change(screen.getByLabelText("Filter folders to link"), { target: { value: "Root 7" } });
    expect(screen.getByText("Root 7")).toBeDefined();
    expect(screen.queryByText("Showing 5 of 7 folders. Type to search the rest.")).toBeNull();
  });

  it("limits the Link space preview, searches the rest, and offers New space in the same picker", () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000046";
    const makeSpace = (i: number): SpaceSummary => ({
      id: `sp-${i}`,
      org_id: "o",
      name: `Space ${i}`,
      description: "",
      visibility: "private",
      kind: "standalone",
      owner_user_id: "u",
      owner_label: "Alice",
      document_count: i,
      indexing_count: 0,
      failed_count: 0,
      total_size_bytes: 0,
      access_level: "owner",
      can_edit: true,
      can_delete: true,
      agent_writable: true,
      created_at: "2026-11-01T00:00:00Z",
      updated_at: "2026-11-01T00:00:00Z",
    });
    projectsStore.set([makeProject(projectId, { name: "Space Limit", linked_spaces: [] })]);
    archivedProjectsStore.set([]);
    applyChatList([]);
    applySpaceList(
      Array.from({ length: 7 }, (_, i) => makeSpace(i + 1)),
      true,
    );

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    fireEvent.pointerDown(screen.getByRole("button", { name: "Link space" }));
    expect(screen.getByPlaceholderText("Filter spaces…")).toBeDefined();
    expect(screen.getByText("Space 1")).toBeDefined();
    expect(screen.queryByText("Space 6")).toBeNull();
    expect(screen.getByText("Showing 5 of 7 spaces. Type to search the rest.")).toBeDefined();
    fireEvent.change(screen.getByLabelText("Filter spaces to link"), { target: { value: "Space 7" } });
    expect(screen.getByText("Space 7")).toBeDefined();

    fireEvent.click(screen.getByRole("menuitem", { name: /New space/ }));
    expect(screen.getByText(/A Space is searchable knowledge stored on Guild/)).toBeDefined();
  });

  it("preserves composer text when onStartProjectChat rejects a concurrent submission", () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000050";
    const onStartProjectChat = vi.fn().mockReturnValueOnce(false).mockReturnValueOnce(true);

    projectsStore.set([makeProject(projectId, { name: "Busy Project", linked_spaces: [] })]);
    archivedProjectsStore.set([]);
    applyChatList([]);

    render(
      <ProjectWorkspaceView
        projectId={projectId}
        onOpenChat={() => {}}
        onNewChat={() => {}}
        onStartProjectChat={onStartProjectChat}
      />,
    );

    const textarea = screen.getByLabelText("Start a chat in Busy Project") as HTMLTextAreaElement;
    fireEvent.change(textarea, { target: { value: "Second prompt while first is creating" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    // Rejected submit must not wipe the composer.
    expect(onStartProjectChat).toHaveBeenCalledTimes(1);
    expect(textarea.value).toBe("Second prompt while first is creating");

    // Once accepted, the composer clears.
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    expect(onStartProjectChat).toHaveBeenCalledTimes(2);
    expect(textarea.value).toBe("");
  });

  it("loads archived chats for a project from Project Home when archived list overflows", async () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000060";
    const listPageSpy = vi.spyOn(chatsApi, "listChatsPage").mockResolvedValueOnce({
      chats: [{ ...makeChat("arch-old", projectId, "2026-09-01T00:00:00Z"), archived: true }],
      hasMore: false,
      nextCursor: null,
    });

    projectsStore.set([makeProject(projectId, { name: "Archive Home", linked_spaces: [] })]);
    archivedProjectsStore.set([]);
    applyChatList([]);
    applyArchivedChatList([{ ...makeChat("other-arch", "other-proj", "2026-11-01T00:00:00Z"), archived: true }], {
      hasMore: true,
    });

    render(<ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />);

    const loadBtn = screen.getByRole("button", { name: "Load archived chats" });
    await act(async () => {
      fireEvent.click(loadBtn);
    });

    expect(listPageSpy).toHaveBeenCalledWith({
      projectId,
      archived: true,
      limit: 20,
    });
    expect(screen.getByText("Chat arch-old")).toBeDefined();
  });

  it("preserves unsent Project Home drafts across project navigation and clears on accepted send", () => {
    const projA = "018f0b7c-0000-7000-8000-000000000070";
    const projB = "018f0b7c-0000-7000-8000-000000000071";
    const onStartProjectChat = vi.fn().mockReturnValue(true);

    projectsStore.set([
      makeProject(projA, { name: "Alpha", linked_spaces: [] }),
      makeProject(projB, { name: "Beta", linked_spaces: [] }),
    ]);
    archivedProjectsStore.set([]);
    applyChatList([]);

    const { rerender } = render(
      <ProjectWorkspaceView
        projectId={projA}
        email="alice@example.com"
        onOpenChat={() => {}}
        onNewChat={() => {}}
        onStartProjectChat={onStartProjectChat}
      />,
    );

    const textareaA = screen.getByLabelText("Start a chat in Alpha") as HTMLTextAreaElement;
    fireEvent.change(textareaA, { target: { value: "Unsent Alpha draft" } });

    // Switch to Beta and back to Alpha: Alpha's draft is preserved.
    rerender(
      <ProjectWorkspaceView
        projectId={projB}
        email="alice@example.com"
        onOpenChat={() => {}}
        onNewChat={() => {}}
        onStartProjectChat={onStartProjectChat}
      />,
    );
    expect((screen.getByLabelText("Start a chat in Beta") as HTMLTextAreaElement).value).toBe("");

    rerender(
      <ProjectWorkspaceView
        projectId={projA}
        email="alice@example.com"
        onOpenChat={() => {}}
        onNewChat={() => {}}
        onStartProjectChat={onStartProjectChat}
      />,
    );
    expect((screen.getByLabelText("Start a chat in Alpha") as HTMLTextAreaElement).value).toBe("Unsent Alpha draft");

    // Accepted send clears persisted draft.
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    expect((screen.getByLabelText("Start a chat in Alpha") as HTMLTextAreaElement).value).toBe("");
    rerender(
      <ProjectWorkspaceView
        projectId={projB}
        email="alice@example.com"
        onOpenChat={() => {}}
        onNewChat={() => {}}
        onStartProjectChat={onStartProjectChat}
      />,
    );
    rerender(
      <ProjectWorkspaceView
        projectId={projA}
        email="alice@example.com"
        onOpenChat={() => {}}
        onNewChat={() => {}}
        onStartProjectChat={onStartProjectChat}
      />,
    );
    expect((screen.getByLabelText("Start a chat in Alpha") as HTMLTextAreaElement).value).toBe("");
  });

  it("stops Project Home file drag/drop events from bubbling to an outer drop target", () => {
    const projectId = "018f0b7c-0000-7000-8000-000000000072";
    const parentOnDragOver = vi.fn();
    const parentOnDrop = vi.fn();

    projectsStore.set([makeProject(projectId, { name: "Drop Home", linked_spaces: [] })]);
    archivedProjectsStore.set([]);
    applyChatList([]);

    render(
      <div onDragOver={parentOnDragOver} onDrop={parentOnDrop}>
        <ProjectWorkspaceView projectId={projectId} onOpenChat={() => {}} onNewChat={() => {}} />
      </div>,
    );

    const textarea = screen.getByLabelText("Start a chat in Drop Home");
    const file = new File(["hello"], "spec.txt", { type: "text/plain" });
    fireEvent.dragOver(textarea, { dataTransfer: { types: ["Files"], files: [file] } });
    fireEvent.drop(textarea, { dataTransfer: { types: ["Files"], files: [file] } });

    expect(parentOnDragOver).not.toHaveBeenCalled();
    expect(parentOnDrop).not.toHaveBeenCalled();
    expect(screen.getByText("spec.txt")).toBeDefined();
  });

  it("renders a top header above the unavailable project fallback", () => {
    projectsStore.set([]);
    archivedProjectsStore.set([]);
    applyChatList([]);

    const onBack = vi.fn();
    render(
      <ProjectWorkspaceView
        projectId="018f0b7c-0000-7000-8000-000000000099"
        onOpenChat={() => {}}
        onNewChat={() => {}}
        onBackToProjects={onBack}
      />,
    );

    expect(screen.getByRole("banner")).toBeDefined();
    expect(screen.getByText("This project is unavailable.")).toBeDefined();
    fireEvent.click(screen.getByRole("button", { name: "Back to Projects" }));
    expect(onBack).toHaveBeenCalledTimes(1);
  });
});
