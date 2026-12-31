// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import {
  RAIL_MODES,
  WorkspaceRail,
  WORKSPACE_RAIL_WIDTH,
  isDesktopShell,
  railShortcutModifier,
} from "./workspace-rail";
import { RoutePage } from "../thread/surfaces/route-page";
import { MobileShellContext, MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import { ChatsPanel } from "./chats-panel";
import { sidebarGrouping } from "../projects/projects";
import type { ChannelSummary } from "../../lib/api/channels";
import type { ChatSummary } from "../../lib/api/chats";
import type { Project } from "../../lib/api/projects";

afterEach(cleanup);

const sampleProject: Project = {
  id: "p1",
  name: "Launch Plan",
  folder: "/home/user/launch",
  machine_id: "m1",
  machine_label: "WORKSTATION-A",
  created_at: "2026-01-01T00:00:00Z",
};

const sampleChat = {
  id: "c1",
  title: "Daily sync",
  project_id: null,
  created_at: "2026-01-01T00:00:00Z",
  archived: false,
} as unknown as ChatSummary;

const sampleChannel = {
  id: "ch1",
  name: "engineering",
  visibility: "org",
  archived: false,
  unread_count: 3,
} as ChannelSummary;

describe("WorkspaceRail", () => {
  it("renders macro-modes, utility actions, and optional footer", () => {
    const onSelectMode = vi.fn();
    const onOpenAttention = vi.fn();
    const onOpenSearch = vi.fn();
    const onOpenConnections = vi.fn();

    render(
      <WorkspaceRail
        activeMode="channels"
        onSelectMode={onSelectMode}
        hasUnreadChannels
        needsReviewCount={2}
        attentionCount={1}
        requiredConnectionsCount={1}
        onOpenAttention={onOpenAttention}
        onOpenSearch={onOpenSearch}
        onOpenConnections={onOpenConnections}
        footer={<div data-testid="rail-footer">Account</div>}
      />,
    );

    expect(WORKSPACE_RAIL_WIDTH).toBe(52);
    expect(screen.getByRole("button", { name: "Channels" }).getAttribute("aria-pressed")).toBe("true");
    expect(screen.getByRole("button", { name: "Chats" }).getAttribute("aria-pressed")).toBe("false");

    fireEvent.click(screen.getByRole("button", { name: "Work" }));
    expect(onSelectMode).toHaveBeenCalledWith("work");

    fireEvent.click(screen.getByRole("button", { name: "Inbox (1)" }));
    expect(onOpenAttention).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole("button", { name: "Search" }));
    expect(onOpenSearch).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole("button", { name: "Connections (1 required)" }));
    expect(onOpenConnections).toHaveBeenCalledTimes(1);

    expect(screen.getByTestId("rail-footer")).toBeDefined();
  });

  it("highlights Attention and clears macro-mode pressed state when attentionActive is true", () => {
    render(
      <WorkspaceRail
        activeMode="chats"
        onSelectMode={() => {}}
        attentionActive
        onOpenAttention={() => {}}
        onOpenSearch={() => {}}
        onOpenConnections={() => {}}
      />,
    );

    expect(screen.getByRole("button", { name: "Chats" }).getAttribute("aria-pressed")).toBe("false");
    expect(screen.getByRole("button", { name: "Inbox" }).getAttribute("aria-current")).toBe("page");
  });

  it("uses Alt modifier on web and mod modifier inside the desktop shell", () => {
    const win = window as unknown as Record<string, unknown>;
    delete win.__TAURI_INTERNALS__;
    delete win.electron;
    expect(isDesktopShell()).toBe(false);
    expect(railShortcutModifier()).toBe("Alt");

    win.__TAURI_INTERNALS__ = {};
    try {
      expect(isDesktopShell()).toBe(true);
      expect(railShortcutModifier()).toBe("mod");
    } finally {
      delete win.__TAURI_INTERNALS__;
    }
  });

  it("uses crisp updated descriptions for Channels and Work rail modes", () => {
    const byId = new Map(RAIL_MODES.map((m) => [m.id, m.description]));
    expect(byId.get("channels")).toBe("Team rooms");
    expect(byId.get("work")).toBe("Boards & tasks");
  });
});

describe("RoutePage and MobileShellHeaderLeading", () => {
  it("suppresses MobileNavBar when ownHeader is true and renders it when false", () => {
    const onOpenDrawer = vi.fn();
    const { rerender } = render(
      <RoutePage title="Channels" onOpenDrawer={onOpenDrawer} ownHeader>
        <div>Channel content</div>
      </RoutePage>,
    );
    expect(screen.queryByRole("button", { name: "Open sidebar" })).toBeNull();

    rerender(
      <RoutePage title="Settings" onOpenDrawer={onOpenDrawer}>
        <div>Settings content</div>
      </RoutePage>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Open sidebar" }));
    expect(onOpenDrawer).toHaveBeenCalledTimes(1);
  });

  it("renders mobile drawer trigger and macOS collapsed traffic-light inset from MobileShellContext", () => {
    const openDrawer = vi.fn();
    const { container } = render(
      <MobileShellContext.Provider value={{ openDrawer, collapsedTrafficInset: true }}>
        <MobileShellHeaderLeading />
      </MobileShellContext.Provider>,
    );
    const spacer = container.querySelector("[data-traffic-inset]");
    expect(spacer).toBeTruthy();
    expect(spacer?.className).toContain("pl-[36px]");

    fireEvent.click(screen.getByRole("button", { name: "Open sidebar" }));
    expect(openDrawer).toHaveBeenCalledTimes(1);
  });
});

describe("ChatsPanel contextual modes", () => {
  it("renders only chats sections in chats mode", () => {
    render(
      <ChatsPanel
        mode="chats"
        grouping={sidebarGrouping([sampleChat])}
        projects={[sampleProject]}
        channels={[sampleChannel]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
      />,
    );

    expect(screen.getByText("Daily sync")).toBeDefined();
    expect(screen.queryByRole("region", { name: "Projects" })).toBeNull();
    expect(screen.queryByText("engineering")).toBeNull();
  });

  it("renders direct channel list in channels mode and empty state when empty", () => {
    const onOpenChannel = vi.fn();
    const { rerender } = render(
      <ChatsPanel
        mode="channels"
        grouping={sidebarGrouping([sampleChat])}
        projects={[sampleProject]}
        channels={[sampleChannel]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
        onOpenChannel={onOpenChannel}
      />,
    );

    expect(screen.getByText("engineering")).toBeDefined();
    expect(screen.getByText("3")).toBeDefined();
    expect(screen.queryByText("Daily sync")).toBeNull();
    expect(screen.queryByText("Launch Plan")).toBeNull();

    fireEvent.click(screen.getByText("engineering"));
    expect(onOpenChannel).toHaveBeenCalledWith("ch1");

    rerender(
      <ChatsPanel
        mode="channels"
        grouping={sidebarGrouping([])}
        channels={[]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
      />,
    );
    expect(screen.getByText("No channels yet.")).toBeDefined();
  });

  it("renders only projects in projects mode", () => {
    render(
      <ChatsPanel
        mode="projects"
        grouping={sidebarGrouping([sampleChat])}
        projects={[sampleProject]}
        channels={[sampleChannel]}
        loadingChats={false}
        chatId={null}
        onOpenChat={() => {}}
      />,
    );

    expect(screen.getByText("Launch Plan")).toBeDefined();
    expect(screen.queryByText("Daily sync")).toBeNull();
    expect(screen.queryByText("engineering")).toBeNull();
  });
});
