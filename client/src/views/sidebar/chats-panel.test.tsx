// @vitest-environment happy-dom
// The Projects panel's archived fold-out: an archived project opens onto the
// chats archived with it, which the live chat list does not carry.

import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { getWorkingFoldersState, hydrateWorkingFolders, resetWorkingFolders } from "../../lib/working-folders";
import { ChatsPanel } from "./chats-panel";
import { RECENT_PAGE_INITIAL, RECENT_PAGE_STEP, sidebarGrouping } from "../projects/projects";
import type { ChatSummary } from "../../lib/api/chats";
import type { Project } from "../../lib/api/projects";

const project = (id: string, name: string): Project => ({
  id,
  name,
  folder: `C:\\work\\${name}`,
  machine_id: "m1",
  machine_label: "dev-1",
  created_at: "2026-01-01T00:00:00Z",
});

const chat = (id: string, title: string, projectId: string | null): ChatSummary =>
  ({
    id,
    title,
    project_id: projectId,
    created_at: "2026-01-01T00:00:00Z",
    archived: true,
  }) as ChatSummary;

afterEach(cleanup);

describe("ChatsPanel archived section", () => {
  it("folds an archived project out to its archived chats", () => {
    const archived = project("p-arch", "old-notes");
    render(
      <ChatsPanel
        grouping={sidebarGrouping([chat("c-live", "Live chat", null)])}
        archivedChats={[chat("c-arch", "Archived chat", archived.id)]}
        loadingChats={false}
        projects={[]}
        archivedProjects={[archived]}
        chatId={null}
        onOpenChat={() => {}}
        onNewProject={() => {}}
        onUnarchiveProject={() => {}}
      />,
    );
    fireEvent.click(screen.getByText("Archived"));
    fireEvent.click(screen.getByText("old-notes"));
    expect(screen.getByText("Archived chat")).toBeDefined();
    expect(screen.queryByText("No chats yet.")).toBeNull();
  });

  it("expands a live project and opens its home when the project row is clicked", () => {
    const live = project("p-live", "Big project");
    const onOpenProject = vi.fn();
    const liveChat = { ...chat("c-live", "Live project chat", live.id), archived: false };
    render(
      <ChatsPanel
        grouping={sidebarGrouping([liveChat])}
        loadingChats={false}
        projects={[live]}
        chatId={null}
        onOpenChat={() => {}}
        onOpenProject={onOpenProject}
      />,
    );
    const projects = within(screen.getByRole("region", { name: "Projects" }));
    expect(projects.queryByText("Live project chat")).toBeNull();
    fireEvent.click(projects.getByText("Big project"));
    expect(onOpenProject).toHaveBeenCalledWith(live.id);
    expect(projects.getByText("Live project chat")).toBeDefined();
  });

  it("says a project is empty only when its archived chats are gone", () => {
    const archived = project("p-arch", "old-notes");
    render(
      <ChatsPanel
        grouping={sidebarGrouping([])}
        archivedChats={[]}
        loadingChats={false}
        projects={[]}
        archivedProjects={[archived]}
        chatId={null}
        onOpenChat={() => {}}
        onNewProject={() => {}}
      />,
    );
    fireEvent.click(screen.getByText("Archived"));
    fireEvent.click(screen.getByText("old-notes"));
    expect(screen.getByText("No chats yet.")).toBeDefined();
  });

  it("allows loading older active chats inside an archived project", () => {
    const archived = project("p-arch-paged", "Archived paged");
    const onLoadMoreProject = vi.fn();
    const activeInArchived = {
      ...chat("c-active-1", "Active in archived", archived.id),
      archived: false,
    };
    const { rerender } = render(
      <ChatsPanel
        grouping={sidebarGrouping([activeInArchived])}
        archivedChats={[]}
        loadingChats={false}
        projects={[]}
        archivedProjects={[archived]}
        chatId={null}
        onOpenChat={() => {}}
        onNewProject={() => {}}
        hasMoreProject={(id) => id === archived.id}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    fireEvent.click(screen.getByText("Archived"));
    fireEvent.click(screen.getByText("Archived paged"));
    const archivedRegion = within(screen.getByRole("region", { name: "Archived" }));
    fireEvent.click(archivedRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreProject).toHaveBeenCalledWith(archived.id);

    rerender(
      <ChatsPanel
        grouping={sidebarGrouping([activeInArchived])}
        archivedChats={[]}
        loadingChats={false}
        projects={[]}
        archivedProjects={[archived]}
        chatId={null}
        onOpenChat={() => {}}
        onNewProject={() => {}}
        hasMoreProject={(id) => id === archived.id}
        loadingMoreProject={(id) => id === archived.id}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    expect(
      within(screen.getByRole("region", { name: "Archived" })).getByRole("button", { name: "Loading…" }),
    ).toBeDefined();
  });

  it("keeps a collaborator's chat reachable under Chats when its shared project is archived or inaccessible", () => {
    const visibleProject = project("p-visible", "Visible Project");
    const collabChat = {
      ...chat("c-orphan", "Collaborator private chat", "p-archived-by-owner"),
      archived: false,
      project_name: "Secret Owner Project",
    };
    const normalChat = {
      ...chat("c-normal", "Regular chat", null),
      archived: false,
    };
    render(
      <ChatsPanel
        grouping={sidebarGrouping([collabChat, normalChat])}
        projects={[visibleProject]}
        archivedProjects={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
      />,
    );
    const chatsRegion = within(screen.getByRole("region", { name: "Chats" }));
    expect(chatsRegion.getByText("Collaborator private chat")).toBeDefined();
    expect(chatsRegion.getByText("Regular chat")).toBeDefined();
    expect(screen.queryByText("Secret Owner Project")).toBeNull();
  });

  it("paginates orphaned shared-project chats under Chats without exposing project metadata", () => {
    const visibleProject = project("p-visible", "Visible Project");
    const archivedProject = project("p-archived", "Own Archived Project");
    const orphanedId = "p-archived-by-owner";
    const onLoadMoreRecent = vi.fn();
    const onLoadMoreProject = vi.fn();
    const chats = [
      { ...chat("c-normal", "Regular chat", null), archived: false },
      { ...chat("c-vis", "Visible project chat", visibleProject.id), archived: false },
      { ...chat("c-arch", "Archived project chat", archivedProject.id), archived: false },
      {
        ...chat("c-orphan", "Collaborator private chat", orphanedId),
        archived: false,
        project_name: "Secret Owner Project",
      },
    ];
    const grouping = sidebarGrouping(chats);

    // While projects are still loading (null), project scopes are not treated as orphaned.
    const { rerender } = render(
      <ChatsPanel
        grouping={grouping}
        projects={null}
        archivedProjects={null}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreProject={(id) => id === orphanedId || id === visibleProject.id || id === archivedProject.id}
        onLoadMoreRecent={onLoadMoreRecent}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    expect(
      within(screen.getByRole("region", { name: "Chats" })).queryByRole("button", { name: "Show more" }),
    ).toBeNull();

    // Once projects load, active and orphaned scopes show "Show more" under Chats (excluding archived projects).
    rerender(
      <ChatsPanel
        grouping={grouping}
        projects={[visibleProject]}
        archivedProjects={[archivedProject]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreProject={(id) => id === orphanedId || id === visibleProject.id || id === archivedProject.id}
        onLoadMoreRecent={onLoadMoreRecent}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    const chatsRegion = within(screen.getByRole("region", { name: "Chats" }));
    expect(screen.queryByText("Secret Owner Project")).toBeNull();
    fireEvent.click(chatsRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreRecent).not.toHaveBeenCalled();
    expect(onLoadMoreProject).toHaveBeenCalledTimes(2);
    expect(onLoadMoreProject).toHaveBeenCalledWith(visibleProject.id);
    expect(onLoadMoreProject).toHaveBeenCalledWith(orphanedId);
    expect(onLoadMoreProject).not.toHaveBeenCalledWith(archivedProject.id);

    // Loading state for an orphaned project disables and labels the Chats "Show more" button.
    rerender(
      <ChatsPanel
        grouping={grouping}
        projects={[visibleProject]}
        archivedProjects={[archivedProject]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreProject={(id) => id === orphanedId}
        loadingMoreProject={(id) => id === orphanedId}
        onLoadMoreRecent={onLoadMoreRecent}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    const loadingBtn = within(screen.getByRole("region", { name: "Chats" })).getByRole("button", { name: "Loading…" });
    expect((loadingBtn as HTMLButtonElement).disabled).toBe(true);

    // When both recent and orphaned scopes have more pages, clicking "Show more" loads both.
    onLoadMoreRecent.mockClear();
    onLoadMoreProject.mockClear();
    rerender(
      <ChatsPanel
        grouping={grouping}
        projects={[visibleProject]}
        archivedProjects={[archivedProject]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreRecent
        hasMoreProject={(id) => id === orphanedId}
        onLoadMoreRecent={onLoadMoreRecent}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    fireEvent.click(within(screen.getByRole("region", { name: "Chats" })).getByRole("button", { name: "Show more" }));
    expect(onLoadMoreRecent).toHaveBeenCalledTimes(1);
    expect(onLoadMoreProject).toHaveBeenCalledTimes(1);
    expect(onLoadMoreProject).toHaveBeenCalledWith(orphanedId);
  });
});

it("shows synced pins as shortcuts while keeping pinned projects in Projects, project chats in Chats, and hiding archived project threads", () => {
  const liveProject = { ...project("active", "Active folder"), pinned_at: "2026-01-01T00:00:00Z" };
  const oldProject = project("old", "Archived folder");
  const liveChat = {
    ...chat("live", "Active conversation", liveProject.id),
    archived: false,
    pinned_at: "2026-01-02T00:00:00Z",
    last_activity_at: "2026-01-05T00:00:00Z",
  };
  const looseChat = {
    ...chat("loose", "Loose conversation", null),
    archived: false,
    last_activity_at: "2026-01-04T00:00:00Z",
  };
  const hidden = {
    ...chat("hidden", "Hidden conversation", oldProject.id),
    archived: false,
    pinned_at: liveChat.pinned_at,
  };
  const onPinChat = vi.fn();
  render(
    <ChatsPanel
      grouping={sidebarGrouping([liveChat, looseChat, hidden])}
      projects={[liveProject]}
      archivedProjects={[oldProject]}
      loadingChats={false}
      chatId={liveChat.id}
      projectId={liveProject.id}
      onOpenChat={() => {}}
      onPinChat={onPinChat}
    />,
  );
  const pinned = within(screen.getByRole("region", { name: "Pinned" }));
  const projectsRegion = within(screen.getByRole("region", { name: "Projects" }));
  const recent = within(screen.getByRole("region", { name: "Chats" }));
  // Pinned acts as a shortcut: pinned project stays in Projects, pinned & project chats stay in Chats and under their Project.
  expect(pinned.getAllByText("Active conversation").length).toBeGreaterThanOrEqual(1);
  expect(pinned.getByText("Active folder")).toBeDefined();
  expect(projectsRegion.getByText("Active folder")).toBeDefined();
  expect(projectsRegion.getByText("Active conversation")).toBeDefined();
  expect(recent.getByText("Loose conversation")).toBeDefined();
  expect(recent.getByText("Active conversation")).toBeDefined();
  expect(screen.queryByText("Hidden conversation")).toBeNull();
  expect(screen.getAllByText("Active folder")).toHaveLength(2);
  fireEvent.contextMenu(pinned.getAllByText("Active conversation")[0]!);
  fireEvent.click(screen.getByRole("menuitem", { name: "Unpin" }));
  expect(onPinChat).toHaveBeenCalledWith(liveChat.id, false);
});

it("lists active project chats in Chats sorted by recent activity alongside ungrouped chats", () => {
  const alphaProject = project("p-alpha", "Alpha");
  const olderLoose = {
    ...chat("c-old", "Older loose chat", null),
    archived: false,
    last_activity_at: "2026-01-01T00:00:00Z",
  };
  const newestProjChat = {
    ...chat("c-proj-new", "Newest project chat", alphaProject.id),
    archived: false,
    last_activity_at: "2026-01-03T00:00:00Z",
  };
  const middleLoose = {
    ...chat("c-mid", "Middle loose chat", null),
    archived: false,
    pinned_at: "2026-01-02T12:00:00Z",
    last_activity_at: "2026-01-02T00:00:00Z",
  };
  render(
    <ChatsPanel
      grouping={sidebarGrouping([olderLoose, newestProjChat, middleLoose])}
      projects={[alphaProject]}
      archivedProjects={[]}
      loadingChats={false}
      chatId={null}
      onOpenChat={() => {}}
    />,
  );
  const pinned = within(screen.getByRole("region", { name: "Pinned" }));
  const recent = within(screen.getByRole("region", { name: "Chats" }));
  expect(pinned.getByText("Middle loose chat")).toBeDefined();
  const renderedTitles = recent
    .getAllByRole("button")
    .map((btn) => btn.textContent ?? "")
    .filter((text) => text.includes("chat"));
  expect(renderedTitles.map((t) => t.trim())).toEqual([
    expect.stringContaining("Newest project chat"),
    expect.stringContaining("Middle loose chat"),
    expect.stringContaining("Older loose chat"),
  ]);
});

it("keeps sidebar sections and project folders as the member left them when switching threads", () => {
  const folder = project("p-live", "Project folder");
  const pinned = { ...project("p-pin", "Pinned folder"), pinned_at: "2026-01-02T00:00:00Z" };
  const chats = sidebarGrouping([]);
  const panel = (chatId: string | null, projectId: string | null) => (
    <ChatsPanel
      grouping={chats}
      projects={[folder, pinned]}
      loadingChats={false}
      chatId={chatId}
      projectId={projectId}
      onOpenChat={() => {}}
    />
  );
  const { rerender } = render(panel("c-plain", null));
  const pins = screen.getByRole("button", { name: /^Pinned$/ });
  fireEvent.click(pins);
  rerender(panel("c-project", folder.id));
  expect(screen.getByText("Project folder")).toBeDefined();
  rerender(panel("c-pinned-project", pinned.id));
  expect(pins.getAttribute("aria-expanded")).toBe("false");

  rerender(panel(null, pinned.id));
  expect(pins.getAttribute("aria-expanded")).toBe("true");
  const pinnedRegion = within(screen.getByRole("region", { name: "Pinned" }));
  expect(pinnedRegion.getByRole("button", { name: "Collapse Pinned folder" }).getAttribute("aria-expanded")).toBe(
    "true",
  );
});

describe("ChatsPanel history pagination", () => {
  const manyChats = (count: number) =>
    Array.from({ length: count }, (_, index) => ({
      ...chat(`c-${index + 1}`, `Chat ${index + 1}`, null),
      archived: false,
    }));

  it("opens history on a page and reveals the rest on Show more", () => {
    const chats = manyChats(RECENT_PAGE_INITIAL + 3);
    render(<ChatsPanel grouping={sidebarGrouping(chats)} loadingChats={false} chatId={null} onOpenChat={() => {}} />);
    expect(screen.getByText(`Chat ${RECENT_PAGE_INITIAL}`)).toBeDefined();
    expect(screen.queryByText(`Chat ${RECENT_PAGE_INITIAL + 1}`)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Show more" }));
    expect(screen.getByText(`Chat ${RECENT_PAGE_INITIAL + 1}`)).toBeDefined();
  });

  it("reveals the open chat even when it sits beyond the first page", () => {
    const chats = manyChats(RECENT_PAGE_INITIAL + RECENT_PAGE_STEP);
    const active = chats[chats.length - 1]!;
    render(
      <ChatsPanel grouping={sidebarGrouping(chats)} loadingChats={false} chatId={active.id} onOpenChat={() => {}} />,
    );
    expect(screen.getByText(active.title!)).toBeDefined();
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
  });

  it("triggers server pagination callbacks and shows loading state for Chats, Projects, and Archived", () => {
    const onLoadMoreRecent = vi.fn();
    const onLoadMoreProject = vi.fn();
    const onLoadMoreArchived = vi.fn();
    const proj = project("p-big", "Big project");
    const chats = [
      { ...chat("u-1", "Recent 1", null), archived: false },
      { ...chat("p-1", "Proj chat 1", proj.id), archived: false },
    ];
    const { rerender } = render(
      <ChatsPanel
        grouping={sidebarGrouping(chats)}
        projects={[proj]}
        archivedChats={[chat("a-1", "Archived 1", null)]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreRecent
        onLoadMoreRecent={onLoadMoreRecent}
        hasMoreProject={(id) => id === proj.id}
        onLoadMoreProject={onLoadMoreProject}
        hasMoreArchived
        onLoadMoreArchived={onLoadMoreArchived}
      />,
    );

    const recentRegion = within(screen.getByRole("region", { name: "Chats" }));
    fireEvent.click(recentRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreRecent).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole("button", { name: "Expand Big project" }));
    const projectsRegion = within(screen.getByRole("region", { name: "Projects" }));
    fireEvent.click(projectsRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreProject).toHaveBeenCalledWith(proj.id);

    fireEvent.click(screen.getByText("Archived"));
    const archivedRegion = within(screen.getByRole("region", { name: "Archived" }));
    fireEvent.click(archivedRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreArchived).toHaveBeenCalledTimes(1);

    rerender(
      <ChatsPanel
        grouping={sidebarGrouping(chats)}
        projects={[proj]}
        archivedChats={[chat("a-1", "Archived 1", null)]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreRecent
        loadingMoreRecent
        onLoadMoreRecent={onLoadMoreRecent}
      />,
    );
    expect(
      within(screen.getByRole("region", { name: "Chats" })).getByRole("button", { name: "Loading…" }),
    ).toBeDefined();
  });

  it("loads missing project chats newer than the displayed cutoff before rendering the merged list", () => {
    const onLoadMoreProject = vi.fn();
    const proj = project("p-newer", "Newer project");
    const projectChats = Array.from({ length: 5 }, (_, index) => ({
      ...chat(`p-${index + 1}`, `Project chat ${index + 1}`, proj.id),
      archived: false,
      last_activity_at: `2026-01-10T0${5 - index}:00:00Z`,
    }));
    const looseChats = Array.from({ length: 30 }, (_, index) => ({
      ...chat(`u-${index + 1}`, `Loose chat ${index + 1}`, null),
      archived: false,
      last_activity_at: `2026-01-01T00:${String(59 - index).padStart(2, "0")}:00Z`,
    }));
    render(
      <ChatsPanel
        grouping={sidebarGrouping([...projectChats, ...looseChats])}
        projects={[proj]}
        archivedProjects={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreProject={(id) => id === proj.id}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    expect(onLoadMoreProject).toHaveBeenCalledTimes(1);
    expect(onLoadMoreProject).toHaveBeenCalledWith(proj.id);
  });

  it("waits for a user retry after recent automatic pagination fails", () => {
    const onLoadMoreRecent = vi.fn();
    const proj = project("p-old", "Old project");
    const projectChat = {
      ...chat("p-older", "Older project chat", proj.id),
      archived: false,
      last_activity_at: "2026-01-01T00:00:00Z",
    };
    const looseChat = {
      ...chat("u-newer", "Newer loose chat", null),
      archived: false,
      last_activity_at: "2026-01-10T00:00:00Z",
    };
    render(
      <ChatsPanel
        grouping={sidebarGrouping([projectChat, looseChat])}
        projects={[proj]}
        archivedProjects={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreRecent
        recentPageFailed
        onLoadMoreRecent={onLoadMoreRecent}
      />,
    );
    expect(onLoadMoreRecent).not.toHaveBeenCalled();
    const chatsRegion = within(screen.getByRole("region", { name: "Chats" }));
    fireEvent.click(chatsRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreRecent).toHaveBeenCalledTimes(1);
  });

  it("waits for a user retry after project automatic pagination fails", () => {
    const onLoadMoreProject = vi.fn();
    const proj = project("p-newer", "Newer project");
    const projectChats = Array.from({ length: 5 }, (_, index) => ({
      ...chat(`p-${index + 1}`, `Project chat ${index + 1}`, proj.id),
      archived: false,
      last_activity_at: `2026-01-10T0${5 - index}:00:00Z`,
    }));
    const looseChats = Array.from({ length: 30 }, (_, index) => ({
      ...chat(`u-${index + 1}`, `Loose chat ${index + 1}`, null),
      archived: false,
      last_activity_at: `2026-01-01T00:${String(59 - index).padStart(2, "0")}:00Z`,
    }));
    render(
      <ChatsPanel
        grouping={sidebarGrouping([...projectChats, ...looseChats])}
        projects={[proj]}
        archivedProjects={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreProject={(id) => id === proj.id}
        projectPageFailed={(id) => id === proj.id}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    expect(onLoadMoreProject).not.toHaveBeenCalled();
    const chatsRegion = within(screen.getByRole("region", { name: "Chats" }));
    fireEvent.click(chatsRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreProject).toHaveBeenCalledWith(proj.id);
  });

  it("bounds automatic pagination to the requested page when an old pinned chat is selected", () => {
    const onLoadMoreRecent = vi.fn();
    const newerChats = Array.from({ length: 30 }, (_, index) => ({
      ...chat(`u-${index + 1}`, `Newer chat ${index + 1}`, null),
      archived: false,
      last_activity_at: `2026-01-02T00:${String(59 - index).padStart(2, "0")}:00Z`,
    }));
    const selected = {
      ...chat("old-pinned", "Old pinned", null),
      archived: false,
      pinned_at: "2026-01-01T00:00:00Z",
      last_activity_at: "2025-01-01T00:00:00Z",
    };
    render(
      <ChatsPanel
        grouping={sidebarGrouping([...newerChats, selected])}
        projects={[]}
        archivedProjects={[]}
        loadingChats={false}
        chatId={selected.id}
        onOpenChat={() => {}}
        hasMoreRecent
        onLoadMoreRecent={onLoadMoreRecent}
      />,
    );
    expect(onLoadMoreRecent).not.toHaveBeenCalled();
  });

  it("fetches more project rows on Show more even when loaded rows fill the next page", () => {
    const onLoadMoreProject = vi.fn();
    const proj = project("p-old", "Older project");
    const projectChats = Array.from({ length: 5 }, (_, index) => ({
      ...chat(`p-${index + 1}`, `Project chat ${index + 1}`, proj.id),
      archived: false,
      last_activity_at: `2025-12-10T0${5 - index}:00:00Z`,
    }));
    const looseChats = Array.from({ length: RECENT_PAGE_INITIAL + RECENT_PAGE_STEP + 10 }, (_, index) => ({
      ...chat(`u-${index + 1}`, `Loose chat ${index + 1}`, null),
      archived: false,
      last_activity_at: `2026-01-01T00:${String(59 - (index % 60)).padStart(2, "0")}:00Z`,
    }));
    render(
      <ChatsPanel
        grouping={sidebarGrouping([...projectChats, ...looseChats])}
        projects={[proj]}
        archivedProjects={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreProject={(id) => id === proj.id}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    onLoadMoreProject.mockClear();
    const chatsRegion = within(screen.getByRole("region", { name: "Chats" }));
    fireEvent.click(chatsRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreProject).toHaveBeenCalledWith(proj.id);
  });

  it("paginates active project threads from the merged Chats section when only an active project has more pages", () => {
    const onLoadMoreRecent = vi.fn();
    const onLoadMoreProject = vi.fn();
    const proj = project("p-active-paged", "Active paged");
    const chats = [{ ...chat("p-1", "Project chat 1", proj.id), archived: false }];
    const { rerender } = render(
      <ChatsPanel
        grouping={sidebarGrouping(chats)}
        projects={[proj]}
        archivedProjects={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreRecent={false}
        hasMoreProject={(id) => id === proj.id}
        onLoadMoreRecent={onLoadMoreRecent}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );

    const chatsRegion = within(screen.getByRole("region", { name: "Chats" }));
    fireEvent.click(chatsRegion.getByRole("button", { name: "Show more" }));
    expect(onLoadMoreRecent).not.toHaveBeenCalled();
    expect(onLoadMoreProject).toHaveBeenCalledTimes(1);
    expect(onLoadMoreProject).toHaveBeenCalledWith(proj.id);

    rerender(
      <ChatsPanel
        grouping={sidebarGrouping(chats)}
        projects={[proj]}
        archivedProjects={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        hasMoreRecent={false}
        hasMoreProject={(id) => id === proj.id}
        loadingMoreProject={(id) => id === proj.id}
        onLoadMoreRecent={onLoadMoreRecent}
        onLoadMoreProject={onLoadMoreProject}
      />,
    );
    const loadingBtn = within(screen.getByRole("region", { name: "Chats" })).getByRole("button", { name: "Loading…" });
    expect((loadingBtn as HTMLButtonElement).disabled).toBe(true);
  });

  it("waits for working-folders scope hydration before migrating projects into folders", () => {
    const store = new Map<string, string>();
    vi.stubGlobal("localStorage", {
      get length() {
        return store.size;
      },
      clear: () => store.clear(),
      getItem: (key: string) => (store.has(key) ? (store.get(key) as string) : null),
      key: (index: number) => Array.from(store.keys())[index] ?? null,
      removeItem: (key: string) => store.delete(key),
      setItem: (key: string, value: string) => store.set(key, String(value)),
    });
    try {
      resetWorkingFolders();
      const proj = project("p-migrate", "Migrated Project");
      const liveChat = { ...chat("c-migrate", "Migrated chat", proj.id), archived: false };

      render(
        <ChatsPanel
          grouping={sidebarGrouping([liveChat])}
          projects={[proj]}
          archivedProjects={[]}
          loadingChats={false}
          chatId={null}
          onOpenChat={() => {}}
        />,
      );

      expect(getWorkingFoldersState().scopeKey).toBeNull();
      expect(getWorkingFoldersState().folders).toEqual([]);
      expect(store.size).toBe(0);

      act(() => {
        hydrateWorkingFolders("org-test:user-test");
      });
      expect(getWorkingFoldersState().folders.some((f) => f.id === "proj-p-migrate")).toBe(true);
      expect(store.has("guild:chat-folders:v1:org-test:user-test")).toBe(true);
      expect(store.has("guild:chat-folders:v1")).toBe(false);
    } finally {
      resetWorkingFolders();
      vi.unstubAllGlobals();
    }
  });
});
