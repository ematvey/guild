// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import * as chatsApi from "../../../lib/api/chats";
import type { ChatSummary } from "../../../lib/api/chats";
import type { Project } from "../../../lib/api/projects";
import { applyChatList, archivedProjectsStore, projectsStore, resetChatStores } from "../chat-stores";
import { SidebarSurface } from "./sidebar-surface";

function makeProject(id: string, name: string): Project {
  return {
    id,
    name,
    folder: "",
    machine_id: "",
    machine_label: null,
    created_at: "2026-11-01T00:00:00Z",
  };
}

function makeChat(id: string, title: string, projectId: string | null): ChatSummary {
  return {
    id,
    org_id: "o",
    user_id: "u",
    title,
    project_id: projectId,
    created_at: "2026-11-01T00:00:00Z",
    last_activity_at: "2026-11-01T00:00:00Z",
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

describe("SidebarSurface", () => {
  it("notifies onOpenChatMoved when the open chat is moved to another project from the sidebar", async () => {
    const moveSpy = vi.spyOn(chatsApi, "setChatProject").mockResolvedValueOnce({} as ChatSummary);
    const onOpenChatMoved = vi.fn();

    projectsStore.set([makeProject("proj-a", "Project A"), makeProject("proj-b", "Project B")]);
    archivedProjectsStore.set([]);
    applyChatList([makeChat("chat-1", "Open Thread", "proj-a")]);

    render(
      <SidebarSurface
        chatId="chat-1"
        projectId="proj-a"
        onOpenChat={() => {}}
        onNewChatInProject={() => {}}
        onNewProject={() => {}}
        onOpenChatDeleted={() => {}}
        onOpenChatMoved={onOpenChatMoved}
      />,
    );

    const projectsRegion = within(screen.getByRole("region", { name: "Projects" }));
    fireEvent.contextMenu(projectsRegion.getByText("Open Thread"));
    fireEvent.click(screen.getByRole("menuitem", { name: "Move to project" }));

    const dialog = screen.getByRole("dialog");
    await act(async () => {
      fireEvent.click(within(dialog).getByText("Project B"));
    });

    expect(moveSpy).toHaveBeenCalledWith("chat-1", "proj-b");
    expect(onOpenChatMoved).toHaveBeenCalledWith("proj-b");
  });
});
