// The thread view shell: the route model and the sidebar layout own this
// component. The chat column is a memoized sibling that owns all chat,
// composer and socket state, so the sidebar and the chat never share state.
import { Component, useCallback, useEffect, useRef, useState, type ErrorInfo, type ReactNode } from "react";

import { Button } from "@guild/ui/components/button";
import { Dialog, DialogContent, DialogTitle } from "@guild/ui/components/dialog";
import { useIsMobile } from "@guild/ui/hooks/use-mobile";
import { SettingsPanel } from "../sidebar/settings-panel";
import { HAS_SHELL, apiUrl, serverUrl } from "../../lib/session";
import { listenDesktopNotificationClick } from "../../lib/desktop-notifications";
import { openExternal } from "../../lib/open-external";
import { useMemberProfile } from "../../lib/profile-store";
import { OVERLAY_TITLE_BAR, titleBarDragDeep } from "../../lib/titlebar";
import type { PickedProject } from "../projects/projects";
import { SKILLS_CATALOG } from "../skills/skills-route";
import { WorkSidebarHeader, type RailTab } from "../sidebar-rail";
import { useSidebar } from "../sidebar/sidebar";
import { APPS_HOME } from "../apps/apps-route";
import { ConnectionsPage } from "../connections/ConnectionsPage";
import { OnboardingConnectionsDialog } from "../connections/OnboardingConnectionsDialog";
import { AgentRoutinesPage } from "../agents/AgentRoutines";
import { AppsSurface } from "./surfaces/apps-page";
import { RoutePage } from "./surfaces/route-page";
import { SettingsPage } from "./surfaces/settings-page";
import { SidebarSurface } from "./surfaces/sidebar-surface";
import { SkillsPage } from "./surfaces/skills-page";
import { ThreadSidebar } from "./surfaces/ThreadSidebar";
import { ChatPanel, type ChatBridge } from "./ChatPanel";
import { archivedChatsStore, chatsStore, resetChatStores } from "./chat-stores";
import { tabPaneLayout } from "./status";
import { CHAT_ROOT, SURFACE_BASE, isControlRoute, type ChatRoute } from "./route";
import { routePath, useThreadRoute } from "./hooks/use-thread-route";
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
  useEffect(() => resetChatStores, []);
  const { route, pushRoute } = useThreadRoute({ role });

  const isMobile = useIsMobile();
  const [open, setOpen] = useState(false); // mobile drawer
  const [sidebarScrolled, setSidebarScrolled] = useState(false);
  const [createProjectOpen, setCreateProjectOpen] = useState(false);
  const shell = useRef<HTMLDivElement>(null);
  const openDrawer = useCallback(() => setOpen(true), []);
  const openDrawerFromContent = isMobile && !OVERLAY_TITLE_BAR ? openDrawer : undefined;
  useMobileGestures({ isMobile, shell, onEdgeSwipe: openDrawer });
  const sidebarState = useSidebar();
  const chatBridgeRef = useRef<ChatBridge | null>(null);

  const controlRoute = isControlRoute(route);
  const paneLayout = tabPaneLayout(route, isMobile);
  const settingsSection = route.settingsSection;
  const projectsDestination =
    route.projectsPage ||
    (route.projectId !== null && route.chatId === null && !route.newChat && paneLayout.mainPane === "chat");
  const railTab: RailTab = route.skills ? "skills" : route.apps ? "apps" : route.tab;
  const lastChat = useRef<{ chatId: string | null; projectId: string | null }>({ chatId: null, projectId: null });
  useEffect(() => {
    if (paneLayout.mainPane === "chat" && !projectsDestination && route.overlay === null) {
      lastChat.current = { chatId: route.chatId, projectId: route.projectId };
    }
  }, [paneLayout.mainPane, projectsDestination, route.chatId, route.projectId, route.overlay]);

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
        },
        isMobile,
      );
      if (target.expandsPanel) sidebarState.setCollapsed(false);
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
      if (tab === "skills" || tab === "apps") {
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
      pushRoute({ ...CHAT_ROOT, tab: "settings", settingsSection: id, settingsDetail: null });
      if (isMobile) setOpen(false);
    },
    [pushRoute, isMobile],
  );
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
  const openChat = useCallback(
    (id: string) => {
      const row = chatsStore.get()?.find((c) => c.id === id) ?? archivedChatsStore.get()?.find((c) => c.id === id);
      setOpen(false);
      pushRoute({ chatId: id, projectId: row?.project_id ?? null, overlay: null, tab: "chats" });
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
  const leaveDeletedChat = useCallback(() => pushRoute(CHAT_ROOT), [pushRoute]);
  const expandSidebar = useCallback(() => sidebarState.setCollapsed(false), [sidebarState.setCollapsed]);
  const onCloseCreateProject = useCallback((next: boolean) => setCreateProjectOpen(next), []);

  // Global hotkeys (desktop client + browser): Cmd/Ctrl+B toggles the
  // sidebar; Cmd/Ctrl+N opens a new thread on the desktop client, while
  // browsers hear only Ctrl+Alt+N — Chrome and friends reserve plain
  // Ctrl+N at the browser level and never deliver it to the page.
  useEffect(() => {
    if (isMobile && !OVERLAY_TITLE_BAR) return;
    const onKey = (e: KeyboardEvent) => {
      if (!(e.ctrlKey || e.metaKey) || e.shiftKey) return;
      if (e.code === "KeyB" && !e.altKey) {
        e.preventDefault();
        if (isMobile) setOpen((value) => !value);
        else sidebarState.toggleCollapsed();
      } else if (e.code === "KeyN" && (HAS_SHELL ? true : e.altKey)) {
        e.preventDefault();
        newChatRef.current();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [isMobile, sidebarState.toggleCollapsed]);

  const openCreationChat = useCallback((request: string) => {
    chatBridgeRef.current?.openCreationChat(request);
  }, []);

  const routePage = controlRoute ? (
    <RoutePage onOpenDrawer={openDrawerFromContent}>
      <div className="m-auto flex flex-col items-center gap-4 p-4 text-center">
        {role === "admin" ? (
          <Button onClick={() => openExternal(serverUrl() + routePath(route), { link: true })}>
            Open Guild Control Center
          </Button>
        ) : (
          <p className="max-w-sm text-sm text-muted-foreground">
            Guild Control Center is restricted to Guild administrators.
          </p>
        )}
        <Button variant="ghost" onClick={() => switchTab("chats")}>
          Back to chats
        </Button>
      </div>
    </RoutePage>
  ) : route.connectionsPage ? (
    <RoutePage title="Connections" onOpenDrawer={openDrawerFromContent}>
      <ConnectionsPage
        selectedDetail={route.connectionDetail ?? null}
        onSelectDetail={(detail) => pushRoute({ connectionsPage: true, connectionDetail: detail })}
      />
    </RoutePage>
  ) : projectsDestination ? (
    <RoutePage title="Projects" onOpenDrawer={openDrawerFromContent}>
      <SidebarSurface
        mode="projects"
        historyFilter={route.historyFilter}
        onHistoryFilter={selectHistoryFilter}
        chatId={route.chatId}
        projectId={route.projectId}
        onOpenChat={openChat}
        onNewChatInProject={newChatInProject}
        onNewProject={openCreateProject}
        onOpenProject={openProject}
        onBackToProjects={backToProjects}
        onOpenChatDeleted={leaveDeletedChat}
      />
    </RoutePage>
  ) : route.agents?.view === "agent" && route.agents.personalRoutines ? (
    <RoutePage title="Scheduled tasks" onOpenDrawer={openDrawerFromContent}>
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-contain">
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
      {(!isMobile || OVERLAY_TITLE_BAR) && (
        <header {...titleBarDragDeep} className="relative shrink-0">
          {!isMobile && (
            <div
              aria-hidden="true"
              className={`pointer-events-none absolute inset-y-0 left-0 bg-sidebar shadow-[inset_-1px_0_var(--border)] ${sidebarScrolled && !sidebarState.collapsed ? "border-b border-border/60" : ""} ${sidebarState.resizing ? "" : "transition-[width] duration-150 motion-reduce:transition-none"}`}
              style={{ width: sidebarState.collapsed ? 0 : sidebarState.width }}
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
          onNewChat={newChat}
          onNewChatInProject={newChatInProject}
          onOpenProject={openProject}
          onBackToProjects={backToProjects}
          onHistoryFilter={selectHistoryFilter}
          onOpenChat={openChat}
          onOpenChatDeleted={leaveDeletedChat}
          onNewProject={openCreateProject}
          onTabChange={isMobile ? mobileSwitchTab : switchTab}
          onOpenSettings={openSettingsSection}
          onOpenConnections={openConnections}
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
          onSignOut={onSignOut}
          route={route}
          pushRoute={pushRoute}
          routePage={routePage}
          sidebarCollapsed={sidebarState.collapsed}
          isMobile={isMobile}
          openDrawerFromContent={openDrawerFromContent}
          onOpenSettingsSection={openSettingsSection}
          onOpenChat={openChat}
          onNewChat={newChat}
          onExpandSidebar={expandSidebar}
          onCloseCreateProject={onCloseCreateProject}
          createProjectOpen={createProjectOpen}
          onboarded={onboarded}
          onOnboarded={onOnboarded}
          bridgeRef={chatBridgeRef}
        />
      </div>

      <Dialog
        open={route.tab === "settings" && !controlRoute && settingsSection !== null}
        onOpenChange={(open) => {
          if (!open && route.overlay === null) switchTab("chats");
        }}
      >
        <DialogContent
          className="guild-sidebar-theme flex h-[calc(100dvh_-_clamp(2rem,min(14dvh,8vw),16rem))] w-[calc(100%_-_clamp(2rem,calc(18vw_-_2.5rem),28rem))] max-w-none flex-col gap-0 overflow-hidden p-0"
          aria-describedby={undefined}
        >
          <DialogTitle className="border-b border-border px-5 py-3 text-base">
            {settingsSection === "machine" ? "Devices" : "Settings"}
          </DialogTitle>
          <div className="flex min-h-0 flex-1 flex-col sm:flex-row">
            <div className="max-h-[30dvh] shrink-0 overflow-y-auto border-b border-border sm:max-h-none sm:w-44 sm:border-b-0 sm:border-r">
              <SettingsPanel activeSection={settingsSection} onSelectSection={openSettingsSection} />
            </div>
            {settingsSection !== null && (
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
            )}
          </div>
        </DialogContent>
      </Dialog>
      <OnboardingConnectionsDialog
        accountKey={email}
        onOpenConnections={openConnections}
        suppress={
          route.connectionsPage === true ||
          route.overlay !== null ||
          !onboarded ||
          createProjectOpen ||
          route.searchOpen === true ||
          route.settingsSection !== null
        }
      />
    </div>
  );
}
