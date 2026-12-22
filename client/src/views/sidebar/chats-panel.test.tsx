// @vitest-environment happy-dom
// The Projects panel's archived fold-out: an archived project opens onto the
// chats archived with it, which the live chat list does not carry.

import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { ChatsPanel } from "./chats-panel";
import { RECENT_PAGE_INITIAL, RECENT_PAGE_STEP, sidebarGrouping } from "../projects/projects";
import * as chatsApi from "../../lib/api/chats";
import type { ChatSummary, ThreadSearchResponse } from "../../lib/api/chats";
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
});

it("shows synced pins, keeps project threads in Recent, and hides archived project threads there", () => {
  const liveProject = { ...project("active", "Active folder"), pinned_at: "2026-01-01T00:00:00Z" };
  const oldProject = project("old", "Archived folder");
  const liveChat = {
    ...chat("live", "Active conversation", liveProject.id),
    archived: false,
    pinned_at: "2026-01-02T00:00:00Z",
  };
  const hidden = {
    ...chat("hidden", "Hidden conversation", oldProject.id),
    archived: false,
    pinned_at: liveChat.pinned_at,
  };
  const onPinChat = vi.fn();
  render(
    <ChatsPanel
      grouping={sidebarGrouping([liveChat, hidden])}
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
  const recent = within(screen.getByRole("region", { name: "Chats and tasks" }));
  expect(pinned.getAllByText("Active conversation")).toHaveLength(1);
  expect(pinned.queryByLabelText("Pinned")).toBeNull();
  expect(recent.getByText("Active conversation")).toBeDefined();
  expect(recent.getByLabelText("Pinned")).toBeDefined();
  expect(screen.queryByText("Hidden conversation")).toBeNull();
  expect(screen.getAllByText("Active folder")).toHaveLength(1);
  fireEvent.click(recent.getByRole("button", { name: "Unpin" }));
  expect(onPinChat).toHaveBeenCalledWith(liveChat.id, false);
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
  expect(screen.queryByText("Project folder")).toBeNull();
  rerender(panel("c-pinned-project", pinned.id));
  expect(pins.getAttribute("aria-expanded")).toBe("false");

  rerender(panel(null, pinned.id));
  expect(pins.getAttribute("aria-expanded")).toBe("true");
  expect(screen.getByText("Pinned folder").closest("button")!.getAttribute("aria-expanded")).toBe("true");
});

it("opens a project destination from its list row", () => {
  const folder = project("p-work", "Work folder");
  const onOpenProject = vi.fn();
  const props = {
    grouping: sidebarGrouping([]),
    mode: "projects" as const,
    projects: [folder],
    loadingChats: false,
    chatId: null,
    onOpenChat: vi.fn(),
    onOpenProject,
  };
  const { rerender } = render(<ChatsPanel {...props} />);
  const row = screen.getByRole("button", { name: /Work folder/ });
  expect(row.textContent?.startsWith("dev-1Work folder")).toBe(true);
  expect(row.querySelector("time")?.getAttribute("dateTime")).toBe(folder.created_at);
  expect(row.querySelector(".lucide-folder")).toBeNull();
  fireEvent.click(row);
  expect(onOpenProject).toHaveBeenCalledWith(folder.id);

  rerender(<ChatsPanel {...props} projectId={folder.id} />);
  expect(screen.getByRole("heading", { name: folder.name })).toBeDefined();
  expect(screen.getByText("No chats yet.")).toBeDefined();
});

it("renders cloud-only projects without offline machine dots and navigates to project workspace", () => {
  const cloud: Project = {
    id: "p-cloud",
    name: "Q3 Launch",
    folder: "",
    machine_id: "",
    machine_label: null,
    space_id: "sp-cloud",
    created_at: "2026-01-01T00:00:00Z",
  };
  const onOpenProjectWorkspace = vi.fn();
  const { rerender } = render(
    <ChatsPanel
      grouping={sidebarGrouping([])}
      mode="projects"
      projects={[cloud]}
      loadingChats={false}
      chatId={null}
      onOpenChat={() => {}}
      onOpenProjectWorkspace={onOpenProjectWorkspace}
    />,
  );
  expect(screen.getByText("Cloud")).toBeDefined();
  expect(screen.queryByRole("img", { name: "Offline" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Open project workspace" }));
  expect(onOpenProjectWorkspace).toHaveBeenCalledWith("p-cloud");

  rerender(
    <ChatsPanel
      grouping={sidebarGrouping([])}
      mode="projects"
      projects={[cloud]}
      projectId={cloud.id}
      loadingChats={false}
      chatId={null}
      onOpenChat={() => {}}
      onOpenProjectWorkspace={onOpenProjectWorkspace}
    />,
  );
  expect(screen.getByText("Cloud project")).toBeDefined();
  fireEvent.click(screen.getByRole("tab", { name: "Workspace" }));
  expect(onOpenProjectWorkspace).toHaveBeenCalledTimes(2);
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
});

describe("ChatsPanel full-text search", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it("debounces server FTS search, merges & dedupes local title matches, displays snippets + timestamps, and opens hits", async () => {
    vi.useFakeTimers();
    const searchSpy = vi.spyOn(chatsApi, "searchThreads").mockResolvedValue({
      hits: [
        {
          chat_id: "c-title",
          chat_title: "Deploy checklist",
          seq: 5,
          type: "user_message",
          ts: "2026-04-01T10:00:00Z",
          snippet: "Verify deploy steps for PROJ-263",
          archived: false,
          project_id: null,
        },
        {
          chat_id: "c-body",
          chat_title: "Backend notes",
          seq: 9,
          type: "assistant_message",
          ts: "2026-03-15T08:30:00Z",
          snippet: "Deploy pipeline completed cleanly.",
          archived: true,
          project_id: "p-1",
        },
      ],
      truncated: false,
    });

    const onOpenChat = vi.fn();
    const localChats = [
      { ...chat("c-title", "Deploy checklist", null), archived: false },
      { ...chat("c-local-only", "Deploy runbook", null), archived: false },
    ];

    render(
      <ChatsPanel
        mode="search"
        grouping={sidebarGrouping(localChats)}
        loadingChats={false}
        chatId={null}
        onOpenChat={onOpenChat}
      />,
    );

    const input = screen.getByRole("searchbox", { name: "Search chats and messages" });

    // Single character triggers instant local title match without server call.
    fireEvent.change(input, { target: { value: "d" } });
    await act(async () => {
      vi.advanceTimersByTime(300);
    });
    expect(searchSpy).not.toHaveBeenCalled();
    expect(screen.getByText("Deploy checklist")).toBeDefined();

    // Two+ chars shows instant local matches + loading state, then fires debounced server search.
    fireEvent.change(input, { target: { value: "deploy" } });
    expect(screen.getByText("Searching messages…")).toBeDefined();
    expect(searchSpy).not.toHaveBeenCalled();

    await act(async () => {
      vi.advanceTimersByTime(200);
      await Promise.resolve();
    });

    expect(searchSpy).toHaveBeenCalledTimes(1);
    expect(searchSpy).toHaveBeenCalledWith("deploy", expect.objectContaining({ signal: expect.any(AbortSignal) }));
    expect(screen.queryByText("Searching messages…")).toBeNull();

    // "Deploy checklist" is deduped (shown once via enriched server hit with snippet + timestamp).
    expect(screen.getAllByText("Deploy checklist")).toHaveLength(1);
    expect(screen.getByText("Verify deploy steps for PROJ-263")).toBeDefined();
    expect(screen.getByText("Backend notes")).toBeDefined();
    expect(screen.getByText("Deploy pipeline completed cleanly.")).toBeDefined();
    // Local-only title match not returned by server remains visible.
    expect(screen.getByText("Deploy runbook")).toBeDefined();
    // Timestamp rendered as <time dateTime=...>.
    const times = document.querySelectorAll("time");
    expect(Array.from(times).map((el) => el.getAttribute("dateTime"))).toEqual([
      "2026-04-01T10:00:00Z",
      "2026-03-15T08:30:00Z",
    ]);

    // Clicking a server hit opens that thread.
    fireEvent.click(screen.getByText("Deploy pipeline completed cleanly.").closest("button")!);
    expect(onOpenChat).toHaveBeenCalledWith("c-body");
  });

  it("aborts in-flight search when query changes and shows empty state when nothing matches", async () => {
    vi.useFakeTimers();
    let capturedSignal: AbortSignal | undefined;
    let resolveFirst!: (res: ThreadSearchResponse) => void;
    const searchSpy = vi
      .spyOn(chatsApi, "searchThreads")
      .mockImplementationOnce((_q, opts) => {
        capturedSignal = opts?.signal;
        return new Promise<ThreadSearchResponse>((resolve) => {
          resolveFirst = resolve;
        });
      })
      .mockResolvedValueOnce({ hits: [], truncated: false });

    render(
      <ChatsPanel
        mode="search"
        grouping={sidebarGrouping([])}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
      />,
    );

    const input = screen.getByRole("searchbox", { name: "Search chats and messages" });
    fireEvent.change(input, { target: { value: "first" } });
    await act(async () => {
      vi.advanceTimersByTime(200);
    });
    expect(searchSpy).toHaveBeenCalledTimes(1);
    expect(capturedSignal?.aborted).toBe(false);

    // Changing query aborts the in-flight first request.
    fireEvent.change(input, { target: { value: "zzzzzz" } });
    expect(capturedSignal?.aborted).toBe(true);

    // Resolving the aborted first request must NOT populate stale hits.
    await act(async () => {
      resolveFirst({
        hits: [
          {
            chat_id: "c-stale",
            chat_title: "Stale thread",
            seq: 1,
            type: "user_message",
            ts: "2026-04-01T10:00:00Z",
            snippet: "Stale snippet",
            archived: false,
            project_id: null,
          },
        ],
        truncated: false,
      });
      await Promise.resolve();
    });
    expect(screen.queryByText("Stale thread")).toBeNull();

    // Second query settles empty -> shows empty state cleanly.
    await act(async () => {
      vi.advanceTimersByTime(200);
      await Promise.resolve();
    });
    expect(searchSpy).toHaveBeenCalledTimes(2);
    expect(screen.getByText("No matching chats or messages.")).toBeDefined();
  });

  it("reconciles server search hits with live socket updates (rename, archive, delete)", async () => {
    vi.useFakeTimers();
    vi.spyOn(chatsApi, "searchThreads").mockResolvedValue({
      hits: [
        {
          chat_id: "c-live",
          chat_title: "Original title",
          seq: 4,
          type: "user_message",
          ts: "2026-04-01T10:00:00Z",
          snippet: "Deploy checklist details",
          archived: false,
          project_id: null,
        },
        {
          chat_id: "c-arch",
          chat_title: "Archived notes",
          seq: 7,
          type: "assistant_message",
          ts: "2026-03-10T09:00:00Z",
          snippet: "Deploy finished",
          archived: true,
          project_id: null,
        },
      ],
      truncated: false,
    });

    const activeChat = { ...chat("c-live", "Original title", null), archived: false };
    const archivedChat = { ...chat("c-arch", "Archived notes", null), archived: true };
    const { rerender } = render(
      <ChatsPanel
        mode="search"
        grouping={sidebarGrouping([activeChat])}
        archivedChats={[archivedChat]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
      />,
    );

    const input = screen.getByRole("searchbox", { name: "Search chats and messages" });
    fireEvent.change(input, { target: { value: "deploy" } });
    await act(async () => {
      vi.advanceTimersByTime(200);
      await Promise.resolve();
    });
    expect(screen.getByText("Original title")).toBeDefined();
    expect(screen.getByText("Archived notes")).toBeDefined();

    // Another client renames c-live and archives it; c-arch is deleted.
    const renamedArchived = { ...activeChat, title: "Renamed live title", archived: true };
    rerender(
      <ChatsPanel
        mode="search"
        grouping={sidebarGrouping([])}
        archivedChats={[renamedArchived]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
      />,
    );

    expect(screen.queryByText("Original title")).toBeNull();
    expect(screen.getByText("Renamed live title")).toBeDefined();
    expect(screen.getByLabelText("Archived chat")).toBeDefined();
    expect(screen.queryByText("Archived notes")).toBeNull();

    // Deleting the remaining chat removes it from search results immediately.
    rerender(
      <ChatsPanel
        mode="search"
        grouping={sidebarGrouping([])}
        archivedChats={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
      />,
    );
    expect(screen.queryByText("Renamed live title")).toBeNull();
    expect(screen.getByText("No matching chats or messages.")).toBeDefined();
  });
});
