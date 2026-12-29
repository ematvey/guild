// The workspace sidebar column: its dual-pane icon rail, contextual panel,
// mobile sheet, search dialog and account menu. It owns its store subscriptions
// (chats, projects, channels, tasks, spaces, machines, agents, connections) so
// chat state never renders it.
import { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Add01Icon,
  ArrowUp02Icon,
  Calendar03Icon,
  DashboardSquare01Icon,
  LaptopPhoneSyncIcon,
  Layers01Icon,
  PackageIcon,
  Robot01Icon,
  Task01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Sheet, SheetContent, SheetTitle } from "@guild/ui/components/sheet";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { useAgentList } from "../../agents/agents-store";
import { useAdminProfiles } from "../../org/runtime/profiles-store";
import { useWorkProfiles } from "../work-profiles-store";
import { useChannelList } from "../../channels/channels-store";
import { useAllTasks } from "../../channels/channel-tasks-store";
import { useMemberConnections } from "../../connections/connections-store";
import { useSpaces } from "../../spaces/spaces-store";
import { useWorkspaceIdentity } from "../../../lib/workspace-store";
import { Sidebar, type useSidebar } from "../../sidebar/sidebar";
import { OrgSettingsPanel, SettingsPanel } from "../../sidebar/settings-panel";
import { WorkspaceRail, isDesktopShell, type SidebarSectionMode } from "../../sidebar/workspace-rail";
import { SidebarMenu, type RailTab } from "../../sidebar-rail";
import { CloseSidebarButton } from "../../sidebar/chrome";
import { TITLE_BAR_INSET, TOP_ROW, titleBarDragDeep } from "../../../lib/titlebar";
import type { PickedProject } from "../../projects/projects";
import { GlobalSearchDialog } from "../../search/GlobalSearchDialog";
import { SidebarSurface } from "./sidebar-surface";
import { chatsStore } from "../chat-stores";
import { CHAT_ROOT, isOrgRoute, isPersonalSettingsRoute, type ChatRoute, type RoutePatch } from "../route";

export type SidebarState = ReturnType<typeof useSidebar>;

const PANEL_TITLE: Record<SidebarSectionMode, string> = {
  chats: "Chats",
  channels: "Channels",
  work: "Work",
  agents: "Agents",
  knowledge: "Knowledge",
};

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
  const channels = useChannelList();
  const { tasks } = useAllTasks();
  const { spaces, ready: spacesReady } = useSpaces();
  const adminProfiles = useAdminProfiles();
  const workProfiles = useWorkProfiles();
  const sidebarAgents = useMemo(() => {
    if (role === "admin" && adminProfiles.profiles.length > 0) {
      return adminProfiles.profiles;
    }
    return workProfiles.profiles;
  }, [role, adminProfiles.profiles, workProfiles.profiles]);
  const workspace = useWorkspaceIdentity();

  const blockedCount = useMemo(
    () => (chats ?? []).filter((c) => !c.archived && !c.deleted && c.blocked === true).length,
    [chats],
  );
  const hasUnreadChannels = useMemo(
    () => (channels ?? []).some((c) => !c.archived && c.unread_count > 0 && c.id !== route.channels?.channelId),
    [channels, route.channels?.channelId],
  );
  const { activeTasksCount, needsReviewCount, attentionTaskCount } = useMemo(() => {
    let active = 0;
    let needsReview = 0;
    let attentionTasks = 0;
    for (const task of tasks) {
      if (task.status !== "done") active += 1;
      if (task.status === "needs_review") needsReview += 1;
      if (task.status === "needs_review" || task.status === "blocked") attentionTasks += 1;
    }
    return {
      activeTasksCount: active,
      needsReviewCount: needsReview,
      attentionTaskCount: attentionTasks,
    };
  }, [tasks]);

  const isUtilityRoute = Boolean(route.attentionPage || route.connectionsPage);
  const isProjectThread = route.chatId !== null && route.projectId !== null;
  const routeMode: SidebarSectionMode = route.channels
    ? "channels"
    : route.agentsPage
      ? "agents"
      : route.tasksPage || projectsDestination || (route.projectId !== null && route.chatId === null)
        ? "work"
        : (route.spaces && !route.spaces.management) || route.apps || route.skills
          ? "knowledge"
          : "chats";

  const [panelMode, setPanelMode] = useState<SidebarSectionMode>(routeMode);
  const [utilityPanelOpen, setUtilityPanelOpen] = useState(false);
  const prevRouteModeRef = useRef<SidebarSectionMode>(routeMode);
  useEffect(() => {
    if (isUtilityRoute) {
      setUtilityPanelOpen(false);
      return;
    }
    setUtilityPanelOpen(false);
    // Opening a project's chat from Chats stays in Chats; opening it from Work stays in Work.
    if (isProjectThread && (panelMode === "chats" || panelMode === "work")) {
      prevRouteModeRef.current = panelMode;
      return;
    }
    if (prevRouteModeRef.current !== routeMode) {
      prevRouteModeRef.current = routeMode;
      setPanelMode(routeMode);
    }
  }, [isUtilityRoute, isProjectThread, panelMode, routeMode, route.attentionPage, route.connectionsPage]);

  const effectiveCollapsed = sidebar.collapsed || (isUtilityRoute && !utilityPanelOpen);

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
  const openAgents = useCallback(
    (profileId: string | null = null) => {
      closeMobile();
      pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, agentsPage: true, agentsProfileId: profileId });
    },
    [pushRoute, isMobile, onMobileOpenChange],
  );
  const handleSelectMode = (mode: SidebarSectionMode) => {
    if (mode === "agents") {
      setPanelMode("agents");
      setUtilityPanelOpen(false);
      if (!isMobile) sidebar.setCollapsed(false);
      if (!route.agentsPage) {
        pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, agentsPage: true, agentsProfileId: null });
      }
      return;
    }
    if (isMobile) {
      setPanelMode(mode);
      return;
    }
    if (panelMode === mode && !effectiveCollapsed) {
      if (isUtilityRoute) setUtilityPanelOpen(false);
      else sidebar.toggleCollapsed();
      return;
    }
    setPanelMode(mode);
    if (isUtilityRoute) setUtilityPanelOpen(true);
    sidebar.setCollapsed(false);
  };

  // Numbered rail switching shortcuts: Cmd/Ctrl + 1..6 on desktop, Alt + 1..6 on web
  // so browser tab switching is never hijacked.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      const desktop = isDesktopShell();
      const modMatch = desktop
        ? (e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey
        : e.altKey && !e.metaKey && !e.ctrlKey && !e.shiftKey;
      if (!modMatch) return;
      switch (e.code) {
        case "Digit1":
          e.preventDefault();
          setPanelMode("chats");
          setUtilityPanelOpen(false);
          if (!isMobile) sidebar.setCollapsed(false);
          if (route.channels || route.agentsPage || route.tasksPage || route.attentionPage || route.connectionsPage || route.spaces || route.apps || route.skills) {
            pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null });
          }
          break;
        case "Digit2":
          e.preventDefault();
          setPanelMode("channels");
          setUtilityPanelOpen(false);
          if (!isMobile) sidebar.setCollapsed(false);
          if (!route.channels) onOpenChannelsHome();
          break;
        case "Digit3":
          e.preventDefault();
          setPanelMode("work");
          setUtilityPanelOpen(false);
          if (!isMobile) sidebar.setCollapsed(false);
          if (!route.tasksPage && !projectsDestination && route.projectId === null) onOpenTasks();
          break;
        case "Digit4":
          e.preventDefault();
          setPanelMode("agents");
          setUtilityPanelOpen(false);
          if (!isMobile) sidebar.setCollapsed(false);
          if (!route.agentsPage) {
            pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, agentsPage: true, agentsProfileId: null });
          }
          break;
        case "Digit5":
          e.preventDefault();
          setPanelMode("knowledge");
          setUtilityPanelOpen(false);
          if (!isMobile) sidebar.setCollapsed(false);
          if (!route.spaces && !route.apps && !route.skills) onTabChange("spaces");
          break;
        case "Digit6":
          e.preventDefault();
          setUtilityPanelOpen(false);
          onOpenAttention();
          break;
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [
    isMobile,
    sidebar.setCollapsed,
    route.channels,
    route.agentsPage,
    route.tasksPage,
    route.attentionPage,
    route.connectionsPage,
    route.spaces,
    route.apps,
    route.skills,
    route.projectId,
    projectsDestination,
    pushRoute,
    onOpenChannelsHome,
    onOpenTasks,
    onTabChange,
    onOpenAttention,
  ]);

  const handleToggleDesktopSidebar = () => {
    if (isUtilityRoute) {
      if (effectiveCollapsed) {
        setUtilityPanelOpen(true);
        sidebar.setCollapsed(false);
      } else {
        setUtilityPanelOpen(false);
      }
      return;
    }
    sidebar.toggleCollapsed();
  };

  const renderSidebarSurface = (mode: "chats" | "channels" | "projects") => (
    <SidebarSurface
      mode={mode}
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

  const headerAction =
    panelMode === "chats"
      ? {
          label: "New chat",
          onClick: () => {
            closeMobile();
            onNewChat();
          },
        }
      : panelMode === "channels"
        ? {
            label: "New channel",
            onClick: () => {
              closeMobile();
              onNewChannel();
            },
          }
        : panelMode === "work"
          ? {
              label: "Tasks",
              onClick: () => {
                closeMobile();
                onOpenTasks();
              },
            }
          : panelMode === "agents"
            ? {
                label: role === "admin" ? "New agent" : "All agents",
                onClick: () => openAgents(role === "admin" ? "new" : null),
              }
            : {
                label: "Spaces",
                onClick: () => {
                  closeMobile();
                  onTabChange("spaces");
                },
              };

  const contextualHeader = (
    <div
      {...titleBarDragDeep}
      className={`flex shrink-0 items-center justify-between border-b border-border/40 px-3 ${TOP_ROW}`}
    >
      <span className="text-sm font-semibold text-sidebar-foreground">{PANEL_TITLE[panelMode]}</span>
      <div className="flex items-center gap-0.5">
        <Button
          variant="ghost"
          size="icon"
          aria-label={headerAction.label}
          title={headerAction.label}
          onClick={headerAction.onClick}
          className="size-7 rounded-md text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground"
        >
          <Icon icon={Add01Icon} className="size-4" aria-hidden="true" />
        </Button>
        {isMobile && <CloseSidebarButton onClose={() => onMobileOpenChange(false)} />}
      </div>
    </div>
  );

  const routinesActive = route.agents?.view === "agent" && route.agents.personalRoutines === true;
  const spacesHomeActive = Boolean(route.spaces && !route.spaces.management && !route.spaces.spaceId);
  const appsActive = Boolean(route.apps && !route.apps.management);
  const skillsActive = Boolean(route.skills && !route.skills.management);

  const contextualBody =
    panelMode === "chats" ? (
      <div className="flex min-h-full flex-col">
        <div className="flex-1">{renderSidebarSurface("chats")}</div>
        <div className="mt-2 border-t border-border/40 px-2 py-2">
          <Button
            variant="ghost"
            size="sm"
            aria-current={routinesActive ? "page" : undefined}
            onClick={openRoutines}
            className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-muted-foreground hover:text-sidebar-foreground pointer-coarse:h-10"
          >
            <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
              <Icon icon={Calendar03Icon} aria-hidden="true" className="size-4" />
            </span>
            <FadeText>Routines</FadeText>
          </Button>
        </div>
      </div>
    ) : panelMode === "channels" ? (
      renderSidebarSurface("channels")
    ) : panelMode === "work" ? (
      <div className="flex flex-col">
        <div className="space-y-0.5 px-2 py-2">
          <Button
            variant="ghost"
            size="sm"
            aria-current={route.tasksPage === true ? "page" : undefined}
            onClick={() => {
              closeMobile();
              onOpenTasks();
            }}
            className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
          >
            <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
              <Icon icon={Task01Icon} aria-hidden="true" className="size-4" />
            </span>
            <FadeText>All tasks</FadeText>
            {activeTasksCount > 0 && (
              <span className="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">{activeTasksCount}</span>
            )}
          </Button>
          {needsReviewCount > 0 && (
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                closeMobile();
                onOpenTasks();
              }}
              className="group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
            >
              <span className="inline-flex w-4 shrink-0 items-center justify-center">
                <span aria-hidden="true" className="size-1.5 rounded-full bg-violet-500" />
              </span>
              <FadeText>Needs review</FadeText>
              <span className="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">{needsReviewCount}</span>
            </Button>
          )}
        </div>
      </div>
    ) : panelMode === "agents" ? (
      <div className="flex flex-col">
        <div className="space-y-0.5 px-2 py-2">
          <button
            type="button"
            aria-current={route.agentsPage && !route.agentsProfileId ? "page" : undefined}
            onClick={() => openAgents(null)}
            className={`flex h-7 w-full items-center rounded-md px-2 text-left text-xs font-medium transition-colors pointer-coarse:h-9 ${
              route.agentsPage && !route.agentsProfileId
                ? "bg-sidebar-accent text-sidebar-foreground"
                : "text-muted-foreground hover:text-sidebar-foreground"
            }`}
          >
            <FadeText className="whitespace-nowrap">All agents</FadeText>
          </button>
          {sidebarAgents.length === 0 ? (
            <p className="px-2 py-1 text-sm text-muted-foreground">No agents yet.</p>
          ) : (
            sidebarAgents.map((agent) => {
              const isActive =
                route.agentsPage === true &&
                (route.agentsProfileId === agent.id || route.agentsProfileId === agent.slug);
              const isSingleton = (agent as { session_mode?: string }).session_mode === "singleton";
              return (
                <button
                  key={agent.id}
                  type="button"
                  aria-current={isActive ? "page" : undefined}
                  onClick={() => openAgents(agent.id)}
                  className={`flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-sm transition-colors pointer-coarse:h-10 ${
                    isActive
                      ? "bg-sidebar-accent font-medium text-sidebar-foreground"
                      : "text-sidebar-foreground/80 hover:bg-sidebar-accent hover:text-sidebar-foreground"
                  }`}
                >
                  <Icon icon={Robot01Icon} className="size-3.5 shrink-0 text-blue-500 dark:text-blue-400" aria-hidden="true" />
                  <FadeText className="min-w-0 flex-1 whitespace-nowrap">{agent.label}</FadeText>
                  {isSingleton && (
                    <span
                      title="Persistent unified brain"
                      aria-hidden="true"
                      className="size-1.5 shrink-0 rounded-full bg-emerald-500"
                    />
                  )}
                </button>
              );
            })
          )}
        </div>
        {role === "admin" && (
          <>
            <div aria-hidden="true" className="mx-2 my-1 h-px bg-border/50" />
            <div className="space-y-0.5 px-2 py-2">
              <Button
                variant="ghost"
                size="sm"
                onClick={() => {
                  closeMobile();
                  pushRoute({ tab: "settings", settingsSection: "executors", settingsDetail: null });
                }}
                className="group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
              >
                <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
                  <Icon icon={LaptopPhoneSyncIcon} aria-hidden="true" className="size-4" />
                </span>
                <FadeText>Team Machines</FadeText>
              </Button>
            </div>
          </>
        )}
      </div>
    ) : (
      <div className="flex flex-col">
        <div className="space-y-0.5 px-2 py-2">
          <button
            type="button"
            aria-current={spacesHomeActive ? "page" : undefined}
            onClick={() => {
              closeMobile();
              onTabChange("spaces");
            }}
            className={`flex h-7 w-full items-center rounded-md px-2 text-left text-xs font-medium transition-colors pointer-coarse:h-9 ${
              spacesHomeActive
                ? "bg-sidebar-accent text-sidebar-foreground"
                : "text-muted-foreground hover:text-sidebar-foreground"
            }`}
          >
            <FadeText className="whitespace-nowrap">Spaces</FadeText>
          </button>
          {!spacesReady && spaces.length === 0 ? (
            <SkeletonRows rows={2} className="[&>div]:h-8 [&>div]:px-2" />
          ) : spaces.length === 0 ? (
            <p className="px-2 py-1 text-sm text-muted-foreground">No spaces yet.</p>
          ) : (
            spaces.map((space) => {
              const isActive = route.spaces?.spaceId === space.id && !route.spaces?.management;
              return (
                <button
                  key={space.id}
                  type="button"
                  aria-current={isActive ? "page" : undefined}
                  onClick={() => {
                    closeMobile();
                    pushRoute({ spaces: { spaceId: space.id } });
                  }}
                  className={`flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-sm transition-colors pointer-coarse:h-10 ${
                    isActive
                      ? "bg-sidebar-accent font-medium text-sidebar-foreground"
                      : "text-sidebar-foreground/80 hover:bg-sidebar-accent hover:text-sidebar-foreground"
                  }`}
                >
                  <Icon icon={Layers01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                  <FadeText className="min-w-0 flex-1 whitespace-nowrap">{space.name}</FadeText>
                </button>
              );
            })
          )}
        </div>
        <div aria-hidden="true" className="mx-2 my-1 h-px bg-border/50" />
        <div className="space-y-0.5 px-2 py-2">
          <Button
            variant="ghost"
            size="sm"
            aria-current={appsActive ? "page" : undefined}
            onClick={() => {
              closeMobile();
              onTabChange("apps");
            }}
            className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
          >
            <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
              <Icon icon={DashboardSquare01Icon} aria-hidden="true" className="size-4" />
            </span>
            <FadeText>Apps</FadeText>
          </Button>
          <Button
            variant="ghost"
            size="sm"
            aria-current={skillsActive ? "page" : undefined}
            onClick={() => {
              closeMobile();
              onTabChange("skills");
            }}
            className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
          >
            <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
              <Icon icon={PackageIcon} aria-hidden="true" className="size-4" />
            </span>
            <FadeText>Customize</FadeText>
          </Button>
        </div>
      </div>
    );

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
          contextualBody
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
              element?.querySelector<HTMLButtonElement>("button")?.focus({ preventScroll: true });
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

  const menuProps = {
    onOpenSettings: (section: string) => {
      closeMobile();
      onOpenSettings(section);
    },
    onSetupDevice: () => {
      closeMobile();
      pushRoute({ overlay: { kind: "device" } });
    },
    onOpenOrgSettings: onOpenOrgSettings
      ? () => {
          closeMobile();
          onOpenOrgSettings();
        }
      : undefined,
    onOpenHelp: () => {
      closeMobile();
      pushRoute({ ...CHAT_ROOT, overlay: { kind: "onboard" } });
    },
    email,
    displayName,
    avatarUrl,
    onSignOut,
    onAddWorkspace,
    workspaceName: workspace?.name,
  };

  const menu = <SidebarMenu {...menuProps} />;
  const compactMenu = <SidebarMenu {...menuProps} compact />;

  const workspaceRail = (
    <WorkspaceRail
      activeMode={panelMode}
      onSelectMode={handleSelectMode}
      onToggleSidebar={!isMobile ? handleToggleDesktopSidebar : undefined}
      sidebarExpanded={!effectiveCollapsed}
      hasUnreadChannels={hasUnreadChannels}
      needsReviewCount={needsReviewCount}
      agentsCount={sidebarAgents.length}
      attentionActive={route.attentionPage === true}
      attentionCount={blockedCount + attentionTaskCount}
      onOpenAttention={() => {
        closeMobile();
        setUtilityPanelOpen(false);
        onOpenAttention();
      }}
      onOpenSearch={openSearch}
      connectionsActive={route.connectionsPage === true}
      requiredConnectionsCount={requiredMissingCount}
      onOpenConnections={() => {
        closeMobile();
        setUtilityPanelOpen(false);
        onOpenConnections();
      }}
      footer={compactMenu}
    />
  );

  return (
    <>
      {isMobile ? (
        <Sheet open={mobileOpen} onOpenChange={onMobileOpenChange}>
          <SheetContent
            id="work-sidebar"
            side="left"
            onOpenAutoFocus={(e) => e.preventDefault()}
            className={`guild-sidebar-theme gap-0 bg-sidebar p-0 pt-[env(safe-area-inset-top)] pb-[env(safe-area-inset-bottom)] ${
              sidebarMode === "main" ? "w-80 max-w-[90vw]" : "w-72 max-w-[85vw]"
            }`}
            hideClose
          >
            <SheetTitle className="sr-only">Guild sidebar</SheetTitle>
            {sidebarMode === "main" ? (
              <div className="flex min-h-0 flex-1">
                {workspaceRail}
                <div className="flex min-h-0 min-w-0 flex-1 flex-col">
                  {contextualHeader}
                  {sidebarBody}
                </div>
              </div>
            ) : (
              <>
                {sidebarBody}
                {menu}
              </>
            )}
          </SheetContent>
        </Sheet>
      ) : sidebarMode === "main" ? (
        <div className="flex min-h-0 shrink-0">
          {workspaceRail}
          <Sidebar
            collapsed={effectiveCollapsed}
            width={sidebar.width}
            resizing={sidebar.resizing}
            startDrag={sidebar.startDrag}
          >
            <div className={`flex min-h-0 flex-1 flex-col ${TITLE_BAR_INSET}`}>
              {contextualHeader}
              {sidebarBody}
            </div>
          </Sidebar>
        </div>
      ) : (
        <Sidebar
          collapsed={false}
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
