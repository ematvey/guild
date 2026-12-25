// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import type { ChatSummary } from "../../lib/api/chats";
import type { Project } from "../../lib/api/projects";
import * as session from "../../lib/session";
import { applyChatList, archivedProjectsStore, projectsStore, resetChatStores } from "../thread/chat-stores";
import { ProjectsDirectoryView } from "./ProjectsDirectoryView";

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
});

describe("ProjectsDirectoryView", () => {
  it("delegates tab selection to the route via tab/onTabChange props", () => {
    const onTabChange = vi.fn();
    projectsStore.set([
      makeProject("p-priv", { name: "Private Proj", shared: false }),
      makeProject("p-shared", { name: "Shared Proj", shared: true, share_summary: "Design" }),
    ]);
    archivedProjectsStore.set([makeProject("p-arch", { name: "Archived Proj" })]);
    applyChatList([]);

    const { rerender } = render(
      <ProjectsDirectoryView tab="all" onTabChange={onTabChange} onOpenProject={() => {}} onNewProject={() => {}} />,
    );
    expect(screen.getByText("Private Proj")).toBeDefined();
    expect(screen.getByText("Shared Proj")).toBeDefined();

    fireEvent.click(screen.getByRole("tab", { name: "Shared" }));
    expect(onTabChange).toHaveBeenCalledWith("shared");

    rerender(
      <ProjectsDirectoryView tab="shared" onTabChange={onTabChange} onOpenProject={() => {}} onNewProject={() => {}} />,
    );
    expect(screen.queryByText("Private Proj")).toBeNull();
    expect(screen.getByText("Shared Proj")).toBeDefined();

    fireEvent.click(screen.getByRole("tab", { name: "Archived" }));
    expect(onTabChange).toHaveBeenCalledWith("archived");

    rerender(
      <ProjectsDirectoryView
        tab="archived"
        onTabChange={onTabChange}
        onOpenProject={() => {}}
        onNewProject={() => {}}
      />,
    );
    expect(screen.getByText("Archived Proj")).toBeDefined();
  });

  it("reflects decreased server chat_count when project_list updates", () => {
    const pid = "p-many";
    projectsStore.set([makeProject(pid, { name: "Busy Project", chat_count: 8 })]);
    archivedProjectsStore.set([]);
    applyChatList([
      makeChat("c-1", pid, "2026-11-06T00:00:00Z"),
      makeChat("c-2", pid, "2026-11-05T00:00:00Z"),
      makeChat("c-3", pid, "2026-11-04T00:00:00Z"),
      makeChat("c-4", pid, "2026-11-03T00:00:00Z"),
      makeChat("c-5", pid, "2026-11-02T00:00:00Z"),
      makeChat("c-6", pid, "2026-11-01T00:00:00Z"),
    ]);

    render(<ProjectsDirectoryView onOpenProject={() => {}} onNewProject={() => {}} />);
    expect(screen.getByText("8 chats")).toBeDefined();

    // Server pushes refreshed project_list with chat_count decreased to 4 (even if client still had 6 rows before).
    act(() => {
      projectsStore.set([makeProject(pid, { name: "Busy Project", chat_count: 4 })]);
    });
    expect(screen.getByText("4 chats")).toBeDefined();
  });

  it("copies project URLs using shareableUrl (paired server URL in Tauri mode)", () => {
    const pid = "p-share";
    projectsStore.set([makeProject(pid, { name: "Shared Project" })]);
    archivedProjectsStore.set([]);
    applyChatList([]);

    const shareableSpy = vi.spyOn(session, "shareableUrl").mockReturnValue("https://guild.example/project/p-share");
    const writeText = vi.fn().mockResolvedValue(undefined);
    const prevClipboard = Object.getOwnPropertyDescriptor(navigator, "clipboard");
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });

    try {
      render(<ProjectsDirectoryView onOpenProject={() => {}} onNewProject={() => {}} />);
      fireEvent.contextMenu(screen.getByText("Shared Project"));
      fireEvent.click(screen.getByRole("menuitem", { name: "Copy project URL" }));
      expect(shareableSpy).toHaveBeenCalledWith("/project/p-share");
      expect(writeText).toHaveBeenCalledWith("https://guild.example/project/p-share");
    } finally {
      shareableSpy.mockRestore();
      if (prevClipboard) Object.defineProperty(navigator, "clipboard", prevClipboard);
      else delete (navigator as unknown as Record<string, unknown>).clipboard;
    }
  });
});
