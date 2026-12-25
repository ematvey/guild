// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import * as chatsApi from "../../lib/api/chats";
import * as projectsApi from "../../lib/api/projects";
import type { ChatSummary } from "../../lib/api/chats";
import type { Project } from "../../lib/api/projects";
import { applyChatList, archivedProjectsStore, projectsStore, resetChatStores } from "../thread/chat-stores";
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
});
