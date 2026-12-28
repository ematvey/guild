// The workspace sidebar column: its navigation, chat history, mobile sheet,
// search dialog and account menu. It owns its store subscriptions (chats,
// projects, machines, agents, connections) so chat state never renders it.
import { memo, useCallback, useRef } from "react";
import { ArrowUp02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { Sheet, SheetContent, SheetTitle } from "@guild/ui/components/sheet";
import { useAgentList } from "../../agents/agents-store";
import { useMemberConnections } from "../../connections/connections-store";
import { useWorkspaceIdentity } from "../../../lib/workspace-store";
import { Sidebar, type useSidebar } from "../../sidebar/sidebar";
import { OrgSettingsPanel, SettingsPanel } from "../../sidebar/settings-panel";
import { SidebarMenu, WorkNavigation, WorkSidebarHeader, type RailTab } from "../../sidebar-rail";
import type { PickedProject } from "../../projects/projects";
import { GlobalSearchDialog } from "../../search/GlobalSearchDialog";
import { SidebarSurface } from "./sidebar-surface";
import { chatsStore } from "../chat-stores";
import { CHAT_ROOT, isOrgRoute, isPersonalSettingsRoute, type ChatRoute, type RoutePatch } from "../route";

export type SidebarState = ReturnType<typeof useSidebar>;

export const ThreadSidebar = memo(function ThreadSidebar({
  route,
  pushRoute,
  isMobile,
  mobileOpen,
  onMobileOpenChange,
  sidebar,
  sidebarScrolled,
  setSidebarScrolled,
  historyFilter,
  chatId,
  projectId,
  projectsDestination,
  onOpenChannel,
  onOpenChannelsHome,
  onNewChannel,
  onNewChat,
  onNewChatInProject,
  onOpenProject,
  onHistoryFilter,
  onOpenChat,
  onOpenChatDeleted,
  onNewProject,
  onTabChange,
  onOpenSettings,
  onOpenOrgSettings,
  onBackToApp,
  onOpenConnections,
  onOpenAttention,
  onOpenTasks,
  email,
  displayName,
  avatarUrl,
  role,
  memberId,
  onSignOut,
  onAddWorkspace,
}: {
  route: ChatRoute;
  pushRoute: (next: RoutePatch) => void;
  isMobile: boolean;
  mobileOpen: boolean;
  onMobileOpenChange: (open: boolean) => void;
  sidebar: SidebarState;
  sidebarScrolled: boolean;
  setSidebarScrolled: (scrolled: boolean) => void;
  historyFilter: ChatRoute["historyFilter"];
  chatId: string | null;
  projectId: string | null;
  projectsDestination: boolean;
  onOpenChannel: (channelId: string) => void;
  onOpenChannelsHome: () => void;
  onNewChannel: () => void;
  onNewChat: () => void;
  onNewChatInProject: (project: PickedProject) => void;
  onOpenProject: (projectId: string) => void;
  onHistoryFilter: (historyFilter: ChatRoute["historyFilter"] | null) => void;
  onOpenChat: (chatId: string, messageSeq?: number | null) => void;
  onOpenChatDeleted: () => void;
  onNewProject: () => void;
  onTabChange: (tab: RailTab) => void;
  onOpenSettings: (section: string) => void;
  onOpenOrgSettings?: () => void;
  onBackToApp: () => void;
  onOpenConnections: () => void;
  onOpenAttention: () => void;
  onOpenTasks: () => void;
  email: string;
  displayName?: string | null;
  avatarUrl?: string | null;
  role: string;
  memberId: string | null;
  onSignOut: () => void;
  onAddWorkspace?: (baseUrl?: string) => void;
}) {
  const allAgents = useAgentList();
  const personalAgent = memberId
    ? allAgents?.find((item) => item.is_personal && item.owner_user_id === memberId && item.status === "active")
    : undefined;
  const { requiredMissingCount } = useMemberConnections();
  const chats = chatsStore.use();
  const blockedCount = (chats ?? []).filter((c) => !c.archived && !c.deleted && c.blocked === true).length;
  const workspace = useWorkspaceIdentity();
  const scroller = useRef<HTMLDivElement | null>(null);
  const syncSidebarScroll = useCallback(
    (element: HTMLDivElement | null) => {
      scroller.current = element;
      if (element) setSidebarScrolled(element.scrollTop > 0);
    },
    [setSidebarScrolled],
  );

  const closeMobile = () => {
    if (isMobile) onMobileOpenChange(false);
  };
  const openSearch = () => {
    closeMobile();
    pushRoute({ searchOpen: true });
  };
  const openProjects = () => {
    closeMobile();
    pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, projectsPage: true });
  };
  const openRoutines = () => {
    closeMobile();
    pushRoute({
      ...CHAT_ROOT,
      agents: {
        view: "agent",
        agentId: personalAgent?.id ?? "me",
        tab: "routines",
        personalRoutines: true,
      },
    });
  };
  const railTab: RailTab = route.skills
    ? "skills"
    : route.apps
      ? "apps"
      : route.spaces && !route.spaces.management
        ? "spaces"
        : route.tab;
  const workNavigation = (
    <WorkNavigation
      active={
        route.attentionPage
          ? "attention"
          : route.tasksPage
            ? "tasks"
            : route.connectionsPage
            ? "connections"
            : projectsDestination
              ? "projects"
              : route.agents?.view === "agent" && route.agents.personalRoutines
                ? "routines"
                : railTab
      }
      onNewChat={() => {
        closeMobile();
        onNewChat();
      }}
      showNewChatShortcut={!isMobile}
      onSearch={openSearch}
      onAttention={() => {
        closeMobile();
        onOpenAttention();
      }}
      attentionCount={blockedCount}
      onTasks={() => {
        closeMobile();
        onOpenTasks();
      }}
      onProjects={openProjects}
      onConnections={onOpenConnections}
      requiredConnectionsCount={requiredMissingCount}
      onTabChange={onTabChange}
      onOpenRoutines={openRoutines}
    />
  );

  const renderSidebar = () => (
    <SidebarSurface
      historyFilter={historyFilter}
      onHistoryFilter={onHistoryFilter}
      chatId={chatId}
      projectId={projectId}
      channelId={route.channels?.channelId ?? null}
      channelsPageActive={route.channels !== undefined && route.channels !== null && route.channels.channelId === null}
      onOpenChannel={(id) => {
        closeMobile();
        onOpenChannel(id);
      }}
      onOpenChannelsHome={() => {
        closeMobile();
        onOpenChannelsHome();
      }}
      onNewChannel={() => {
        closeMobile();
        onNewChannel();
      }}
      onOpenChat={onOpenChat}
      onNewChatInProject={onNewChatInProject}
      onNewProject={onNewProject}
      onOpenProject={onOpenProject}
      onOpenProjectsDirectory={openProjects}
      projectsPageActive={projectsDestination}
      onOpenChatDeleted={onOpenChatDeleted}
      onOpenChatMoved={(nextProjectId) => pushRoute({ projectId: nextProjectId })}
    />
  );

  const sidebarMode: "main" | "settings" | "org" =
    isOrgRoute(route) && role === "admin" ? "org" : isPersonalSettingsRoute(route) ? "settings" : "main";

  const handleBackToApp = () => {
    closeMobile();
    onBackToApp();
  };

  const closeDrawer = isMobile ? () => onMobileOpenChange(false) : undefined;

  const sidebarBody = (
    <div className="relative flex min-h-0 flex-1 flex-col">
      <div
        ref={syncSidebarScroll}
        onScroll={(event) => setSidebarScrolled(event.currentTarget.scrollTop > 0)}
        className="work-sidebar-scroll min-h-0 flex-1 overflow-x-hidden overflow-y-auto overscroll-none"
      >
        {sidebarMode === "settings" ? (
          <SettingsPanel
            activeSection={route.settingsSection}
            onSelectSection={(section) => {
              closeMobile();
              onOpenSettings(section);
            }}
            onBackToApp={handleBackToApp}
            onClose={closeDrawer}
          />
        ) : sidebarMode === "org" ? (
          <OrgSettingsPanel
            route={route}
            workspaceName={workspace?.name}
            onNavigate={(patch) => {
              closeMobile();
              pushRoute(patch);
            }}
            onBackToApp={handleBackToApp}
            onClose={closeDrawer}
          />
        ) : (
          <>
            {workNavigation}
            {renderSidebar()}
          </>
        )}
      </div>
      {sidebarScrolled && (
        <Button
          variant="ghost"
          size="icon"
          aria-label="Scroll sidebar to top"
          title="Scroll sidebar to top"
          className="absolute right-2 top-2 z-20 size-8 rounded-full border border-border bg-sidebar text-muted-foreground shadow-sm hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:bg-sidebar-accent focus-visible:text-sidebar-foreground"
          onClick={(event) => {
            const element = scroller.current;
            if (event.detail === 0)
              element?.querySelector<HTMLButtonElement>("nav button")?.focus({ preventScroll: true });
            element?.scrollTo({
              top: 0,
              behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches ? "instant" : "smooth",
            });
          }}
        >
          <Icon icon={ArrowUp02Icon} aria-hidden="true" />
        </Button>
      )}
    </div>
  );

  const menu = (
    <SidebarMenu
      onOpenSettings={(section) => {
        closeMobile();
        onOpenSettings(section);
      }}
      onSetupDevice={() => {
        closeMobile();
        pushRoute({ overlay: { kind: "device" } });
      }}
      onOpenOrgSettings={
        onOpenOrgSettings
          ? () => {
              closeMobile();
              onOpenOrgSettings();
            }
          : undefined
      }
      onOpenHelp={() => {
        closeMobile();
        pushRoute({ ...CHAT_ROOT, overlay: { kind: "onboard" } });
      }}
      email={email}
      displayName={displayName}
      avatarUrl={avatarUrl}
      onSignOut={onSignOut}
      onAddWorkspace={onAddWorkspace}
      workspaceName={workspace?.name}
    />
  );

  return (
    <>
      {isMobile ? (
        <Sheet open={mobileOpen} onOpenChange={onMobileOpenChange}>
          <SheetContent
            id="work-sidebar"
            side="left"
            className="guild-sidebar-theme w-72 max-w-[85vw] gap-0 bg-sidebar p-0 pt-[env(safe-area-inset-top)] pb-[env(safe-area-inset-bottom)]"
            hideClose
          >
            <SheetTitle className="sr-only">Guild sidebar</SheetTitle>
            {sidebarMode === "main" && (
              <WorkSidebarHeader onClose={() => onMobileOpenChange(false)} showDivider={sidebarScrolled} />
            )}
            {sidebarBody}
            {menu}
          </SheetContent>
        </Sheet>
      ) : (
        <Sidebar
          collapsed={sidebarMode !== "main" ? false : sidebar.collapsed}
          width={sidebar.width}
          resizing={sidebar.resizing}
          startDrag={sidebar.startDrag}
        >
          {sidebarBody}
          {menu}
        </Sidebar>
      )}
      <GlobalSearchDialog
        open={route.searchOpen === true}
        onOpenChange={(open) => {
          if (!open) pushRoute({ searchOpen: false });
        }}
        chatId={chatId}
        personalAgentId={personalAgent?.id ?? null}
        onOpenChat={onOpenChat}
        onOpenProject={onOpenProject}
        onNewChat={onNewChat}
        onNewProject={onNewProject}
        onNavigate={(patch) => {
          closeMobile();
          pushRoute(patch);
        }}
      />
    </>
  );
});
