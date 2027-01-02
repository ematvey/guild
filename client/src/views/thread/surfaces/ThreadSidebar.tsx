// The workspace sidebar column: its dual-pane icon rail, contextual panel,
// mobile sheet, search dialog and account menu. It owns its store subscriptions
// (chats, projects, channels, tasks, spaces, machines, agents, connections) so
// chat state never renders it.
import {
  memo,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
} from "react";
import {
  Add01Icon,
  ArrowUp02Icon,
  AtIcon,
  Calendar03Icon,
  CheckmarkCircle02Icon,
  DashboardSquare01Icon,
  Folder01Icon,
  HashtagIcon,
  LaptopPhoneSyncIcon,
  Layers01Icon,
  LockIcon,
  Message01Icon,
  PackageIcon,
  Robot01Icon,
  Task01Icon,
  UserGroupIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Sheet, SheetContent, SheetTitle } from "@guild/ui/components/sheet";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { useAgentList } from "../../agents/agents-store";
import { listBoards, type Board } from "../../../lib/api/boards";
import type { ChannelTask } from "../../../lib/api/channel-tasks";
import { activeSwarmRows } from "../../agents/active-swarms";
import { listSwarmsWithInstances, type AgentSwarm, type SwarmInstance } from "../../../lib/api/swarms";
import { useAdminProfiles } from "../../org/runtime/profiles-store";
import { useWorkProfiles } from "../work-profiles-store";
import { useChannelList } from "../../channels/channels-store";
import { useAllTasks } from "../../channels/channel-tasks-store";
import { TaskStatusIcon } from "../../channels/ChannelBoardView";
import {
  INBOX_FILTER_TABS,
  formatInboxRelativeTime,
  useInboxItems,
  type InboxFilter,
} from "../../attention/AttentionPage";
import { decisionTarget, taskInboxItems } from "../../attention/task-inbox";
import { useUnreadMentionCount } from "../../attention/inbox-mentions-store";
import {
  setSyncedBoards,
  setSyncedSwarmInstances,
  setSyncedSwarms,
  useSyncedBoards,
  useSyncedSwarmInstances,
  useSyncedSwarms,
} from "../../../lib/workspace-sync-store";
import { useMemberConnections } from "../../connections/connections-store";
import { useSpaces } from "../../spaces/spaces-store";
import { ActiveSpaceSidebarPanel, type SpaceWorkspaceNavigateTarget } from "../../spaces/SpacesPage";
import { SPACES_HOME, type SpacesRoute } from "../../spaces/spaces-route";
import { useWorkspaceIdentity } from "../../../lib/workspace-store";
import { Sidebar, type useSidebar } from "../../sidebar/sidebar";
import { OrgSettingsPanel, SettingsPanel } from "../../sidebar/settings-panel";
import { WorkspaceRail, isDesktopShell, type SidebarSectionMode } from "../../sidebar/workspace-rail";
import { SidebarMenu, type RailTab } from "../../sidebar-rail";
import { CloseSidebarButton } from "../../sidebar/chrome";
import { RAIL_TRAFFIC_LIGHTS_INSET, TOP_ROW, titleBarDrag, titleBarDragDeep } from "../../../lib/titlebar";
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
  inbox: "Inbox",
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
  onNewBoard,
  onEffectiveCollapsedChange,
  email,
  displayName,
  avatarUrl,
  role,
  memberId,
  onSignOut,
  onAddWorkspace,
}: {
  route: ChatRoute;
  pushRoute: (next: RoutePatch, opts?: { replace?: boolean }) => void;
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
  onNewBoard?: () => void;
  onEffectiveCollapsedChange?: (collapsed: boolean) => void;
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
  const { tasks, loaded: tasksLoaded } = useAllTasks();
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
  const { allTasksCount, boardTaskCounts, needsReviewCount, attentionTaskCount } = useMemo(() => {
    const byBoard = new Map<string, number>();
    let activeTasks = 0;
    let needsReview = 0;
    let attentionTasks = 0;
    for (const task of tasks) {
      if (task.status !== "done") {
        activeTasks += 1;
        const boardId = (task as ChannelTask & { board_id?: string | null }).board_id;
        if (boardId) {
          byBoard.set(boardId, (byBoard.get(boardId) ?? 0) + 1);
        }
      }
      if (task.status === "needs_review") needsReview += 1;
      attentionTasks += taskInboxItems(task, memberId).length;
    }
    return {
      allTasksCount: activeTasks,
      boardTaskCounts: byBoard,
      needsReviewCount: needsReview,
      attentionTaskCount: attentionTasks,
    };
  }, [tasks, memberId]);

  const isUtilityRoute = Boolean(route.connectionsPage);
  const routeMode: SidebarSectionMode = route.attentionPage
    ? "inbox"
    : route.channels
      ? "channels"
      : route.agentsPage
        ? "agents"
        : route.tasksPage ||
            projectsDestination ||
            (route.projectId !== null && route.chatId === null && !route.newChat)
          ? "work"
          : (route.spaces && !route.spaces.management) || route.apps || route.skills
            ? "knowledge"
            : "chats";

  // When on a non-utility route, the active rail section is ALWAYS derived
  // directly from the URL (`routeMode`). When on a utility route
  // (`/connections`), remember the last section only if the user explicitly
  // expands the collapsed sidebar. On mobile, switching tabs in WorkspaceRail
  // browses inside the open drawer without slamming it shut until the user
  // picks a concrete destination item.
  const [lastSectionMode, setLastSectionMode] = useState<SidebarSectionMode>(routeMode);
  const [utilityPanelOpen, setUtilityPanelOpen] = useState(false);
  const [mobileBrowseMode, setMobileBrowseMode] = useState<SidebarSectionMode | null>(null);
  useEffect(() => {
    setUtilityPanelOpen(false);
    setMobileBrowseMode(null);
    if (!isUtilityRoute) {
      setLastSectionMode(routeMode);
    }
  }, [isUtilityRoute, routeMode, route.connectionsPage]);

  useEffect(() => {
    if (!mobileOpen) {
      setMobileBrowseMode(null);
    }
  }, [mobileOpen]);

  const panelMode: SidebarSectionMode =
    isMobile && mobileBrowseMode ? mobileBrowseMode : isUtilityRoute ? lastSectionMode : routeMode;
  const effectiveCollapsed = sidebar.collapsed || (isUtilityRoute && !utilityPanelOpen);

  useEffect(() => {
    onEffectiveCollapsedChange?.(effectiveCollapsed);
  }, [effectiveCollapsed, onEffectiveCollapsedChange]);

  const inboxFilter: InboxFilter = route.attentionFilter ?? "all";
  const { filteredItems: inboxItems, getTaskSubtitle: getInboxTaskSubtitle } = useInboxItems(
    inboxFilter,
    panelMode === "inbox",
  );
  const unreadMentionCount = useUnreadMentionCount();
  const syncedBoards = useSyncedBoards();
  const syncedSwarms = useSyncedSwarms();
  const inboxListRef = useRef<HTMLDivElement | null>(null);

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
  const navigateToMode = useCallback(
    (mode: SidebarSectionMode) => {
      setUtilityPanelOpen(false);
      if (!isMobile) sidebar.setCollapsed(false);
      switch (mode) {
        case "chats":
          onTabChange("chats");
          break;
        case "channels":
          onOpenChannelsHome();
          break;
        case "work":
          onOpenTasks();
          break;
        case "agents":
          pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, agentsPage: true, agentsProfileId: null });
          break;
        case "knowledge":
          onTabChange("spaces");
          break;
        case "inbox":
          onOpenAttention();
          break;
      }
    },
    [isMobile, sidebar.setCollapsed, onTabChange, onOpenChannelsHome, onOpenTasks, onOpenAttention, pushRoute],
  );

  const handleSelectMode = (mode: SidebarSectionMode) => {
    // On mobile, tapping a WorkspaceRail tab switches the drawer's contextual
    // list while keeping the drawer OPEN so the user can pick a destination.
    if (isMobile) {
      setMobileBrowseMode(mode);
      return;
    }
    // Switching to another rail section (or leaving a utility route like Connections)
    // ALWAYS navigates to that section's URL so reload and back/forward restore it.
    if (isUtilityRoute || routeMode !== mode) {
      navigateToMode(mode);
      return;
    }
    // Re-clicking the already-active rail section toggles the desktop sidebar.
    sidebar.toggleCollapsed();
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
          if (isUtilityRoute || routeMode !== "chats") navigateToMode("chats");
          else if (!isMobile) sidebar.setCollapsed(false);
          break;
        case "Digit2":
          e.preventDefault();
          if (isUtilityRoute || routeMode !== "channels") navigateToMode("channels");
          else if (!isMobile) sidebar.setCollapsed(false);
          break;
        case "Digit3":
          e.preventDefault();
          if (isUtilityRoute || routeMode !== "work") navigateToMode("work");
          else if (!isMobile) sidebar.setCollapsed(false);
          break;
        case "Digit4":
          e.preventDefault();
          if (isUtilityRoute || routeMode !== "agents") navigateToMode("agents");
          else if (!isMobile) sidebar.setCollapsed(false);
          break;
        case "Digit5":
          e.preventDefault();
          if (isUtilityRoute || routeMode !== "knowledge") navigateToMode("knowledge");
          else if (!isMobile) sidebar.setCollapsed(false);
          break;
        case "Digit6":
          e.preventDefault();
          if (isUtilityRoute || routeMode !== "inbox") navigateToMode("inbox");
          else if (!isMobile) sidebar.setCollapsed(false);
          break;
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [isMobile, sidebar.setCollapsed, isUtilityRoute, routeMode, navigateToMode]);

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

  const [sidebarBoards, setSidebarBoards] = useState<Board[]>([]);
  const activeBoardId = useMemo(() => {
    if (!route.tasksPage) return null;
    if (route.tasksTaskId) {
      const task = tasks.find((t) => t.id === route.tasksTaskId) as
        | (ChannelTask & { board_id?: string | null })
        | undefined;
      if (task?.board_id) return task.board_id;
    }
    return route.tasksBoardId ?? null;
  }, [route.tasksPage, route.tasksBoardId, route.tasksTaskId, tasks]);
  const totalTasksCount = tasksLoaded ? allTasksCount : sidebarBoards.reduce((sum, board) => sum + board.task_count, 0);

  useEffect(() => {
    if (syncedBoards !== null) {
      setSidebarBoards(syncedBoards);
    }
  }, [syncedBoards]);

  useEffect(() => {
    if (panelMode !== "work") return;
    let cancelled = false;
    const load = () => {
      void listBoards()
        .then((rows) => {
          if (!cancelled) {
            const list = Array.isArray(rows) ? rows : [];
            setSyncedBoards(list);
            setSidebarBoards(list);
          }
        })
        .catch(() => {
          /* ignore */
        });
    };
    if (syncedBoards === null) {
      load();
    }
    window.addEventListener("guild:boards-changed", load);
    return () => {
      cancelled = true;
      window.removeEventListener("guild:boards-changed", load);
    };
  }, [panelMode, syncedBoards === null]);

  const openBoard = useCallback(
    (boardId: string | null, filter?: ChatRoute["tasksFilter"] | null) => {
      closeMobile();
      pushRoute({
        ...CHAT_ROOT,
        tasksPage: true,
        tasksBoardId: boardId,
        tasksTaskId: null,
        tasksBoardSettings: false,
        tasksBoardSettingsColumn: null,
        tasksFilter: filter ?? null,
      });
    },
    [pushRoute, isMobile, onMobileOpenChange],
  );

  const openNewBoardDialog = useCallback(() => {
    closeMobile();
    if (onNewBoard) {
      onNewBoard();
      return;
    }
    pushRoute({
      ...CHAT_ROOT,
      tasksPage: true,
      tasksBoardId: null,
      tasksBoardNew: true,
      tasksTaskId: null,
      tasksBoardSettings: false,
      tasksBoardSettingsColumn: null,
    });
  }, [onNewBoard, pushRoute, isMobile, onMobileOpenChange]);

  const syncedSwarmInstances = useSyncedSwarmInstances();
  const [sidebarSwarms, setSidebarSwarms] = useState<AgentSwarm[]>(() => syncedSwarms ?? []);
  const [sidebarSwarmInstances, setSidebarSwarmInstances] = useState<SwarmInstance[]>(() => syncedSwarmInstances ?? []);
  useEffect(() => {
    if (syncedSwarms !== null) {
      setSidebarSwarms(syncedSwarms);
    }
  }, [syncedSwarms]);
  useEffect(() => {
    if (syncedSwarmInstances !== null) {
      setSidebarSwarmInstances(syncedSwarmInstances);
    }
  }, [syncedSwarmInstances]);

  useEffect(() => {
    if (panelMode !== "agents") return;
    let cancelled = false;
    const load = () => {
      void listSwarmsWithInstances()
        .then(({ swarms: rows, instances: insts }) => {
          if (!cancelled) {
            const list = Array.isArray(rows) ? rows : [];
            const instList = Array.isArray(insts) ? insts : [];
            setSyncedSwarms(list);
            setSyncedSwarmInstances(instList);
            setSidebarSwarms(list);
            setSidebarSwarmInstances(instList);
          }
        })
        .catch(() => {
          /* ignore */
        });
    };
    if (syncedSwarms === null || syncedSwarmInstances === null) {
      load();
    }
    window.addEventListener("guild:swarms-changed", load);
    return () => {
      cancelled = true;
      window.removeEventListener("guild:swarms-changed", load);
    };
  }, [panelMode, syncedSwarms === null, syncedSwarmInstances === null]);
  const runs = panelMode === "agents" ? activeSwarmRows(sidebarSwarms, tasks, sidebarSwarmInstances) : [];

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

  const selectAttentionFilter = useCallback(
    (nextFilter: InboxFilter) => {
      pushRoute({
        ...CHAT_ROOT,
        tab: "chats",
        agents: null,
        attentionPage: true,
        attentionFilter: nextFilter,
      });
    },
    [pushRoute],
  );

  const selectAttentionItem = useCallback(
    (itemKey: string, opts?: { keepMobileOpen?: boolean }) => {
      if (!opts?.keepMobileOpen) closeMobile();
      const item = inboxItems.find((i) => i.key === itemKey);
      if (item?.kind === "task" && item.mention?.swarm_message) {
        pushRoute({
          agentsPage: true,
          agentsProfileId: "swarm:task:" + item.task.id,
          hashTarget: decisionTarget(itemKey),
        });
        return;
      }
      pushRoute({
        ...CHAT_ROOT,
        tab: "chats",
        agents: null,
        attentionPage: true,
        attentionItemKey: itemKey,
        hashTarget: decisionTarget(itemKey),
      });
    },
    [pushRoute, isMobile, onMobileOpenChange, inboxItems],
  );

  const handleInboxKeyDown = useCallback(
    (event: ReactKeyboardEvent<HTMLButtonElement>, index: number) => {
      if (inboxItems.length === 0) return;
      if (event.key === "ArrowDown" || event.key === "ArrowUp") {
        event.preventDefault();
        const delta = event.key === "ArrowDown" ? 1 : -1;
        const nextIndex = Math.max(0, Math.min(inboxItems.length - 1, index + delta));
        const nextItem = inboxItems[nextIndex];
        if (!nextItem) return;
        const buttons = inboxListRef.current?.querySelectorAll<HTMLButtonElement>("[data-inbox-item]");
        const targetButton = buttons?.[nextIndex];
        targetButton?.focus();
        targetButton?.scrollIntoView({ block: "nearest" });
        if (!isMobile) {
          selectAttentionItem(nextItem.key, { keepMobileOpen: true });
        }
      } else if (event.key === "Enter") {
        event.preventDefault();
        const current = inboxItems[index];
        if (current) selectAttentionItem(current.key);
      }
    },
    [inboxItems, isMobile, selectAttentionItem],
  );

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
              label: "New board",
              onClick: openNewBoardDialog,
            }
          : panelMode === "agents"
            ? {
                label: role === "admin" ? "New agent" : "All agents",
                onClick: () => openAgents(role === "admin" ? "new" : null),
              }
            : panelMode === "inbox"
              ? null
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
      className={`flex shrink-0 items-center justify-between border-b border-border/40 px-3 ${TOP_ROW} ${RAIL_TRAFFIC_LIGHTS_INSET}`}
    >
      <div className="flex min-w-0 items-baseline gap-2">
        <span className="text-sm font-semibold text-sidebar-foreground">{PANEL_TITLE[panelMode]}</span>
        {panelMode === "inbox" && inboxItems.length > 0 && (
          <span className="text-xs tabular-nums text-muted-foreground">{inboxItems.length}</span>
        )}
      </div>
      <div className="flex items-center gap-0.5">
        {headerAction && (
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
        )}
        {isMobile && <CloseSidebarButton onClose={() => onMobileOpenChange(false)} />}
      </div>
    </div>
  );

  const inboxFilterStrip =
    sidebarMode === "main" && panelMode === "inbox" ? (
      <nav aria-label="Inbox filter" className="flex h-9 shrink-0 items-center gap-1 border-b border-border/40 px-2.5">
        {INBOX_FILTER_TABS.map((tab) => {
          const active = inboxFilter === tab.id;
          return (
            <button
              key={tab.id}
              type="button"
              aria-current={active ? "page" : undefined}
              onClick={() => selectAttentionFilter(tab.id)}
              className={`relative px-2 py-1 text-xs transition-colors ${
                active
                  ? "font-medium text-sidebar-foreground after:absolute after:inset-x-2 after:-bottom-[5px] after:h-[2px] after:bg-sidebar-foreground"
                  : "text-muted-foreground hover:text-sidebar-foreground"
              }`}
            >
              {tab.label}
            </button>
          );
        })}
      </nav>
    ) : null;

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
            aria-current={route.tasksPage === true && !activeBoardId && !route.tasksFilter ? "page" : undefined}
            onClick={() => openBoard(null, null)}
            className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
          >
            <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
              <Icon icon={Task01Icon} aria-hidden="true" className="size-4" />
            </span>
            <FadeText>All tasks</FadeText>
            {totalTasksCount > 0 && (
              <span className="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">{totalTasksCount}</span>
            )}
          </Button>
          {needsReviewCount > 0 && (
            <Button
              variant="ghost"
              size="sm"
              aria-current={
                route.tasksPage === true && !activeBoardId && route.tasksFilter === "needs_review" ? "page" : undefined
              }
              onClick={() => openBoard(null, "needs_review")}
              className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
            >
              <span className="inline-flex w-4 shrink-0 items-center justify-center">
                <span aria-hidden="true" className="size-1.5 rounded-full bg-violet-500" />
              </span>
              <FadeText>Needs review</FadeText>
              <span className="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">{needsReviewCount}</span>
            </Button>
          )}
        </div>
        <div aria-hidden="true" className="mx-2 my-1 h-px bg-border/50" />
        <div className="space-y-0.5 px-2 py-2">
          <div className="flex h-7 items-center justify-between px-2">
            <span className="text-xs font-medium text-muted-foreground">Boards</span>
            <button
              type="button"
              onClick={openNewBoardDialog}
              title="New board"
              aria-label="New board"
              className="inline-flex size-5 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground"
            >
              <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
            </button>
          </div>
          {sidebarBoards.length === 0 ? (
            <button
              type="button"
              onClick={openNewBoardDialog}
              className="flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-sm text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground pointer-coarse:h-10"
            >
              <Icon icon={Add01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
              <FadeText className="min-w-0 flex-1 whitespace-nowrap">New board</FadeText>
            </button>
          ) : (
            sidebarBoards.map((board) => {
              const isActive = route.tasksPage === true && activeBoardId === board.id;
              const boardCount = tasksLoaded ? (boardTaskCounts.get(board.id) ?? 0) : board.task_count;
              return (
                <button
                  key={board.id}
                  type="button"
                  aria-current={isActive ? "page" : undefined}
                  onClick={() => openBoard(board.id)}
                  className={`flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-sm transition-colors pointer-coarse:h-10 ${
                    isActive
                      ? "bg-sidebar-accent font-medium text-sidebar-foreground"
                      : "text-sidebar-foreground/80 hover:bg-sidebar-accent hover:text-sidebar-foreground"
                  }`}
                >
                  <span className="shrink-0 font-mono text-2xs font-medium uppercase tracking-wider text-muted-foreground">
                    {board.board_key}
                  </span>
                  <FadeText className="min-w-0 flex-1 whitespace-nowrap">{board.name}</FadeText>
                  {boardCount > 0 && (
                    <span className="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">{boardCount}</span>
                  )}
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
            aria-current={
              projectsDestination || (route.projectId !== null && route.chatId === null && !route.newChat)
                ? "page"
                : undefined
            }
            onClick={openProjects}
            className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
          >
            <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
              <Icon icon={Folder01Icon} aria-hidden="true" className="size-4" />
            </span>
            <FadeText>Projects</FadeText>
          </Button>
        </div>
      </div>
    ) : panelMode === "agents" ? (
      <div className="flex flex-col">
        <section aria-label="Active swarms" className="mx-2 space-y-0.5 border-b border-border/50 py-2">
          <h2 className="px-2 py-1 text-xs font-medium text-muted-foreground">Active swarms</h2>
          {runs.length === 0 && <p className="px-2 py-1 text-xs text-muted-foreground">No active swarms</p>}
          {runs.map((run) => {
            const id = "swarm:" + run.route;
            return (
              <button
                key={id}
                type="button"
                aria-current={route.agentsProfileId === id ? "page" : undefined}
                onClick={() => openAgents(id)}
                title={run.slug + " · " + run.detail}
                className="flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-sm hover:bg-sidebar-accent aria-[current=page]:bg-sidebar-accent"
              >
                <span
                  aria-hidden="true"
                  className={`size-1.5 shrink-0 rounded-full ${run.working ? "bg-blue-500" : "bg-muted-foreground/50"}`}
                />
                <FadeText className="min-w-0 flex-1 whitespace-nowrap">{run.slug}</FadeText>
                <span className="shrink-0 text-xs text-muted-foreground">
                  {run.personal ? "Personal · " : ""}
                  {run.working ? run.working + " working" : run.idle}
                </span>
              </button>
            );
          })}
        </section>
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
                  <Icon
                    icon={Robot01Icon}
                    className="size-3.5 shrink-0 text-blue-500 dark:text-blue-400"
                    aria-hidden="true"
                  />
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
        <div aria-hidden="true" className="mx-2 my-1 h-px bg-border/50" />
        <div className="space-y-0.5 px-2 py-2">
          <div className="flex h-7 items-center justify-between px-2">
            <span className="text-xs font-medium text-muted-foreground">Swarm templates</span>
            <button
              type="button"
              onClick={() => openAgents("swarm:new")}
              title="New swarm template"
              aria-label="New swarm template"
              className="inline-flex size-5 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground"
            >
              <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
            </button>
          </div>
          {sidebarSwarms.length === 0 ? (
            <button
              type="button"
              onClick={() => openAgents("swarm:new")}
              className={`flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-sm transition-colors pointer-coarse:h-10 ${
                route.agentsPage && route.agentsProfileId === "swarm:new"
                  ? "bg-sidebar-accent font-medium text-sidebar-foreground"
                  : "text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground"
              }`}
            >
              <Icon icon={Add01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
              <FadeText className="min-w-0 flex-1 whitespace-nowrap">New swarm template</FadeText>
            </button>
          ) : (
            sidebarSwarms.map((swarm) => {
              const isActive =
                route.agentsPage === true &&
                (route.agentsProfileId === `swarm:${swarm.id}` || route.agentsProfileId === `swarm:${swarm.slug}`);
              return (
                <button
                  key={swarm.id}
                  type="button"
                  aria-current={isActive ? "page" : undefined}
                  onClick={() => openAgents(`swarm:${swarm.id}`)}
                  className={`flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-sm transition-colors pointer-coarse:h-10 ${
                    isActive
                      ? "bg-sidebar-accent font-medium text-sidebar-foreground"
                      : "text-sidebar-foreground/80 hover:bg-sidebar-accent hover:text-sidebar-foreground"
                  }`}
                >
                  <Icon
                    icon={UserGroupIcon}
                    className="size-3.5 shrink-0 text-violet-500 dark:text-violet-400"
                    aria-hidden="true"
                  />
                  <FadeText className="min-w-0 flex-1 whitespace-nowrap">{swarm.label}</FadeText>
                  {swarm.personal && <span className="shrink-0 text-xs text-muted-foreground">Personal</span>}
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
                  pushRoute({
                    ...CHAT_ROOT,
                    agents: null,
                    tab: "settings",
                    settingsSection: "executors",
                    settingsDetail: null,
                  });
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
    ) : panelMode === "inbox" ? (
      <div ref={inboxListRef} role="list" aria-label="Inbox items" className="space-y-0.5 px-2 py-2">
        {inboxItems.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-1.5 px-4 py-12 text-center">
            <Icon
              icon={CheckmarkCircle02Icon}
              className="size-5 text-emerald-600 dark:text-emerald-400"
              aria-hidden="true"
            />
            <p className="text-sm font-medium text-sidebar-foreground">All caught up</p>
            <p className="text-xs text-muted-foreground">
              {inboxFilter === "all" ? "Nothing needs your attention right now." : `No ${inboxFilter} items right now.`}
            </p>
          </div>
        ) : (
          inboxItems.map((item, index) => {
            const selected = route.attentionItemKey === item.key;
            const relTime = formatInboxRelativeTime(item.isoTime);

            let iconNode: React.ReactNode;
            let titleText: string;
            let subtitleText: string;
            let subtitleClass = "text-muted-foreground";

            if (item.kind === "task" && item.mention) {
              iconNode = (
                <Icon icon={AtIcon} className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400" aria-hidden="true" />
              );
              titleText = item.mention.excerpt;
              subtitleText = `${item.mention.author_label} mentioned you · ${item.task.title}`;
            } else if (item.kind === "task" && item.decision) {
              iconNode = (
                <Icon
                  icon={Message01Icon}
                  className="size-3.5 shrink-0 text-amber-600 dark:text-amber-400"
                  aria-hidden="true"
                />
              );
              titleText = item.decision.body;
              subtitleText = `@${item.decision.worker_handle} needs an answer · ${item.task.title}`;
            } else if (item.kind === "task") {
              iconNode = <TaskStatusIcon status={item.task.status} className="size-3.5 shrink-0" />;
              titleText = item.task.title;
              subtitleText = getInboxTaskSubtitle(item.task);
            } else if (item.kind === "mention") {
              iconNode = (
                <Icon icon={AtIcon} className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400" aria-hidden="true" />
              );
              titleText = item.mention.excerpt.trim() || `Mention in #${item.mention.channel_name}`;
              subtitleText = `#${item.mention.channel_name} · ${item.mention.author_label}`;
            } else if (item.kind === "chat") {
              iconNode = (
                <Icon
                  icon={Message01Icon}
                  className="size-3.5 shrink-0 text-amber-600 dark:text-amber-400"
                  aria-hidden="true"
                />
              );
              titleText = item.chat.title?.trim() || "Untitled thread";
              subtitleText = "Waiting for approval";
              subtitleClass = "text-amber-600 dark:text-amber-400";
            } else {
              iconNode = (
                <Icon
                  icon={item.channel.visibility === "private" ? LockIcon : HashtagIcon}
                  className="size-3.5 shrink-0 text-muted-foreground"
                  aria-hidden="true"
                />
              );
              titleText = item.channel.name;
              subtitleText = `${item.channel.unread_count} unread ${
                item.channel.unread_count === 1 ? "message" : "messages"
              }`;
            }

            return (
              <button
                key={item.key}
                type="button"
                data-inbox-item={item.key}
                aria-current={selected ? "page" : undefined}
                onClick={() => selectAttentionItem(item.key)}
                onKeyDown={(e) => handleInboxKeyDown(e, index)}
                className={`flex w-full items-start gap-2 rounded-md px-2 py-1.5 text-left transition-colors pointer-coarse:py-2 ${
                  selected
                    ? "bg-sidebar-accent font-medium text-sidebar-foreground"
                    : "text-sidebar-foreground/85 hover:bg-sidebar-accent hover:text-sidebar-foreground"
                }`}
              >
                <span className="mt-0.5 flex shrink-0 items-center justify-center">{iconNode}</span>
                <div className="min-w-0 flex-1">
                  <div className="flex items-baseline justify-between gap-1.5">
                    <FadeText className="min-w-0 flex-1 text-sm" title={titleText}>
                      {titleText}
                    </FadeText>
                    {relTime && <span className="shrink-0 text-sm tabular-nums text-muted-foreground">{relTime}</span>}
                  </div>
                  <FadeText className={`block text-sm font-normal ${subtitleClass}`} title={subtitleText}>
                    {subtitleText}
                  </FadeText>
                </div>
              </button>
            );
          })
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
        data-scrollable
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
            if (event.detail === 0) element?.querySelector<HTMLButtonElement>("button")?.focus({ preventScroll: true });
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

  const activeSpaceId =
    sidebarMode === "main" &&
    panelMode === "knowledge" &&
    route.spaces &&
    !route.spaces.management &&
    route.spaces.spaceId
      ? route.spaces.spaceId
      : null;

  const handleNavigateActiveSpace = useCallback(
    (next: SpaceWorkspaceNavigateTarget, opts?: { replace?: boolean }) => {
      const targetSpaceId = next.spaceId !== undefined ? next.spaceId : activeSpaceId;
      const nextShowDeleted = next.showDeleted !== undefined ? next.showDeleted : Boolean(route.spaces?.showDeleted);
      if (!targetSpaceId) {
        pushRoute({ spaces: nextShowDeleted ? { spaceId: null, showDeleted: true } : SPACES_HOME }, opts);
        return;
      }
      closeMobile();
      const nextRoute: SpacesRoute = {
        spaceId: targetSpaceId,
        ...(next.folderId ? { folderId: next.folderId } : {}),
        ...(next.docId ? { docId: next.docId } : {}),
        ...(next.versionId ? { versionId: next.versionId } : {}),
        ...(next.mode === "edit" ? { mode: "edit" } : {}),
        ...(next.chunk !== undefined && next.chunk !== null ? { chunk: next.chunk } : {}),
        ...(next.page !== undefined && next.page !== null ? { page: next.page } : {}),
        ...(next.panel ? { panel: next.panel } : {}),
        ...(nextShowDeleted ? { showDeleted: true } : {}),
      };
      pushRoute({ spaces: nextRoute }, opts);
    },
    [activeSpaceId, route.spaces?.showDeleted, pushRoute, isMobile, onMobileOpenChange],
  );

  const activeSpacePanel = activeSpaceId ? (
    <ActiveSpaceSidebarPanel
      spaceId={activeSpaceId}
      folderId={route.spaces?.folderId ?? null}
      docId={route.spaces?.docId ?? null}
      showDeleted={Boolean(route.spaces?.showDeleted)}
      trailingHeaderActions={isMobile ? <CloseSidebarButton onClose={() => onMobileOpenChange(false)} /> : undefined}
      onBackToSpaces={() =>
        pushRoute({
          spaces: route.spaces?.showDeleted ? { spaceId: null, showDeleted: true } : SPACES_HOME,
        })
      }
      onNavigate={handleNavigateActiveSpace}
    />
  ) : null;

  const workspaceRail = (
    <WorkspaceRail
      activeMode={panelMode}
      onSelectMode={handleSelectMode}
      onToggleSidebar={!isMobile ? handleToggleDesktopSidebar : undefined}
      sidebarExpanded={!effectiveCollapsed}
      hasUnreadChannels={hasUnreadChannels}
      needsReviewCount={needsReviewCount}
      agentsCount={sidebarAgents.length}
      attentionActive={isMobile && mobileBrowseMode ? mobileBrowseMode === "inbox" : route.attentionPage === true}
      attentionCount={blockedCount + attentionTaskCount + unreadMentionCount}
      onOpenAttention={() => {
        if (isMobile) {
          setMobileBrowseMode("inbox");
          return;
        }
        if (!route.attentionPage) {
          sidebar.setCollapsed(false);
          setUtilityPanelOpen(false);
          onOpenAttention();
        } else {
          sidebar.toggleCollapsed();
        }
      }}
      onOpenSearch={openSearch}
      connectionsActive={route.connectionsPage === true && !(isMobile && mobileBrowseMode)}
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
                  {activeSpacePanel ?? (
                    <>
                      {contextualHeader}
                      {inboxFilterStrip}
                      {sidebarBody}
                    </>
                  )}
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
            <div {...titleBarDrag} className="flex min-h-0 flex-1 flex-col">
              {activeSpacePanel ?? (
                <>
                  {contextualHeader}
                  {inboxFilterStrip}
                  {sidebarBody}
                </>
              )}
            </div>
          </Sidebar>
        </div>
      ) : (
        <Sidebar collapsed={false} width={sidebar.width} resizing={sidebar.resizing} startDrag={sidebar.startDrag}>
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
