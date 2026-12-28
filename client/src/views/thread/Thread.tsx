// The thread view shell: the route model and the sidebar layout own this
// component. The chat column is a memoized sibling that owns all chat,
// composer and socket state, so the sidebar and the chat never share state.
import { Component, useCallback, useEffect, useRef, useState, type ErrorInfo, type ReactNode } from "react";

import { ShieldAlertIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { useIsMobile } from "@guild/ui/hooks/use-mobile";
import { HAS_SHELL, apiUrl } from "../../lib/session";
import { listenDesktopNotificationClick } from "../../lib/desktop-notifications";
import { useMemberProfile } from "../../lib/profile-store";
import { OVERLAY_TITLE_BAR, titleBarDragDeep } from "../../lib/titlebar";
import type { PickedProject } from "../projects/projects";
import { SKILLS_CATALOG } from "../skills/skills-route";
import { WorkSidebarHeader, type RailTab } from "../sidebar-rail";
import { useSidebar } from "../sidebar/sidebar";
import { WORKSPACE_RAIL_WIDTH } from "../sidebar/workspace-rail";
import { APPS_HOME } from "../apps/apps-route";
import { SPACES_HOME } from "../spaces/spaces-route";
import { SpacesPage } from "../spaces/SpacesPage";
import { OrgSpacesSection } from "../spaces/OrgSpacesSection";
import { CHANNELS_HOME } from "../channels/channels-route";
import { ChannelView } from "../channels/ChannelView";
import { CreateChannelDialog } from "../channels/CreateChannelDialog";
import { resetChannelsStore } from "../channels/channels-store";
import { resetChannelTasksStore } from "../channels/channel-tasks-store";
import { AttentionPage } from "../attention/AttentionPage";
import { TasksPage } from "../tasks/TasksPage";
import { ProjectWorkspaceView } from "../projects/ProjectWorkspaceView";
import { ProjectsDirectoryView } from "../projects/ProjectsDirectoryView";
import { ConnectionsPage } from "../connections/ConnectionsPage";
import { OnboardingConnectionsDialog } from "../connections/OnboardingConnectionsDialog";
import { AgentRoutinesPage } from "../agents/AgentRoutines";
import { AgentsPage } from "../org/surfaces/agents-page";
import { OrgSettings } from "../org/OrgSettings";
import { DEFAULT_ORG_SECTION, isOrgSection } from "../settings/section-nav";
import { SETTINGS_SECTIONS } from "../settings/settings-catalog";
import { AppsSurface } from "./surfaces/apps-page";
import { RoutePage } from "./surfaces/route-page";
import { SettingsPage } from "./surfaces/settings-page";
import { SkillsPage } from "./surfaces/skills-page";
import { ThreadSidebar } from "./surfaces/ThreadSidebar";
import { ChatPanel, type ChatBridge } from "./ChatPanel";
import { archivedChatsStore, chatsStore, resetChatStores } from "./chat-stores";
import { tabPaneLayout } from "./status";
import { CHAT_ROOT, SURFACE_BASE, isOrgRoute, isPersonalSettingsRoute, type ChatRoute } from "./route";
import { useThreadRoute } from "./hooks/use-thread-route";
import { useMobileGestures } from "./hooks/use-mobile-gestures";

type ThreadProps = {
  email: string;
  role?: string;
  displayName?: string | null;
  avatarUrl?: string | null;
  onSignOut: () => void;
  /** Web only: false = the user has not completed the first-run onboarding
   *  wizard yet (server-side onboarded flag). Desktop skips it. */
  onboarded?: boolean;
  /** Flips App-level state once onboarding completes, so the wizard
   *  unmounts without waiting for the next apiMe. */
  onOnboarded?: () => void;
  /** Desktop multi-workspace: shows the pair/sign-in card over the running
   *  app; the login activates the new workspace. The base_url argument is
   *  set when a dead-token row asks to sign in again. Absent on the web. */
  onAddWorkspace?: (baseUrl?: string) => void;
};

/** A render exception anywhere in the chat view must never unmount the app:
 * without this boundary the user is left on a bare background (there is no
 * other boundary above this subtree). */
class ChatErrorBoundary extends Component<{ children: ReactNode }, { error: Error | null }> {
  state = { error: null as Error | null };
  static getDerivedStateFromError(error: Error) {
    return { error };
  }
  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error("Chat view crashed:", error, info.componentStack);
  }
  render() {
    if (!this.state.error) return this.props.children;
    return (
      <div className="fixed inset-0 flex flex-col items-center justify-center gap-3 bg-background px-6 text-center text-foreground">
        <p className="font-medium">The chat view crashed.</p>
        <p className="max-w-md text-sm text-muted-foreground">{String(this.state.error.message || this.state.error)}</p>
        <Button variant="outline" size="sm" onClick={() => window.location.reload()}>
          Reload
        </Button>
      </div>
    );
  }
}

export default function Thread(props: ThreadProps) {
  const scope = `${apiUrl("")}\n${props.email}`;
  return (
    <ChatErrorBoundary key={scope}>
      <ThreadView key={scope} {...props} />
    </ChatErrorBoundary>
  );
}

function ThreadView(props: ThreadProps) {
  const { email, onSignOut, onAddWorkspace, onOnboarded } = props;
  const pushed = useMemberProfile();
  const role = pushed?.role ?? props.role ?? "member";
  const displayName = pushed !== null ? pushed.display_name : props.displayName;
  const avatarUrl = pushed !== null ? pushed.avatar_url : props.avatarUrl;
  const onboarded = (props.onboarded ?? true) || pushed?.onboarded === true;
  useEffect(() => {
    return () => {
      resetChatStores();
      resetChannelsStore();
      resetChannelTasksStore();
    };
  }, []);
  const { route, pushRoute } = useThreadRoute({ role });

  const isMobile = useIsMobile();
  const [open, setOpen] = useState(false); // mobile drawer
  const [sidebarScrolled, setSidebarScrolled] = useState(false);
  const [createProjectOpen, setCreateProjectOpen] = useState(false);
  const [createChannelOpen, setCreateChannelOpen] = useState(false);
  const shell = useRef<HTMLDivElement>(null);
  const openDrawer = useCallback(() => setOpen(true), []);
  useMobileGestures({ isMobile, shell, onEdgeSwipe: openDrawer });
  const sidebarState = useSidebar();
  const chatBridgeRef = useRef<ChatBridge | null>(null);

  const orgRoute = isOrgRoute(route);
  const personalSettingsRoute = isPersonalSettingsRoute(route);
  const inSettingsMode = personalSettingsRoute || (orgRoute && role === "admin");
  const openDrawerFromContent = isMobile && (inSettingsMode || !OVERLAY_TITLE_BAR) ? openDrawer : undefined;
  const paneLayout = tabPaneLayout(route, isMobile);
  const settingsSection = route.settingsSection;
  const projectsDestination =
    route.projectsPage ||
    (route.projectId !== null && route.chatId === null && !route.newChat && paneLayout.mainPane === "chat");
  const railTab: RailTab = route.skills
    ? "skills"
    : route.apps
      ? "apps"
      : route.spaces && !route.spaces.management
        ? "spaces"
        : route.tab;
  const lastChat = useRef<{ chatId: string | null; projectId: string | null }>({ chatId: null, projectId: null });
  useEffect(() => {
    if (
      paneLayout.mainPane === "chat" &&
      !projectsDestination &&
      !route.connectionsPage &&
      !route.attentionPage &&
      !route.tasksPage &&
      route.overlay === null
    ) {
      lastChat.current = { chatId: route.chatId, projectId: route.projectId };
    }
  }, [
    paneLayout.mainPane,
    projectsDestination,
    route.connectionsPage,
    route.attentionPage,
    route.tasksPage,
    route.chatId,
    route.projectId,
    route.overlay,
  ]);

  const switchTab = useCallback(
    (tab: RailTab) => {
      if (tab === "chats") {
        if (paneLayout.mainPane !== "chat" || projectsDestination) {
          pushRoute({
            ...CHAT_ROOT,
            ...lastChat.current,
            tab: "chats",
            agents: null,
            settingsSection: null,
            settingsDetail: null,
          });
          sidebarState.setCollapsed(false);
        }
        return;
      }
      const target = tabPaneLayout(
        {
          ...route,
          tab: tab === "settings" ? tab : "chats",
          skills: tab === "skills" ? SKILLS_CATALOG : null,
          agents: null,
          apps: tab === "apps" ? APPS_HOME : null,
          spaces: tab === "spaces" ? SPACES_HOME : null,
        },
        isMobile,
      );
      if (target.expandsPanel) sidebarState.setCollapsed(false);
      if (tab === "spaces") {
        pushRoute({ spaces: SPACES_HOME });
        return;
      }
      if (tab === "apps") {
        pushRoute({ ...SURFACE_BASE, skills: null, agents: null, apps: APPS_HOME });
        return;
      }
      if (tab === "skills") {
        pushRoute({ ...SURFACE_BASE, skills: SKILLS_CATALOG, agents: null });
        return;
      }
      pushRoute({ ...CHAT_ROOT, tab: "settings", settingsSection: route.settingsSection ?? "account" });
    },
    [isMobile, paneLayout.mainPane, projectsDestination, pushRoute, route, sidebarState.setCollapsed],
  );
  const mobileSwitchTab = useCallback(
    (tab: RailTab) => {
      if (tab === "skills" || tab === "apps" || tab === "spaces") {
        switchTab(tab);
        setOpen(false);
        return;
      }
      if (tab === railTab && route.agents === null) {
        setOpen(false);
        return;
      }
      switchTab(tab);
      setOpen(false);
    },
    [railTab, route.agents, switchTab],
  );
  const openSettingsSection = useCallback(
    (id: string) => {
      sidebarState.setCollapsed(false);
      pushRoute({ ...CHAT_ROOT, tab: "settings", agents: null, settingsSection: id, settingsDetail: null });
      if (isMobile) setOpen(false);
    },
    [pushRoute, isMobile, sidebarState.setCollapsed],
  );
  const openOrgSettings = useCallback(() => {
    sidebarState.setCollapsed(false);
    pushRoute({
      ...CHAT_ROOT,
      tab: "settings",
      agents: null,
      settingsSection: DEFAULT_ORG_SECTION,
      settingsDetail: null,
    });
    if (isMobile) setOpen(false);
  }, [pushRoute, isMobile, sidebarState.setCollapsed]);
  const backToApp = useCallback(() => {
    pushRoute({
      ...CHAT_ROOT,
      ...lastChat.current,
      tab: "chats",
      agents: null,
      settingsSection: null,
      settingsDetail: null,
    });
    sidebarState.setCollapsed(false);
    if (isMobile) setOpen(false);
  }, [pushRoute, isMobile, sidebarState.setCollapsed]);
  const refreshConversation = useCallback(() => {
    chatBridgeRef.current?.resync();
  }, []);
  const selectHistoryFilter = useCallback(
    (historyFilter: ChatRoute["historyFilter"] | null) => pushRoute({ historyFilter }),
    [pushRoute],
  );
  const openProject = useCallback(
    (projectId: string) => pushRoute({ ...CHAT_ROOT, tab: "chats", projectId }),
    [pushRoute],
  );
  const backToProjects = useCallback(() => pushRoute({ ...CHAT_ROOT, tab: "chats", projectsPage: true }), [pushRoute]);
  const openConnections = useCallback(() => {
    if (isMobile) setOpen(false);
    pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, connectionsPage: true, connectionDetail: null });
  }, [isMobile, pushRoute]);
  const openAttention = useCallback(() => {
    if (isMobile) setOpen(false);
    pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, attentionPage: true });
  }, [isMobile, pushRoute]);
  const openTasks = useCallback(() => {
    if (isMobile) setOpen(false);
    pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, tasksPage: true, tasksTaskId: null });
  }, [isMobile, pushRoute]);
  const openSpaceDoc = useCallback(
    (spaceId: string, docId: string, chunk?: number | null, page?: number | null) => {
      pushRoute({
        spaces: {
          spaceId,
          docId,
          ...(chunk !== undefined && chunk !== null ? { chunk } : {}),
          ...(page !== undefined && page !== null ? { page } : {}),
        },
      });
    },
    [pushRoute],
  );
  const openChat = useCallback(
    (id: string, messageSeq?: number | null) => {
      const row = chatsStore.get()?.find((c) => c.id === id) ?? archivedChatsStore.get()?.find((c) => c.id === id);
      setOpen(false);
      pushRoute({
        chatId: id,
        projectId: row?.project_id ?? null,
        overlay: null,
        tab: "chats",
        messageSeq: messageSeq ?? null,
      });
    },
    [pushRoute],
  );
  const openChatRef = useRef(openChat);
  openChatRef.current = openChat;
  useEffect(() => {
    if (!HAS_SHELL) return;
    const currentScope = `${apiUrl("")}\n${email}`;
    return listenDesktopNotificationClick((chatId, scope) => {
      if (!chatId) return;
      if (scope !== null && scope !== currentScope) return;
      openChatRef.current(chatId);
    });
  }, [email]);
  const newChat = useCallback(() => {
    pushRoute({
      chatId: null,
      projectId: null,
      overlay: null,
      skills: null,
      newChat: true,
      tab: "chats",
    });
    setOpen(false);
    requestAnimationFrame(() => chatBridgeRef.current?.focusComposer());
  }, [pushRoute]);
  const newChatRef = useRef(newChat);
  newChatRef.current = newChat;
  const newChatInProject = useCallback(
    (project: PickedProject) => {
      pushRoute({ chatId: null, projectId: project.id, overlay: null, skills: null, newChat: true });
      setOpen(false);
      requestAnimationFrame(() => chatBridgeRef.current?.focusComposer());
    },
    [pushRoute],
  );
  const openCreateProject = useCallback(() => setCreateProjectOpen(true), []);
  const openCreateChannel = useCallback(() => setCreateChannelOpen(true), []);
  const openChannel = useCallback(
    (channelId: string, threadRootId?: string | null) => {
      setOpen(false);
      pushRoute({
        channels: {
          channelId,
          ...(threadRootId ? { threadRootId } : {}),
        },
      });
    },
    [pushRoute],
  );
  const openChannelsHome = useCallback(() => {
    setOpen(false);
    pushRoute({ channels: CHANNELS_HOME });
  }, [pushRoute]);
  const leaveDeletedChat = useCallback(() => pushRoute(CHAT_ROOT), [pushRoute]);
  const expandSidebar = useCallback(() => sidebarState.setCollapsed(false), [sidebarState.setCollapsed]);
  const onCloseCreateProject = useCallback((next: boolean) => setCreateProjectOpen(next), []);

  const searchOpenRef = useRef(route.searchOpen === true);
  searchOpenRef.current = route.searchOpen === true;

  // Global hotkeys (desktop client + browser): Cmd/Ctrl+B toggles the
  // sidebar; Cmd/Ctrl+K toggles global search; Cmd/Ctrl+N opens a new thread
  // on the desktop client, while browsers hear only Ctrl+Alt+N — Chrome and
  // friends reserve plain Ctrl+N at the browser level and never deliver it to
  // the page.
  useEffect(() => {
    if (isMobile && !OVERLAY_TITLE_BAR) return;
    const onKey = (e: KeyboardEvent) => {
      if (!(e.ctrlKey || e.metaKey) || e.shiftKey) return;
      if (e.code === "KeyB" && !e.altKey) {
        e.preventDefault();
        if (isMobile) setOpen((value) => !value);
        else if (!inSettingsMode) sidebarState.toggleCollapsed();
      } else if (e.code === "KeyK" && !e.altKey) {
        e.preventDefault();
        if (isMobile) setOpen(false);
        pushRoute({ searchOpen: !searchOpenRef.current });
      } else if (e.code === "KeyN" && (HAS_SHELL ? true : e.altKey)) {
        e.preventDefault();
        newChatRef.current();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [isMobile, inSettingsMode, pushRoute, sidebarState.toggleCollapsed]);

  const openCreationChat = useCallback((request: string) => {
    chatBridgeRef.current?.openCreationChat(request);
  }, []);

  const viewer = { id: pushed?.id, email, displayName: displayName ?? undefined, role };
  const isActivityRoute = route.agents !== null && ["activity", "run", "trace", "chat"].includes(route.agents.view);
  const settingsTitle =
    SETTINGS_SECTIONS.find((section) => section.id === settingsSection)?.label ??
    (settingsSection === "profiles"
      ? "Profiles"
      : settingsSection === "executors"
        ? "Team Executors"
        : settingsSection === "integrations"
          ? "Integrations"
          : settingsSection === "llm-gateway"
            ? "Models & LLM"
            : "Settings");

  const routePage = orgRoute ? (
    role !== "admin" ? (
      <RoutePage title="Organization settings" onOpenDrawer={openDrawerFromContent}>
        <div className="m-auto flex max-w-md flex-col items-center gap-4 p-6 text-center">
          <div className="flex size-11 items-center justify-center rounded-full bg-destructive/10 text-destructive">
            <Icon icon={ShieldAlertIcon} className="size-5" aria-hidden="true" />
          </div>
          <div className="space-y-1.5">
            <h1 className="text-lg font-semibold">Admin access required</h1>
            <p className="text-sm text-muted-foreground">
              Organization settings are restricted to Guild administrators.
            </p>
          </div>
          <Button variant="outline" size="sm" onClick={backToApp}>
            Back to app
          </Button>
        </div>
      </RoutePage>
    ) : route.agents && isActivityRoute ? (
      <RoutePage title="Activity" onOpenDrawer={openDrawerFromContent}>
        <AgentsPage
          route={route.agents}
          viewer={viewer}
          pushRoute={pushRoute}
          onOpenChat={openChat}
          onRefreshConversation={refreshConversation}
        />
      </RoutePage>
    ) : route.skills?.management ? (
      <RoutePage title="Skills" onOpenDrawer={openDrawerFromContent}>
        <SkillsPage route={route.skills} me={viewer} pushRoute={pushRoute} />
      </RoutePage>
    ) : route.apps?.management ? (
      <RoutePage title="Apps" onOpenDrawer={openDrawerFromContent}>
        <AppsSurface route={route.apps} pushRoute={pushRoute} onOpenChat={openChat} />
      </RoutePage>
    ) : route.spaces?.management ? (
      <RoutePage title="Spaces" onOpenDrawer={openDrawerFromContent}>
        <OrgSpacesSection
          showDeleted={Boolean(route.spaces.showDeleted)}
          onToggleShowDeleted={(next) =>
            pushRoute({ spaces: { spaceId: null, management: true, ...(next ? { showDeleted: true } : {}) } })
          }
          onOpenSpace={(spaceId, opts) =>
            pushRoute({ spaces: { spaceId, ...(opts?.showDeleted ? { showDeleted: true } : {}) } })
          }
        />
      </RoutePage>
    ) : route.tab === "settings" && isOrgSection(route.settingsSection) ? (
      <RoutePage title={settingsTitle} onOpenDrawer={openDrawerFromContent}>
        <OrgSettings route={route} pushRoute={pushRoute} />
      </RoutePage>
    ) : null
  ) : personalSettingsRoute && settingsSection !== null ? (
    <RoutePage title={settingsTitle} onOpenDrawer={openDrawerFromContent}>
      <SettingsPage
        section={settingsSection}
        email={email}
        displayName={displayName}
        avatarUrl={avatarUrl}
        role={role}
        detail={route.settingsDetail}
        onDetailChange={(settingsDetail) => pushRoute({ settingsDetail })}
        onSetupDevice={() => pushRoute({ overlay: { kind: "device" } })}
      />
    </RoutePage>
  ) : route.attentionPage ? (
    <RoutePage title="Attention" onOpenDrawer={openDrawerFromContent}>
      <AttentionPage onOpenChat={openChat} onOpenChannel={openChannel} />
    </RoutePage>
  ) : route.tasksPage ? (
    <RoutePage title="Tasks" onOpenDrawer={openDrawerFromContent}>
      <TasksPage
        taskId={route.tasksTaskId ?? null}
        onOpenTask={(nextTaskId) => pushRoute({ tasksPage: true, tasksTaskId: nextTaskId })}
        onCloseTask={() => pushRoute({ tasksPage: true, tasksTaskId: null })}
        onOpenChat={openChat}
      />
    </RoutePage>
  ) : route.connectionsPage ? (
    <RoutePage title="Connections" onOpenDrawer={openDrawerFromContent}>
      <ConnectionsPage
        selectedDetail={route.connectionDetail ?? null}
        onSelectDetail={(detail) => pushRoute({ connectionsPage: true, connectionDetail: detail })}
      />
    </RoutePage>
  ) : route.projectId !== null && route.chatId === null && !route.newChat && paneLayout.mainPane === "chat" ? (
    <RoutePage title="Project" onOpenDrawer={openDrawerFromContent}>
      <ProjectWorkspaceView
        projectId={route.projectId}
        email={email}
        chatId={route.chatId}
        view={route.projectView ?? "overview"}
        taskId={route.projectTaskId ?? null}
        onChangeView={(nextView) =>
          pushRoute({
            projectId: route.projectId,
            projectView: nextView,
            projectTaskId: null,
          })
        }
        onOpenTask={(nextTaskId) =>
          pushRoute({
            projectId: route.projectId,
            projectView: "tasks",
            projectTaskId: nextTaskId,
          })
        }
        onCloseTask={() =>
          pushRoute({
            projectId: route.projectId,
            projectView: "tasks",
            projectTaskId: null,
          })
        }
        onNavigateSpace={(next, opts) => pushRoute({ spaces: next }, opts)}
        onOpenChat={openChat}
        onNewChat={newChatInProject}
        onStartProjectChat={(project, opts) => chatBridgeRef.current?.startProjectChat(project, opts) ?? false}
        onBackToProjects={backToProjects}
        onOpenChatDeleted={leaveDeletedChat}
      />
    </RoutePage>
  ) : projectsDestination ? (
    <RoutePage title="Projects" onOpenDrawer={openDrawerFromContent}>
      <ProjectsDirectoryView
        tab={route.projectsTab ?? "all"}
        onTabChange={(projectsTab) => pushRoute({ projectsPage: true, projectsTab })}
        onOpenProject={openProject}
        onNewProject={openCreateProject}
        onNewChatInProject={newChatInProject}
      />
    </RoutePage>
  ) : route.agents?.view === "agent" && route.agents.personalRoutines ? (
    <RoutePage title="Scheduled tasks" onOpenDrawer={openDrawerFromContent}>
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
        <div>
          <AgentRoutinesPage
            agentId={route.agents.agentId}
            routineId={route.agents.routineId}
            routineRunId={route.agents.routineRunId}
            memberOwned
            canManage
            onOpenChat={openChat}
            onNavigate={(next) => {
              if (next.view === "agent" && next.tab === "routines") {
                pushRoute({ ...CHAT_ROOT, agents: { ...next, personalRoutines: true } });
              }
            }}
          />
        </div>
      </div>
    </RoutePage>
  ) : paneLayout.mainPane === "channels" && route.channels !== undefined && route.channels !== null ? (
    <RoutePage title="Channels" onOpenDrawer={openDrawerFromContent}>
      <ChannelView
        channelId={route.channels.channelId}
        view={route.channels.view ?? "messages"}
        threadRootId={route.channels.threadRootId ?? null}
        taskId={route.channels.taskId ?? null}
        viewer={{ ...viewer, avatarUrl }}
        onNavigateChannelsHome={openChannelsHome}
        onOpenCreateChannel={openCreateChannel}
        onChangeView={(nextView) => {
          if (route.channels?.channelId) {
            pushRoute({
              channels: {
                channelId: route.channels.channelId,
                view: nextView,
                threadRootId: null,
                taskId: null,
              },
            });
          }
        }}
        onOpenThread={(rootId) => {
          if (route.channels?.channelId) {
            pushRoute({
              channels: {
                channelId: route.channels.channelId,
                view: "messages",
                threadRootId: rootId,
                taskId: null,
              },
            });
          }
        }}
        onCloseThread={() => {
          if (route.channels?.channelId) {
            pushRoute({
              channels: {
                channelId: route.channels.channelId,
                view: "messages",
                threadRootId: null,
                taskId: null,
              },
            });
          }
        }}
        onOpenTask={(nextTaskId) => {
          if (route.channels?.channelId) {
            pushRoute({
              channels: {
                channelId: route.channels.channelId,
                view: "board",
                threadRootId: null,
                taskId: nextTaskId,
              },
            });
          }
        }}
        onCloseTask={() => {
          if (route.channels?.channelId) {
            pushRoute({
              channels: {
                channelId: route.channels.channelId,
                view: "board",
                threadRootId: null,
                taskId: null,
              },
            });
          }
        }}
        onOpenChat={openChat}
      />
    </RoutePage>
  ) : paneLayout.mainPane === "spaces" && route.spaces !== undefined && route.spaces !== null ? (
    <RoutePage title="Spaces" onOpenDrawer={openDrawerFromContent}>
      <SpacesPage route={route.spaces} onNavigate={(next, opts) => pushRoute({ spaces: next }, opts)} />
    </RoutePage>
  ) : paneLayout.mainPane === "appsPage" && route.apps !== undefined && route.apps !== null ? (
    <RoutePage title="Apps" onOpenDrawer={openDrawerFromContent}>
      <AppsSurface
        route={route.apps}
        pushRoute={pushRoute}
        onOpenChat={openChat}
        onCreateApp={() =>
          openCreationChat("Help me build an app. Ask what it should do, who will use it, and what data it needs.")
        }
      />
    </RoutePage>
  ) : paneLayout.mainPane === "skillsPage" && route.skills !== null ? (
    <RoutePage title="Customize" onOpenDrawer={openDrawerFromContent}>
      <SkillsPage
        route={route.skills}
        me={{ email, displayName: displayName ?? undefined, role }}
        onCreateSkill={() =>
          openCreationChat(
            "Help me create a reusable skill. Ask what it should do, when to use it, and what examples or files it needs.",
          )
        }
        pushRoute={pushRoute}
      />
    </RoutePage>
  ) : null;

  return (
    <div
      ref={shell}
      data-shell
      className="guild-sidebar-theme fixed inset-0 flex flex-col bg-background text-foreground"
    >
      {!inSettingsMode && (!isMobile || OVERLAY_TITLE_BAR) && (
        <header {...titleBarDragDeep} className="relative shrink-0">
          {!isMobile && (
            <div
              aria-hidden="true"
              className={`pointer-events-none absolute inset-y-0 left-0 bg-sidebar shadow-[inset_-1px_0_var(--border)] ${sidebarScrolled && !sidebarState.collapsed ? "border-b border-border/60" : ""} ${sidebarState.resizing ? "" : "transition-[width] duration-150 motion-reduce:transition-none"}`}
              style={{ width: WORKSPACE_RAIL_WIDTH + (sidebarState.collapsed ? 0 : sidebarState.width) }}
            />
          )}
          <div className="relative">
            <WorkSidebarHeader
              onToggle={isMobile ? openDrawer : sidebarState.toggleCollapsed}
              expanded={isMobile ? open : !sidebarState.collapsed}
            />
          </div>
        </header>
      )}
      <div className="flex min-h-0 flex-1">
        <ThreadSidebar
          route={route}
          pushRoute={pushRoute}
          isMobile={isMobile}
          mobileOpen={open}
          onMobileOpenChange={setOpen}
          sidebar={sidebarState}
          sidebarScrolled={sidebarScrolled}
          setSidebarScrolled={setSidebarScrolled}
          historyFilter={route.historyFilter}
          chatId={route.chatId}
          projectId={route.projectId}
          projectsDestination={projectsDestination}
          onOpenChannel={openChannel}
          onOpenChannelsHome={openChannelsHome}
          onNewChannel={openCreateChannel}
          onNewChat={newChat}
          onNewChatInProject={newChatInProject}
          onOpenProject={openProject}
          onHistoryFilter={selectHistoryFilter}
          onOpenChat={openChat}
          onOpenChatDeleted={leaveDeletedChat}
          onNewProject={openCreateProject}
          onTabChange={isMobile ? mobileSwitchTab : switchTab}
          onOpenSettings={openSettingsSection}
          onOpenOrgSettings={role === "admin" ? openOrgSettings : undefined}
          onBackToApp={backToApp}
          onOpenConnections={openConnections}
          onOpenAttention={openAttention}
          onOpenTasks={openTasks}
          email={email}
          displayName={displayName}
          avatarUrl={avatarUrl}
          role={role}
          memberId={pushed?.id ?? null}
          onSignOut={onSignOut}
          onAddWorkspace={onAddWorkspace}
        />
        <ChatPanel
          email={email}
          role={role}
          onSignOut={onSignOut}
          route={route}
          pushRoute={pushRoute}
          routePage={routePage}
          hasTopHeader={!inSettingsMode}
          sidebarCollapsed={sidebarState.collapsed}
          isMobile={isMobile}
          openDrawerFromContent={openDrawerFromContent}
          onOpenSettingsSection={openSettingsSection}
          onOpenChat={openChat}
          onOpenSpaceDoc={openSpaceDoc}
          onNewChat={newChat}
          onExpandSidebar={expandSidebar}
          onCloseCreateProject={onCloseCreateProject}
          createProjectOpen={createProjectOpen}
          onboarded={onboarded}
          onOnboarded={onOnboarded}
          bridgeRef={chatBridgeRef}
        />
      </div>

      <CreateChannelDialog
        open={createChannelOpen}
        onOpenChange={setCreateChannelOpen}
        onCreated={(channel) => openChannel(channel.id)}
      />

      <OnboardingConnectionsDialog
        accountKey={email}
        onOpenConnections={openConnections}
        suppress={
          route.connectionsPage === true ||
          route.attentionPage === true ||
          route.tasksPage === true ||
          route.overlay !== null ||
          !onboarded ||
          createProjectOpen ||
          route.searchOpen === true ||
          route.settingsSection !== null ||
          orgRoute
        }
      />
    </div>
  );
}
