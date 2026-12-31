// @vitest-environment happy-dom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { GlobalSearchPalette, type GlobalSearchDialogProps } from "./GlobalSearchDialog";
import * as searchApi from "../../lib/api/search";
import type { GlobalSearchResponse } from "../../lib/api/search";
import type { ChatSummary } from "../../lib/api/chats";
import type { Project } from "../../lib/api/projects";
import { archivedChatsStore, archivedProjectsStore, chatsStore, projectsStore } from "../thread/chat-stores";
import { applyChannelList, resetChannelsStore } from "../channels/channels-store";

const makeChat = (id: string, title: string, overrides: Partial<ChatSummary> = {}): ChatSummary =>
  ({
    id,
    title,
    project_id: null,
    created_at: "2026-04-01T10:00:00Z",
    last_activity_at: "2026-04-01T10:00:00Z",
    archived: false,
    ...overrides,
  }) as ChatSummary;

const makeProject = (id: string, name: string, overrides: Partial<Project> = {}): Project => ({
  id,
  name,
  folder: `/home/alice/${name.toLowerCase()}`,
  machine_id: "m-1",
  machine_label: "WORKSTATION-A",
  created_at: "2026-03-01T00:00:00Z",
  ...overrides,
});

function renderPalette(overrides: Partial<GlobalSearchDialogProps> = {}) {
  const props: GlobalSearchDialogProps = {
    open: true,
    onOpenChange: vi.fn(),
    chatId: null,
    personalAgentId: "agent-personal",
    onOpenChat: vi.fn(),
    onOpenProject: vi.fn(),
    onNewChat: vi.fn(),
    onNewProject: vi.fn(),
    onNavigate: vi.fn(),
    ...overrides,
  };
  return { ...render(<GlobalSearchPalette {...props} />), props };
}

describe("GlobalSearchPalette", () => {
  beforeEach(() => {
    chatsStore.set([]);
    archivedChatsStore.set([]);
    projectsStore.set([]);
    archivedProjectsStore.set([]);
    resetChannelsStore();
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it("shows featured quick actions and recent chats when query is empty and supports keyboard navigation", () => {
    chatsStore.set([makeChat("c-1", "Nebula architecture"), makeChat("c-2", "Release review")]);

    const { props } = renderPalette();

    const listbox = screen.getByRole("listbox", { name: "Search results" });
    expect(screen.getByText("Quick actions")).toBeDefined();
    expect(screen.getByText("Recent chats")).toBeDefined();
    expect(within(listbox).getByText("New chat")).toBeDefined();
    expect(within(listbox).getByText("Nebula architecture")).toBeDefined();

    const input = screen.getByRole("combobox", { name: "Search Guild" });

    // First item ("New chat") is selected by default; ArrowDown moves down through items.
    const options = screen.getAllByRole("option");
    expect(options[0]?.getAttribute("aria-selected")).toBe("true");

    // Jump down past the 4 featured quick actions onto "Nebula architecture".
    for (let i = 0; i < 4; i++) {
      fireEvent.keyDown(input, { key: "ArrowDown" });
    }
    expect(screen.getAllByRole("option")[4]?.getAttribute("aria-selected")).toBe("true");

    // Pressing Enter opens the highlighted chat in one route transition (no separate onOpenChange pushRoute).
    fireEvent.keyDown(input, { key: "Enter" });
    expect(props.onOpenChange).not.toHaveBeenCalled();
    expect(props.onOpenChat).toHaveBeenCalledWith("c-1");
  });

  it("debounces federated search, renders all item kinds, and routes each kind accurately", async () => {
    vi.useFakeTimers();
    chatsStore.set([makeChat("c-hit", "Deploy checklist")]);
    const searchSpy = vi.spyOn(searchApi, "searchGlobal").mockResolvedValue({
      query: "nebula",
      hits: [
        {
          kind: "chat",
          id: "c-hit",
          title: "Deploy checklist",
          snippet: "Verify nebula rollout steps",
          ts: "2026-04-01T10:00:00Z",
          score: 3,
          meta: { seq: 5, match_type: "user_message", archived: false, project_id: null },
        },
        {
          kind: "project",
          id: "p-1",
          title: "Nebula Core",
          subtitle: "WORKSTATION-A",
          score: 4,
          meta: { archived: false },
        },
        {
          kind: "space",
          id: "sp-1",
          title: "Nebula Knowledge",
          subtitle: "Organization",
          snippet: "Architecture docs",
          score: 3.5,
        },
        {
          kind: "space_doc",
          id: "doc-1",
          title: "Nebula Runbook",
          subtitle: "Nebula Core",
          snippet: "Step-by-step recovery guide",
          score: 3.2,
          meta: { space_id: "sp-proj", project_id: "p-1", chunk_index: 2, page_number: 4 },
        },
        {
          kind: "app",
          id: "app-1",
          title: "Nebula Metrics",
          subtitle: "Alice",
          snippet: "Live service metrics",
          score: 3.1,
        },
        {
          kind: "routine",
          id: "rt-1",
          title: "Nebula Daily Digest",
          subtitle: "0 9 * * *",
          snippet: "Summarize alerts",
          score: 2.9,
        },
        {
          kind: "skill",
          id: "nebula-deploy",
          title: "nebula-deploy",
          subtitle: "v1.0.0",
          snippet: "Deploy services safely",
          score: 2.8,
          meta: { slug: "nebula-deploy" },
        },
        {
          kind: "connection",
          id: "grafana:shared:prod",
          title: "Grafana (Prod)",
          subtitle: "Shared",
          snippet: "Observability dashboards",
          score: 2.7,
          meta: { connection_kind: "integration", slug: "grafana", scope: "shared:prod" },
        },
      ],
      counts: {
        chat: 1,
        project: 1,
        space: 1,
        space_doc: 1,
        app: 1,
        routine: 1,
        skill: 1,
        connection: 1,
      },
      truncated: false,
    });

    const { props } = renderPalette();
    const input = screen.getByRole("combobox", { name: "Search Guild" });

    fireEvent.change(input, { target: { value: "nebula" } });
    expect(searchSpy).not.toHaveBeenCalled();

    await act(async () => {
      vi.advanceTimersByTime(150);
      await Promise.resolve();
    });

    expect(searchSpy).toHaveBeenCalledTimes(1);
    expect(searchSpy).toHaveBeenCalledWith(
      "nebula",
      expect.objectContaining({ limit: 20, signal: expect.any(AbortSignal) }),
    );

    // Every section renders in compact left rows; hovered/selected hit shows content in right preview pane.
    const listbox = screen.getByRole("listbox", { name: "Search results" });
    const preview = screen.getByLabelText("Result preview");
    expect(within(preview).getByText(/rollout steps/)).toBeDefined();
    expect(within(screen.getByRole("group", { name: "Projects" })).getByText("Nebula Core")).toBeDefined();
    expect(within(listbox).getByText("Nebula Knowledge")).toBeDefined();
    expect(within(listbox).getByText("Nebula Runbook")).toBeDefined();
    expect(within(listbox).getByText("Nebula Metrics")).toBeDefined();
    expect(within(listbox).getByText("Nebula Daily Digest")).toBeDefined();
    expect(within(listbox).getByText("nebula-deploy")).toBeDefined();
    expect(within(listbox).getByText("Grafana (Prod)")).toBeDefined();

    // Hovering a different item updates the right-side preview pane immediately.
    fireEvent.mouseMove(within(listbox).getByText("Nebula Runbook").closest("button")!);
    expect(within(preview).getByText("Step-by-step recovery guide")).toBeDefined();

    // Clicking the chat message hit passes its matched seq to onOpenChat so the thread scrolls to it.
    fireEvent.click(within(listbox).getByText("Deploy checklist").closest("button")!);
    expect(props.onOpenChat).toHaveBeenCalledWith("c-hit", 5);

    // Clicking a Space doc routes to /spaces/<spaceId>/doc/<docId>.
    fireEvent.click(within(listbox).getByText("Nebula Runbook").closest("button")!);
    expect(props.onNavigate).toHaveBeenCalledWith(
      expect.objectContaining({
        searchOpen: false,
        spaces: { spaceId: "sp-proj", docId: "doc-1", chunk: 2, page: 4 },
      }),
    );

    // Clicking a shared Connection routes to connectionDetail with scope.
    fireEvent.click(within(listbox).getByText("Grafana (Prod)").closest("button")!);
    expect(props.onNavigate).toHaveBeenCalledWith(
      expect.objectContaining({
        searchOpen: false,
        connectionsPage: true,
        connectionDetail: { kind: "integration", id: "grafana", scope: "shared:prod" },
      }),
    );

    // Clicking a Routine routes to personal routines with routineId.
    fireEvent.click(within(listbox).getByText("Nebula Daily Digest").closest("button")!);
    expect(props.onNavigate).toHaveBeenCalledWith(
      expect.objectContaining({
        searchOpen: false,
        agents: expect.objectContaining({
          view: "agent",
          agentId: "agent-personal",
          tab: "routines",
          routineId: "rt-1",
          personalRoutines: true,
        }),
      }),
    );

    // Clicking a Skill routes to skills catalog detail.
    fireEvent.click(within(listbox).getByText("nebula-deploy").closest("button")!);
    expect(props.onNavigate).toHaveBeenCalledWith(
      expect.objectContaining({
        searchOpen: false,
        skills: { view: "catalog", slug: "nebula-deploy", editor: null },
      }),
    );
  });

  it("aborts stale requests and reconciles live chat renames/deletes", async () => {
    vi.useFakeTimers();
    let capturedSignal: AbortSignal | undefined;
    let resolveFirst!: (res: GlobalSearchResponse) => void;
    const searchSpy = vi
      .spyOn(searchApi, "searchGlobal")
      .mockImplementationOnce((_q, opts) => {
        capturedSignal = opts?.signal;
        return new Promise<GlobalSearchResponse>((resolve) => {
          resolveFirst = resolve;
        });
      })
      .mockResolvedValueOnce({
        query: "deploy",
        hits: [
          {
            kind: "chat",
            id: "c-live",
            title: "Original title",
            snippet: "Deploy checklist details",
            ts: "2026-04-01T10:00:00Z",
            score: 3,
            meta: { seq: 4, match_type: "user_message", archived: false },
          },
        ],
        counts: { chat: 1 },
        truncated: false,
      });

    chatsStore.set([makeChat("c-live", "Original title")]);
    renderPalette();
    const input = screen.getByRole("combobox", { name: "Search Guild" });

    fireEvent.change(input, { target: { value: "first" } });
    await act(async () => {
      vi.advanceTimersByTime(150);
    });
    expect(capturedSignal?.aborted).toBe(false);

    // Updating query aborts the in-flight first request.
    fireEvent.change(input, { target: { value: "deploy" } });
    expect(capturedSignal?.aborted).toBe(true);

    // Resolving stale request must not pollute results.
    await act(async () => {
      resolveFirst({
        query: "first",
        hits: [{ kind: "app", id: "stale", title: "Stale App", score: 1 }],
        counts: { app: 1 },
        truncated: false,
      });
      vi.advanceTimersByTime(150);
      await Promise.resolve();
    });

    const listbox = screen.getByRole("listbox", { name: "Search results" });
    const preview = screen.getByLabelText("Result preview");
    expect(searchSpy).toHaveBeenCalledTimes(2);
    expect(screen.queryByText("Stale App")).toBeNull();
    expect(within(listbox).getByText("Original title")).toBeDefined();
    expect(within(preview).getByText("Original title")).toBeDefined();

    // Live rename + archive reflects immediately in search hits and preview.
    await act(async () => {
      chatsStore.set([]);
      archivedChatsStore.set([makeChat("c-live", "Renamed live title", { archived: true })]);
    });
    expect(screen.queryByText("Original title")).toBeNull();
    expect(within(listbox).getByText("Renamed live title")).toBeDefined();
    expect(within(preview).getByText("Renamed live title")).toBeDefined();

    // Remote delete removes hit immediately.
    await act(async () => {
      archivedChatsStore.set([]);
    });
    expect(screen.queryByText("Renamed live title")).toBeNull();
  });

  it("filters by bottom category tabs client-side without re-fetching or changing counts, and shows latest-message preview for title matches", async () => {
    vi.useFakeTimers();
    chatsStore.set([makeChat("c-title", "Engineering Guide Thread")]);
    projectsStore.set([makeProject("p-1", "Codex")]);
    const searchSpy = vi.spyOn(searchApi, "searchGlobal").mockResolvedValue({
      query: "guide",
      hits: [
        {
          kind: "chat",
          id: "c-title",
          title: "Engineering Guide Thread",
          preview: "You: Summarize the guide\n\nAssistant: Here are the key rules.",
          ts: "2026-04-01T10:00:00Z",
          score: 3,
          meta: { seq: 0, match_type: "title", archived: false },
        },
        {
          kind: "space",
          id: "sp-1",
          title: "Engineering Guide",
          subtitle: "Organization",
          score: 4,
        },
      ],
      counts: { chat: 1, space: 1 },
      truncated: false,
    });

    renderPalette();
    const tablist = screen.getByRole("tablist", { name: "Filter search results" });

    // Switching to Projects tab with empty query lists live projects immediately.
    fireEvent.click(within(tablist).getByRole("tab", { name: "Projects" }));
    expect(within(screen.getByRole("listbox", { name: "Search results" })).getByText("Codex")).toBeDefined();

    // Typing a query triggers a single unified backend search (no per-tab re-fetch).
    const input = screen.getByRole("combobox", { name: "Search Guild" });
    fireEvent.change(input, { target: { value: "guide" } });

    await act(async () => {
      vi.advanceTimersByTime(150);
      await Promise.resolve();
    });

    expect(searchSpy).toHaveBeenCalledTimes(1);
    expect(searchSpy).toHaveBeenCalledWith(
      "guide",
      expect.objectContaining({ limit: 20, signal: expect.any(AbortSignal) }),
    );

    // Switching between All, Chats, and Spaces never re-fetches and preserves exact counts/items.
    fireEvent.click(within(tablist).getByRole("tab", { name: /Chats/ }));
    expect(searchSpy).toHaveBeenCalledTimes(1);
    const preview = screen.getByLabelText("Result preview");
    expect(within(preview).getByText("Latest messages")).toBeDefined();
    expect(within(preview).getByText("Assistant: Here are the key rules.")).toBeDefined();

    fireEvent.click(within(tablist).getByRole("tab", { name: /Spaces/ }));
    expect(searchSpy).toHaveBeenCalledTimes(1);
    expect(
      within(screen.getByRole("listbox", { name: "Search results" })).getByText("Engineering Guide"),
    ).toBeDefined();
  });

  it("scrolls keyboard-selected rows into view without hijacking scroll on pointer hover and resets scroll on tab switch", () => {
    chatsStore.set(Array.from({ length: 10 }, (_, i) => makeChat(`c-${i}`, `Recent chat ${i}`)));
    renderPalette();

    const input = screen.getByRole("combobox", { name: "Search Guild" });
    const listbox = screen.getByRole("listbox", { name: "Search results" });
    const tablist = screen.getByRole("tablist", { name: "Filter search results" });
    const options = screen.getAllByRole("option");

    const hoverTarget = options[5]!;
    const hoverScrollSpy = vi.fn();
    hoverTarget.scrollIntoView = hoverScrollSpy;

    // Hovering updates the active option without scrolling it into view.
    fireEvent.mouseMove(hoverTarget);
    expect(hoverTarget.getAttribute("aria-selected")).toBe("true");
    expect(hoverScrollSpy).not.toHaveBeenCalled();

    // Pressing ArrowDown scrolls the newly keyboard-selected row into view.
    const nextTarget = options[6]!;
    const keyScrollSpy = vi.fn();
    nextTarget.scrollIntoView = keyScrollSpy;
    fireEvent.keyDown(input, { key: "ArrowDown" });
    expect(nextTarget.getAttribute("aria-selected")).toBe("true");
    expect(keyScrollSpy).toHaveBeenCalledWith({ block: "nearest" });

    // Switching tabs resets scroll position back to the top.
    listbox.scrollTop = 64;
    fireEvent.click(within(tablist).getByRole("tab", { name: "Chats" }));
    expect(listbox.scrollTop).toBe(0);
  });

  it("matches loaded channels by name and topic and navigates directly to /channels/<id>", () => {
    applyChannelList([
      {
        id: "ch-eng",
        name: "engineering",
        topic: "Release coordination and architecture",
        visibility: "org",
        access_level: "edit",
        owner_user_id: "u-alice",
        owner_label: "Alice",
        member_count: 12,
        last_seq: 42,
        last_message_at: "2026-04-01T10:00:00Z",
        unread_count: 2,
        archived: false,
        created_at: "2026-03-01T00:00:00Z",
        updated_at: "2026-04-01T10:00:00Z",
      },
      {
        id: "ch-sec",
        name: "security",
        topic: "Private incident response",
        visibility: "private",
        access_level: "owner",
        owner_user_id: "u-bob",
        owner_label: "Bob",
        member_count: 4,
        last_seq: 9,
        last_message_at: "2026-04-01T09:00:00Z",
        unread_count: 0,
        archived: false,
        created_at: "2026-03-01T00:00:00Z",
        updated_at: "2026-04-01T09:00:00Z",
      },
    ]);

    const { props } = renderPalette();
    const input = screen.getByRole("combobox", { name: "Search Guild" });

    fireEvent.change(input, { target: { value: "incident" } });
    const listbox = screen.getByRole("listbox", { name: "Search results" });
    expect(within(listbox).getByText("security")).toBeDefined();
    expect(within(listbox).queryByText("engineering")).toBeNull();

    fireEvent.keyDown(input, { key: "Enter" });
    expect(props.onNavigate).toHaveBeenCalledWith(
      expect.objectContaining({
        searchOpen: false,
        channels: { channelId: "ch-sec" },
      }),
    );
  });
});
