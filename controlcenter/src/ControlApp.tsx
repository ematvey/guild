import { activityListQuery } from "../../client/src/views/agents/agents-route";
import { useCallback, useEffect, useRef, useState } from "react";
import { useIsMobile } from "@guild/ui/hooks/use-mobile";
import { Button } from "@guild/ui/components/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { Sheet, SheetContent, SheetTitle, SheetTrigger } from "@guild/ui/components/sheet";
import { Avatar } from "@guild/ui/components/avatar";
import {
  Activity,
  ArrowUpRight,
  Bot,
  ChevronRight,
  ChevronsUpDown,
  Cpu,
  Layers,
  LayoutGrid,
  LogOut,
  Package,
  PanelLeft,
  Plug,
  ShieldAlert,
} from "lucide-react";
import { ThemedToaster } from "@guild/ui/components/toaster";
import { WebLogin, type Profile } from "../../client/src/components/web-login";
import { ThemeProvider } from "../../client/src/theme";
import { apiLogout, apiMe } from "../../client/src/lib/api/servers";
import { markSignedOut } from "../../client/src/lib/oidc-login";
import { HAS_ENGINE, clearToken, setToken } from "../../client/src/lib/session";
import { resetSessionState } from "../../client/src/lib/session-reset";
import { startSocket } from "../../client/src/lib/socket-client";
import { applyMemberProfile, useMemberProfile } from "../../client/src/lib/profile-store";
import { applyWorkspaceIdentity, useWorkspaceIdentity } from "../../client/src/lib/workspace-store";
import { applyAppList } from "../../client/src/views/apps/apps-store";
import { APPS_HOME } from "../../client/src/views/apps/apps-route";
import { AGENTS_ACTIVITY } from "../../client/src/views/agents/agents-route";
import {
  applyActivityConversation,
  applyActivityList,
  applyActivityListUnavailable,
  registerSocketResync,
  applyActivityRun,
  applyAgentList,
  applyAgentRoutines,
  applyAgentRun,
  applyAgentThreads,
  applyRoutineList,
  resetAgentSlices,
} from "../../client/src/views/agents/agents-store";
import { SKILLS_CATALOG } from "../../client/src/views/skills/skills-route";
import { applyOrgEvent, applySkillCatalog } from "../../client/src/views/skills/skills-store";
import { SETTINGS_SECTIONS } from "../../client/src/views/settings/settings-catalog";
import { AgentsPage } from "./surfaces/agents-page";
import { SkillsPage } from "../../client/src/views/thread/surfaces/skills-page";
import { AppsSurface } from "../../client/src/views/thread/surfaces/apps-page";
import {
  CHAT_ROOT,
  applyRoutePatch,
  consumeAuthFragment,
  isControlRoute,
  type RoutePatch,
  writeAddress,
} from "../../client/src/views/thread/route";
import { routePath, useThreadRoute } from "../../client/src/views/thread/hooks/use-thread-route";
import { ControlSettings } from "./ControlSettings";
import { applyHarnesses } from "./runtime/harnesses-store";
import { applyAdminProfiles } from "./runtime/profiles-store";
import { applyAdminIntegrations } from "./integrations/integrations-store";
import { applyAdminLLMConfig } from "./integrations/llm-config-store";
import { applyAdminIdentity } from "./settings/identity-store";
import { IntegrationsSection } from "./integrations/IntegrationsSection";

const CATALOG = { ...SKILLS_CATALOG, management: true } as const;
const APPS = { ...APPS_HOME, management: true } as const;

const LEGACY_PROFILE_SECTIONS = new Set(["guild-agents", "kagent-registry", "managed-assistant"]);

const SECTIONS = [
  ...SETTINGS_SECTIONS.filter(({ group }) => group === "workspace"),
  { id: "profiles" as const, label: "Profiles", icon: <Bot />, admin: true },
  { id: "harnesses" as const, label: "Harnesses", icon: <Layers />, admin: true },
  { id: "integrations" as const, label: "Integrations", icon: <Plug />, admin: true },
  { id: "llm-gateway" as const, label: "Models & LLM", icon: <Cpu />, admin: true },
];

function Management({ profile, signOut, onDemoted }: { profile: Profile; signOut: () => void; onDemoted: () => void }) {
  const member = useMemberProfile();
  const role = member?.role ?? profile.role;
  const admin = role === "admin";
  const workspace = useWorkspaceIdentity();
  const isMobile = useIsMobile();
  const [drawerOpen, setDrawerOpen] = useState(false);
  const { route, pushRoute } = useThreadRoute({ role });
  const routeRef = useRef(route);
  routeRef.current = route;
  const roleRef = useRef(role);
  roleRef.current = role;
  const socketRef = useRef<ReturnType<typeof startSocket> | null>(null);
  const refresh = useCallback(() => socketRef.current?.resync(), []);
  const openChat = (id: string) => window.location.assign(`/thread/${encodeURIComponent(id)}`);

  useEffect(() => {
    const connection = startSocket({
      onConnect: resetAgentSlices,
      getOpenChatId: () => null,
      getOpenRunId: () => null,
      getOpenActivityList: () => activityListQuery(routeRef.current.agents, roleRef.current),
      getOpenActivityChatId: () => (routeRef.current.agents?.view === "chat" ? routeRef.current.agents.chatId : null),
      onAuthRequired: signOut,
      onWorkspaceIdentity: applyWorkspaceIdentity,
      onMemberProfile: (user) => {
        if (roleRef.current !== user.role) applyActivityList(null);
        roleRef.current = user.role;
        applyMemberProfile(user);
        if (user.role !== "admin") {
          connection.stop();
          onDemoted();
        }
      },
      onAgentList: applyAgentList,
      onAgentThreads: applyAgentThreads,
      onAgentRoutines: applyAgentRoutines,
      onRoutineList: applyRoutineList,
      onAgentRun: applyAgentRun,
      onActivityList: applyActivityList,
      onActivityListUnavailable: applyActivityListUnavailable,
      onActivityConversation: applyActivityConversation,
      onActivityRun: applyActivityRun,
      onSkillCatalog: (items, installs) => applySkillCatalog({ items, installs }),
      onOrgEvent: applyOrgEvent,
      onAppList: applyAppList,
      onHarnesses: applyHarnesses,
      onAdminProfiles: applyAdminProfiles,
      onAdminIntegrations: applyAdminIntegrations,
      onAdminLLMConfig: applyAdminLLMConfig,
      onAdminIdentity: applyAdminIdentity,
      onThreadList: () => {},
      onChatStatus: () => {},
      onFrame: () => {},
      onSync: () => {},
    });
    socketRef.current = connection;
    registerSocketResync(connection.resync);
    return () => {
      socketRef.current = null;
      connection.stop();
    };
  }, [signOut, onDemoted]);

  useEffect(refresh, [route.agents, role, refresh]);

  useEffect(() => {
    // Map legacy agent/kagent bookmarks cleanly to the v0.9 Profiles section.
    if (route.tab === "settings" && route.settingsSection && LEGACY_PROFILE_SECTIONS.has(route.settingsSection)) {
      pushRoute(
        { ...CHAT_ROOT, tab: "settings", settingsSection: "profiles", settingsDetail: null },
        { replace: true },
      );
      return;
    }
    const canOpenSettings = SECTIONS.some(
      ({ id, admin: restricted }) => id === route.settingsSection && (!restricted || admin),
    );
    const isAgentsDirectoryRoute = route.agents?.view === "directory" || route.agents?.view === "agent";
    if (!isControlRoute(route) || isAgentsDirectoryRoute || (route.tab === "settings" && !canOpenSettings)) {
      pushRoute({ ...CHAT_ROOT, tab: "settings", settingsSection: "profiles" }, { replace: true });
    }
  }, [admin, pushRoute, route]);

  const nav = (destination: RoutePatch) => {
    const patch = { ...CHAT_ROOT, ...destination };
    return {
      href: routePath(applyRoutePatch(route, patch)),
      onClick: (event: React.MouseEvent<HTMLAnchorElement>) => {
        if (event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        event.preventDefault();
        pushRoute(patch);
        setDrawerOpen(false);
      },
    };
  };
  const viewer = { id: member?.id, email: profile.email, displayName: profile.display_name, role };
  const isActivityRoute = route.agents !== null && ["activity", "run", "trace", "chat"].includes(route.agents.view);
  const settings = (ids: string[]) =>
    SECTIONS.filter(({ id, admin: restricted }) => ids.includes(id) && (!restricted || admin)).map(
      ({ id, label, icon }) => ({
        label,
        icon,
        active:
          route.settingsSection === id ||
          (id === "profiles" && route.settingsSection !== null && LEGACY_PROFILE_SECTIONS.has(route.settingsSection)),
        destination: { tab: "settings", settingsSection: id } satisfies RoutePatch,
      }),
    );
  const groups = [
    {
      label: "Runtime",
      items: settings(["profiles", "harnesses"]),
    },
    {
      label: "Configuration",
      items: settings(["integrations", "llm-gateway"]),
    },
    { label: "Organization", items: settings(["workspace", "identity", "users", "teams"]) },
    {
      label: "Workspace",
      items: [
        { label: "Skills", icon: <Package />, active: !!route.skills, destination: { skills: CATALOG } },
        ...(admin ? [{ label: "Apps", icon: <LayoutGrid />, active: !!route.apps, destination: { apps: APPS } }] : []),
      ],
    },
    {
      label: "Monitoring",
      items: admin
        ? [
            {
              label: "Activity",
              icon: <Activity />,
              active: route.agents !== null && ["activity", "run", "trace", "chat"].includes(route.agents.view),
              destination: { agents: AGENTS_ACTIVITY },
            },
            ...settings(["usage"]),
          ]
        : [],
    },
  ];
  const activeGroup = groups.find(({ items }) => items.some(({ active }) => active));
  const activePage = activeGroup?.items.find(({ active }) => active)?.label;
  const runtimeDetail =
    route.settingsSection === "profiles" || route.settingsSection === "harnesses" ? route.settingsDetail : null;
  const runtimeDetailLabel =
    runtimeDetail === "new"
      ? route.settingsSection === "harnesses"
        ? "Register harness"
        : "New profile"
      : runtimeDetail
        ? "Edit"
        : null;
  const accountLabel = member?.display_name ?? profile.display_name ?? profile.email;

  const sidebar = (
    <nav aria-label="Guild Control Center navigation" className="min-h-0 flex-1 space-y-5 overflow-y-auto py-5">
      {groups
        .filter(({ items }) => items.length > 0)
        .map(({ label, items }) => (
          <section key={label} aria-label={label}>
            <h2 className="mb-1.5 px-4 text-xs font-semibold text-muted-foreground">{label}</h2>
            <ul className="space-y-0.5">
              {items.map((item) => (
                <li key={item.label}>
                  <a
                    {...nav(item.destination)}
                    aria-current={item.active ? "page" : undefined}
                    className="guild-sidebar-current flex min-h-9 items-center gap-2.5 border-l-2 border-transparent pl-3.5 pr-3 text-sm text-sidebar-foreground outline-none transition-colors hover:bg-sidebar-accent focus-visible:ring-1 focus-visible:ring-inset focus-visible:ring-ring aria-[current=page]:border-primary aria-[current=page]:font-semibold [&>svg]:size-4 [&>svg]:shrink-0"
                  >
                    {item.icon}
                    <span className="truncate">{item.label}</span>
                  </a>
                </li>
              ))}
            </ul>
          </section>
        ))}
    </nav>
  );

  return (
    <div className="guild-sidebar-theme flex h-dvh flex-col bg-background text-foreground">
      <header className="flex h-14 shrink-0 items-center gap-2 border-b border-border bg-card px-3 sm:px-5">
        <Sheet open={isMobile && drawerOpen} onOpenChange={setDrawerOpen}>
          <SheetTrigger asChild>
            <Button variant="ghost" size="icon" className="size-8 md:hidden" aria-label="Open navigation">
              <PanelLeft />
            </Button>
          </SheetTrigger>
          <SheetContent
            side="left"
            aria-describedby={undefined}
            className="guild-sidebar-theme max-w-[calc(100vw-2rem)] gap-0 bg-sidebar text-sidebar-foreground"
          >
            <SheetTitle className="border-b border-border px-4 py-4 text-sm font-semibold">Control Center</SheetTitle>
            {sidebar}
          </SheetContent>
        </Sheet>
        <div className="flex min-w-0 items-center gap-2.5">
          <img src="/brand/guild-icon-light.svg" alt="" className="size-5 shrink-0 dark:hidden" />
          <img src="/brand/guild-icon-dark.svg" alt="" className="hidden size-5 shrink-0 dark:block" />
          <span className="truncate text-sm font-semibold">Guild Control Center</span>
        </div>
        {workspace?.name && (
          <span className="ml-2 hidden truncate border-l border-border pl-4 text-sm text-muted-foreground sm:block">
            {workspace.name}
          </span>
        )}
        <div className="ml-auto flex shrink-0 items-center gap-1 sm:gap-3">
          <Button asChild variant="ghost" size="sm" className="text-muted-foreground">
            <a href="/chats" aria-label="Open Work">
              <span className="hidden sm:inline">Open Work</span>
              <ArrowUpRight />
            </a>
          </Button>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="sm" className="gap-2 px-2" aria-label="Account menu">
                <Avatar
                  src={member ? member.avatar_url : profile.avatar_url}
                  name={accountLabel}
                  email={profile.email}
                  className="size-6"
                />
                <span className="hidden max-w-36 truncate lg:inline">{accountLabel}</span>
                <ChevronsUpDown className="size-3.5 text-muted-foreground" aria-hidden="true" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-56">
              <DropdownMenuLabel className="truncate">{profile.email}</DropdownMenuLabel>
              <DropdownMenuSeparator />
              <DropdownMenuItem onSelect={signOut}>
                <LogOut className="size-4" /> Sign out
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </header>
      <div className="flex min-h-0 flex-1">
        <aside className="hidden w-56 shrink-0 flex-col border-r border-border bg-sidebar text-sidebar-foreground md:flex xl:w-60">
          {sidebar}
        </aside>
        <div className="flex min-w-0 flex-1 flex-col">
          {activeGroup && (
            <nav
              aria-label="Breadcrumb"
              className="flex min-h-10 shrink-0 items-center gap-2 border-b border-border px-4 text-xs sm:px-6 lg:px-8"
            >
              {activeGroup.label !== activePage && (
                <>
                  <span className="truncate text-muted-foreground">{activeGroup.label}</span>
                  <ChevronRight aria-hidden="true" className="size-3 shrink-0 text-muted-foreground" />
                </>
              )}
              {runtimeDetailLabel && route.settingsSection ? (
                <>
                  <a
                    {...nav({ tab: "settings", settingsSection: route.settingsSection, settingsDetail: null })}
                    className="text-muted-foreground hover:text-foreground"
                  >
                    {activePage}
                  </a>
                  <ChevronRight aria-hidden="true" className="size-3 shrink-0 text-muted-foreground" />
                  <span className="truncate font-medium">{runtimeDetailLabel}</span>
                </>
              ) : (
                <span className="truncate font-medium">{activePage}</span>
              )}
            </nav>
          )}
          <main className="control-surface flex min-h-0 min-w-0 flex-1 flex-col overflow-y-auto">
            {route.agents && isActivityRoute && (
              <AgentsPage
                route={route.agents}
                viewer={viewer}
                pushRoute={pushRoute}
                onOpenChat={openChat}
                onRefreshConversation={refresh}
              />
            )}
            {route.skills?.management && <SkillsPage route={route.skills} me={viewer} pushRoute={pushRoute} />}
            {admin && route.apps?.management && (
              <AppsSurface route={route.apps} pushRoute={pushRoute} onOpenChat={openChat} />
            )}
            {route.tab === "settings" && route.settingsSection === "integrations" && admin && (
              <IntegrationsSection
                detail={route.settingsDetail}
                onDetailChange={(settingsDetail) =>
                  pushRoute({ tab: "settings", settingsSection: "integrations", settingsDetail })
                }
              />
            )}
            {route.tab === "settings" &&
              route.settingsSection !== "integrations" &&
              (SECTIONS.some((section) => section.id === route.settingsSection && (!section.admin || admin)) ||
                (admin && route.settingsSection !== null && LEGACY_PROFILE_SECTIONS.has(route.settingsSection))) && (
                <ControlSettings route={route} pushRoute={pushRoute} />
              )}
          </main>
        </div>
      </div>
    </div>
  );
}

function AdminAccessRequired({ profile, signOut }: { profile: Profile; signOut: () => void }) {
  return (
    <div className="flex min-h-dvh flex-col items-center justify-center bg-background px-4 text-foreground">
      <div className="w-full max-w-md rounded-xl border border-border bg-card p-6 text-center shadow-sm">
        <div className="mx-auto mb-4 flex size-11 items-center justify-center rounded-full bg-destructive/10 text-destructive">
          <ShieldAlert className="size-5" aria-hidden="true" />
        </div>
        <h1 className="text-lg font-semibold">Admin access required</h1>
        <p className="mt-2 text-sm text-muted-foreground">
          Guild Control Center is restricted to Guild administrators. Your account (
          <span className="font-medium text-foreground">{profile.email}</span>) does not have the{" "}
          <code className="rounded bg-muted px-1 py-0.5 text-xs">guild-admin</code> role.
        </p>
        <div className="mt-6 flex flex-wrap items-center justify-center gap-2">
          <Button asChild size="sm">
            <a href="/chats">
              Open Work
              <ArrowUpRight className="size-4" />
            </a>
          </Button>
          <Button type="button" variant="outline" size="sm" onClick={signOut}>
            <LogOut className="size-4" />
            Sign out
          </Button>
        </div>
      </div>
    </div>
  );
}

export default function ControlApp() {
  const [profile, setProfile] = useState<Profile | null>();
  useEffect(() => {
    let live = true;
    const callback = consumeAuthFragment(window.location);
    if (callback) {
      writeAddress(callback.canonicalUrl, { replace: true });
      if (callback.token) setToken(callback.token);
    }
    void apiMe()
      .catch(() => null)
      .then((value) => {
        if (live) setProfile(value);
      });
    return () => {
      live = false;
    };
  }, []);
  const signOut = useCallback(() => {
    markSignedOut();
    void apiLogout().then((res) => {
      clearToken();
      resetSessionState();
      if (!HAS_ENGINE && res.logoutUrl) {
        window.location.assign(res.logoutUrl);
        return;
      }
      setProfile(null);
    });
  }, []);
  const onDemoted = useCallback(() => {
    setProfile((current) => (current ? { ...current, role: "member" } : current));
  }, []);
  return (
    <ThemeProvider>
      {profile === undefined ? null : !profile ? (
        <WebLogin title="Guild Control Center" onLoggedIn={setProfile} />
      ) : profile.role !== "admin" ? (
        <AdminAccessRequired profile={profile} signOut={signOut} />
      ) : (
        <Management profile={profile} signOut={signOut} onDemoted={onDemoted} />
      )}
      <ThemedToaster />
    </ThemeProvider>
  );
}
