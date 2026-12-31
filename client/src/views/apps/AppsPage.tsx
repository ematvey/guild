import { Input } from "@guild/ui/components/input";
import { DataTable } from "@guild/ui/components/data-table";
import type { ColumnDef } from "@tanstack/react-table";
import { PageHeader } from "../../components/page-header";
// App collections and details have separate URLs. The member socket supplies the collection.

import { useEffect, useState } from "react";
import {
  Add01Icon,
  AlertCircleIcon,
  ArrowDown01Icon,
  BubbleChatIcon,
  CheckmarkCircle02Icon,
  DashboardSquare01Icon,
  Delete02Icon,
  FlashIcon,
  Globe02Icon,
  Plug01Icon,
  ShieldCheckIcon,
  UserMultiple02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import {
  type ContextMenuPoint,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  PointerContextMenu,
} from "@guild/ui/components/dropdown-menu";
import type { App, TeamAppSimulation } from "@guild/wire/rest";
import { useMemberProfile } from "../../lib/profile-store";
import { CAPTION_BUTTONS_INSET } from "../../lib/titlebar";
import { relativeTime } from "../../lib/relative-time";
import { useApps } from "./apps-store";
import { APPS_HOME, type AppsRoute } from "./apps-route";
import { deleteApp, getAppDetail, type AppDetail } from "./apps-api";
import { groupUnavailableFunctions, unavailableGroupMessage } from "./unavailable";
import { AppFrame } from "./AppFrame";
import { AccessPanel } from "../access/AccessPanel";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@guild/ui/components/alert-dialog";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import { FadeText } from "@guild/ui/components/fade-text";

type Navigate = (next: AppsRoute, options?: { replace?: boolean }) => void;

/** True when the App declares at least one live data function. */
export function appHasLiveTools(app: Pick<App, "functions">): boolean {
  return app.functions.length > 0;
}

/** "1 live tool" / "3 live tools". */
export function liveToolsLabel(app: Pick<App, "functions">): string {
  const n = app.functions.length;
  return `${n} live ${n === 1 ? "tool" : "tools"}`;
}

/** Full timestamp tooltip for an updated_at stamp. */
function fullTime(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? "" : d.toLocaleString();
}

function AccessStatusBadge({
  status,
  missingConnections,
}: {
  status?: "ready" | "needs_connection" | "unavailable";
  missingConnections?: string[];
}) {
  if (!status || status === "ready") {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 text-sm font-medium text-emerald-700 dark:text-emerald-400">
        <Icon icon={CheckmarkCircle02Icon} className="size-3.5" /> Ready
      </span>
    );
  }
  if (status === "needs_connection") {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 text-sm font-medium text-amber-800 dark:text-amber-300">
        <Icon icon={Plug01Icon} className="size-3.5" /> Connect {missingConnections?.join(", ") || "account"}
      </span>
    );
  }
  return (
    <span className="inline-flex shrink-0 items-center gap-1 text-sm font-medium text-muted-foreground">
      <Icon icon={AlertCircleIcon} className="size-3.5" /> Unavailable
    </span>
  );
}

function TeamAccessSimulationPanel({ teams }: { teams: TeamAppSimulation[] }) {
  if (teams.length === 0) {
    return <p className="text-sm text-muted-foreground">No teams available yet.</p>;
  }
  return (
    <div className="space-y-3">
      <p className="text-sm text-muted-foreground">
        Preview of which teams can use this App based on current access settings and required personal connections.
      </p>
      <div className="divide-y divide-border rounded-lg border border-border bg-card">
        {teams.map((t) => (
          <div key={t.team_id} className="space-y-1.5 px-3.5 py-2.5 text-sm">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-2">
                <span className="font-medium text-sm text-foreground">{t.team_name}</span>
                <span className="text-muted-foreground">
                  {t.member_count} {t.member_count === 1 ? "member" : "members"}
                </span>
              </div>
              {t.status === "ready" ? (
                <span className="text-sm font-medium text-emerald-700 dark:text-emerald-400">Ready</span>
              ) : t.status === "requires_user_connection" ? (
                <span className="text-sm font-medium text-amber-800 dark:text-amber-300">
                  Needs personal connection
                </span>
              ) : (
                <span className="text-sm font-medium text-destructive">Blocked</span>
              )}
            </div>
            {t.required_connections.length > 0 && (
              <div className="text-muted-foreground">
                Members must connect: <span className="font-mono">{t.required_connections.join(", ")}</span>
              </div>
            )}
            {t.blocking_tools.length > 0 && (
              <ul className="space-y-0.5 text-destructive">
                {t.blocking_tools.map((b) => (
                  <li key={`${b.integration}:${b.tool}`}>
                    <code className="font-mono">
                      {b.integration}/{b.tool}
                    </code>
                    : {b.reason}
                  </li>
                ))}
              </ul>
            )}
          </div>
        ))}
      </div>
    </div>
  );
}

function AppRow({
  app,
  selected,
  onClick,
  onContextMenu,
}: {
  app: App;
  selected: boolean;
  onClick: () => void;
  onContextMenu?: (event: React.MouseEvent<HTMLButtonElement>) => void;
}) {
  return (
    <li>
      <button
        type="button"
        onClick={onClick}
        onContextMenu={onContextMenu}
        aria-current={selected ? "page" : undefined}
        className={`flex w-full items-start gap-3 rounded-md px-2.5 py-2 text-left outline-none transition-colors focus-visible:ring-2 focus-visible:ring-ring ${
          selected ? "bg-sidebar-accent" : "hover:bg-sidebar-accent/60"
        }`}
      >
        <span className="min-w-0 flex-1">
          <span className="flex flex-wrap items-center gap-1.5">
            <FadeText className="text-sm font-medium">{app.name}</FadeText>
            {app.visibility === "org" && (
              <Icon icon={Globe02Icon} aria-label="Shared with the org" className="size-3 shrink-0" />
            )}
            {appHasLiveTools(app) && (
              <span className="inline-flex items-center gap-1 text-sm text-muted-foreground">
                <Icon icon={FlashIcon} className="size-3.5" /> {liveToolsLabel(app)}
              </span>
            )}
            {app.access_status && (
              <AccessStatusBadge status={app.access_status} missingConnections={app.missing_connections} />
            )}
          </span>
          {stripMarkdown(app.description) !== "" && (
            <FadeText className="mt-0.5 block text-sm text-muted-foreground">{stripMarkdown(app.description)}</FadeText>
          )}
          <span className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-sm text-muted-foreground">
            <span className="flex min-w-0 items-center gap-1.5">
              <Avatar
                src={app.owner_avatar_url}
                name={app.owner_label}
                alt={app.owner_label}
                className="size-5 text-3xs"
              />
              <FadeText>{app.owner_label}</FadeText>
            </span>
            <span aria-hidden="true">·</span>
            <span>v{app.version}</span>
            <span aria-hidden="true">·</span>
            <time dateTime={app.updated_at} title={fullTime(app.updated_at)}>
              updated {relativeTime(app.updated_at)}
            </time>
          </span>
        </span>
      </button>
    </li>
  );
}

function NoApps() {
  return (
    <div className="flex h-full items-center justify-center p-6">
      <EmptyState
        icon={DashboardSquare01Icon}
        title="Apps your agents build"
        hint={
          <>
            Ask an agent for a page that shows live data, for example “build an app with open deals by stage from
            HubSpot”. It publishes the page here; you can share it with the org. Each person who opens it sees data
            through their own integration access.
          </>
        }
      />
    </div>
  );
}

function AppHeader({
  app,
  detail,
  canShare,
  canDelete,
  canSimulateTeams,
  onBack,
  onOpenChat,
  onOpenConnections,
  onDeleted,
  onEditAccess,
  onOpenTeamSim,
}: {
  app: App;
  detail: AppDetail | null;
  canShare: boolean;
  canDelete: boolean;
  canSimulateTeams: boolean;
  onBack: () => void;
  onOpenChat: ((chatId: string) => void) | null;
  onOpenConnections?: () => void;
  onDeleted: () => void;
  onEditAccess: () => void;
  onOpenTeamSim: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [contextPoint, setContextPoint] = useState<ContextMenuPoint | null>(null);
  const act = async (work: () => Promise<unknown>) => {
    setBusy(true);
    setError(null);
    try {
      await work();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const unavailable = groupUnavailableFunctions(detail?.functions ?? []);
  const missingConnections = detail?.missing_connections ?? app.missing_connections ?? [];
  const work = true;
  const metadata = (
    <span className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm text-muted-foreground">
      <span className="flex min-w-0 items-center gap-1.5">
        <Avatar src={app.owner_avatar_url} name={app.owner_label} alt={app.owner_label} className="size-5 text-3xs" />
        <FadeText className="font-medium text-foreground">{app.owner_label}</FadeText>
      </span>
      {app.agent_name !== null && <span>with {app.agent_name}</span>}
      <span aria-hidden="true">·</span>
      <span>v{app.version}</span>
      <span aria-hidden="true">·</span>
      <time dateTime={app.updated_at} title={fullTime(app.updated_at)}>
        updated {relativeTime(app.updated_at)}
      </time>
      {appHasLiveTools(app) && (
        <>
          <span aria-hidden="true">·</span>
          <span className="inline-flex items-center gap-1 text-muted-foreground">
            <Icon icon={FlashIcon} className="size-3.5" /> {liveToolsLabel(app)}
          </span>
        </>
      )}
      <span aria-hidden="true">·</span>
      <span>{app.visibility === "org" ? "Shared with the org" : "Private"}</span>
    </span>
  );
  const hasActions = canShare || canDelete || canSimulateTeams || (onOpenChat !== null && app.chat_id !== null);
  const menuItems = (
    <>
      {work && (
        <>
          <div className="px-2 py-1.5">{metadata}</div>
          {hasActions && <DropdownMenuSeparator />}
        </>
      )}
      {onOpenChat !== null && app.chat_id !== null && (
        <DropdownMenuItem onSelect={() => onOpenChat(app.chat_id!)}>
          <Icon icon={BubbleChatIcon} className="size-4" /> Open the chat that built it
        </DropdownMenuItem>
      )}
      {canSimulateTeams && (
        <DropdownMenuItem onSelect={() => onOpenTeamSim()}>
          <Icon icon={ShieldCheckIcon} className="size-4" /> Team access simulation
        </DropdownMenuItem>
      )}
      {canShare && (
        <DropdownMenuItem onSelect={() => onEditAccess()}>
          <Icon icon={UserMultiple02Icon} className="size-4" /> Sharing
        </DropdownMenuItem>
      )}
      {canDelete && (
        <>
          <DropdownMenuSeparator />
          <DropdownMenuItem
            className="text-destructive focus:text-destructive"
            onSelect={() => setDeleteOpen(true)}
          >
            <Icon icon={Delete02Icon} className="size-4" /> Delete
          </DropdownMenuItem>
        </>
      )}
    </>
  );
  const actions = (work || hasActions) && (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            variant={work ? "ghost" : "outline"}
            size={work ? "icon" : "sm"}
            className={work ? "size-8 text-muted-foreground" : undefined}
            aria-label={work ? "App options" : undefined}
            title={work ? "App options" : undefined}
            disabled={busy}
          >
            {work ? <Icon icon={ArrowDown01Icon} aria-hidden="true" /> : "Manage"}
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align={work ? "start" : "end"} className={work ? "w-80 max-w-[calc(100vw-2rem)]" : "w-56"}>
          {menuItems}
        </DropdownMenuContent>
      </DropdownMenu>
      <PointerContextMenu
        point={contextPoint}
        onClose={() => setContextPoint(null)}
        className={work ? "w-80 max-w-[calc(100vw-2rem)]" : "w-56"}
      >
        {menuItems}
      </PointerContextMenu>
      <AlertDialog
        open={deleteOpen}
        onOpenChange={(open) => {
          if (!busy) setDeleteOpen(open);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete “{app.name}”?</AlertDialogTitle>
            <AlertDialogDescription>Everyone it is shared with loses access to it.</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={busy}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={busy}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              onClick={(e) => {
                e.preventDefault();
                if (busy) return;
                void act(async () => {
                  try {
                    await deleteApp(app.id);
                    setDeleteOpen(false);
                    onDeleted();
                  } catch (err) {
                    setDeleteOpen(false);
                    throw err;
                  }
                });
              }}
            >
              {busy ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
  return (
    <div
      onContextMenu={
        work || hasActions
          ? (event) => {
              event.preventDefault();
              setContextPoint({ x: event.clientX, y: event.clientY });
            }
          : undefined
      }
      className={`shrink-0 border-b border-border bg-background ${work ? "" : `px-4 py-3 ${CAPTION_BUTTONS_INSET}`}`}
    >
      {work ? (
        <PageHeader
          variant="work"
          compact
          inlineActions
          title={app.name}
          back={{ label: "Apps", onClick: onBack }}
          actions={actions || undefined}
        />
      ) : (
        <PageHeader
          variant="bar"
          title={app.name}
          description={metadata}
          back={{ label: "Apps", onClick: onBack }}
          actions={actions || undefined}
        />
      )}
      {error !== null && (
        <div className={work ? "px-3 pb-2" : undefined}>
          <p role="alert" className="mt-2 text-sm text-destructive">
            {error}
          </p>
        </div>
      )}
      {missingConnections.length > 0 && (
        <div className={work ? "px-3 pb-2" : undefined}>
          <div className="mt-2 flex flex-wrap items-center justify-between gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-sm text-amber-900 dark:text-amber-200">
            <span>
              Connect your personal account for <strong>{missingConnections.join(", ")}</strong> to load live data in
              this app.
            </span>
            {onOpenConnections && (
              <Button size="sm" variant="outline" onClick={onOpenConnections}>
                <Icon icon={Plug01Icon} className="size-3.5" /> Open Connections
              </Button>
            )}
          </div>
        </div>
      )}
      {unavailable.length > 0 && (
        <div className={`min-w-0 space-y-0.5 text-sm text-muted-foreground ${work ? "px-3 pb-2" : ""}`}>
          <p className="mt-2 font-medium text-foreground">Some data is unavailable</p>
          {unavailable.map((group) => (
            <p key={group.key}>{unavailableGroupMessage(group)}</p>
          ))}
          <details className="group">
            <summary className="cursor-pointer list-none text-sm text-muted-foreground hover:text-foreground focus-visible:outline focus-visible:outline-ring">
              Show details ({unavailable.reduce((sum, group) => sum + group.functions.length, 0)})
            </summary>
            <ul className="mt-1 space-y-1">
              {unavailable.map((group) => (
                <li key={group.key}>
                  <span className="font-medium text-foreground">{group.label}</span>
                  {": "}
                  {group.functions.join(", ")}
                </li>
              ))}
            </ul>
          </details>
        </div>
      )}
    </div>
  );
}

function OpenApp({
  app,
  management,
  me,
  navigate,
  onOpenChat,
  onOpenConnections,
}: {
  app: App;
  management: boolean;
  me: { id: string; role: string } | null;
  navigate: Navigate;
  onOpenChat: ((chatId: string) => void) | null;
  onOpenConnections?: () => void;
}) {
  const [detail, setDetail] = useState<AppDetail | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    let dead = false;
    setError(null);
    setDetail(null);
    getAppDetail(app.id)
      .then((next) => {
        if (!dead) setDetail(next);
      })
      .catch((e: unknown) => {
        if (!dead) setError(e instanceof Error ? e.message : String(e));
      });
    return () => {
      dead = true;
    };
  }, [app.id, app.version]);
  const isOwner = me !== null && app.owner_user_id === me.id;
  const admin = me?.role === "admin";
  const canDelete = isOwner || (management && admin);
  const canShare = isOwner || app.can_edit || (admin && management);
  const canSimulateTeams = isOwner || app.can_edit || Boolean(admin);
  const [accessOpen, setAccessOpen] = useState(false);
  const [teamSimOpen, setTeamSimOpen] = useState(false);
  const current = detail !== null && detail.app.id === app.id ? detail : null;
  return (
    <div className="flex h-full min-h-0 flex-col">
      <AppHeader
        app={app}
        detail={current}
        canShare={canShare}
        canDelete={canDelete}
        canSimulateTeams={canSimulateTeams}
        onBack={() => navigate(APPS_HOME)}
        onOpenChat={onOpenChat}
        onOpenConnections={onOpenConnections}
        onDeleted={() => navigate(APPS_HOME, { replace: true })}
        onEditAccess={() => setAccessOpen(true)}
        onOpenTeamSim={() => setTeamSimOpen(true)}
      />
      <Dialog open={accessOpen} onOpenChange={setAccessOpen}>
        <DialogContent data-scrollable className="max-h-[85vh] max-w-2xl overflow-y-auto" aria-describedby={undefined}>
          <DialogHeader>
            <DialogTitle>Sharing</DialogTitle>
          </DialogHeader>
          <AccessPanel kind="app" id={app.id} />
          {current?.team_access && current.team_access.length > 0 && (
            <div className="border-t border-border pt-4">
              <h3 className="mb-2 text-sm font-medium text-foreground">Simulated team access</h3>
              <TeamAccessSimulationPanel teams={current.team_access} />
            </div>
          )}
        </DialogContent>
      </Dialog>
      <Dialog open={teamSimOpen} onOpenChange={setTeamSimOpen}>
        <DialogContent data-scrollable className="max-h-[85vh] max-w-2xl overflow-y-auto" aria-describedby={undefined}>
          <DialogHeader>
            <DialogTitle>Team access simulation</DialogTitle>
          </DialogHeader>
          <TeamAccessSimulationPanel teams={current?.team_access ?? []} />
        </DialogContent>
      </Dialog>
      <div className="min-h-0 flex-1">
        {error !== null ? (
          <p role="alert" className="p-6 text-sm text-destructive">
            {error}
          </p>
        ) : current === null ? (
          <div className="flex h-full items-center justify-center text-sm text-muted-foreground">Opening…</div>
        ) : (
          <AppFrame app={{ id: app.id, name: app.name, version: current.app.version }} functions={current.functions} />
        )}
      </div>
    </div>
  );
}

export function AppsPage({
  route,
  navigate,
  onOpenChat,
  onCreateApp,
  onOpenConnections,
}: {
  route: AppsRoute;
  navigate: Navigate;
  onOpenChat: ((chatId: string) => void) | null;
  onCreateApp?: () => void;
  onOpenConnections?: () => void;
}) {
  const apps = useApps();
  const [query, setQuery] = useState("");
  const [rowContext, setRowContext] = useState<{ app: App; point: ContextMenuPoint } | null>(null);
  const profile = useMemberProfile();
  const me = profile === null ? null : { id: profile.id, role: profile.role };
  const open = route.appId === null ? null : ((apps ?? []).find((app) => app.id === route.appId) ?? null);
  const missing = route.appId !== null && apps !== null && open === null;

  const page =
    open !== null ? (
      <OpenApp
        key={open.id}
        app={open}
        management={route.management === true}
        me={me}
        navigate={navigate}
        onOpenChat={onOpenChat}
        onOpenConnections={onOpenConnections}
      />
    ) : missing ? (
      <div className="flex h-full items-center justify-center p-6">
        <EmptyState
          icon={DashboardSquare01Icon}
          title="This app is gone"
          hint="It was deleted, or its owner stopped sharing it."
          action={
            <Button variant="outline" onClick={() => navigate(APPS_HOME, { replace: true })}>
              All apps
            </Button>
          }
        />
      </div>
    ) : (
      <NoApps />
    );

  if (!route.management) {
    if (route.appId !== null) return page;
    const needle = query.trim().toLowerCase();
    const visible = apps?.filter((app) =>
      `${app.name} ${app.description} ${app.owner_label}`.toLowerCase().includes(needle),
    );
    const groups = [
      { label: "Your apps", items: visible?.filter((app) => app.owner_user_id === me?.id) ?? [] },
      { label: "Shared with you", items: visible?.filter((app) => app.owner_user_id !== me?.id) ?? [] },
    ];
    return (
      <div className="flex min-h-0 flex-1 flex-col">
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
          <PageHeader
            variant="work"
            title="Apps"
            actions={
              onCreateApp && (
                <Button
                  variant="ghost"
                  size="icon"
                  aria-label="Create app in chat"
                  title="Create app in chat"
                  onClick={onCreateApp}
                >
                  <Icon icon={Add01Icon} />
                </Button>
              )
            }
          />
          <div className="work-page-content pb-2">
            <Input
              className="w-full sm:w-[280px]"
              type="search"
              aria-label="Search apps"
              placeholder="Search apps"
              value={query}
              onChange={(event) => setQuery(event.target.value)}
            />
          </div>
          <div className="work-page-content space-y-6 pb-8 pt-3">
            {visible === undefined ? (
              <SkeletonRows rows={4} />
            ) : apps?.length === 0 ? (
              <NoApps />
            ) : visible.length === 0 ? (
              <EmptyState icon={DashboardSquare01Icon} title="No matching apps" />
            ) : (
              groups
                .filter(({ items }) => items.length > 0)
                .map(({ label, items }) => (
                  <section key={label} className="space-y-2">
                    <h2 className="text-sm font-semibold">{label}</h2>
                    <ul className="divide-y divide-border border-y border-border">
                      {items.map((app) => (
                        <AppRow
                          key={app.id}
                          app={app}
                          selected={false}
                          onClick={() => navigate({ appId: app.id })}
                          onContextMenu={(event) => {
                            event.preventDefault();
                            setRowContext({ app, point: { x: event.clientX, y: event.clientY } });
                          }}
                        />
                      ))}
                    </ul>
                  </section>
                ))
            )}
          </div>
        </div>
        <PointerContextMenu point={rowContext?.point ?? null} onClose={() => setRowContext(null)} className="w-56">
          {rowContext && (
            <>
              <DropdownMenuItem onSelect={() => navigate({ appId: rowContext.app.id })}>
                <Icon icon={DashboardSquare01Icon} className="size-4" /> Open app
              </DropdownMenuItem>
              {onOpenChat !== null && rowContext.app.chat_id !== null && (
                <DropdownMenuItem onSelect={() => onOpenChat(rowContext.app.chat_id!)}>
                  <Icon icon={BubbleChatIcon} className="size-4" /> Open the chat that built it
                </DropdownMenuItem>
              )}
            </>
          )}
        </PointerContextMenu>
      </div>
    );
  }

  if (route.appId !== null) return page;

  const columns: ColumnDef<App>[] = [
    {
      accessorKey: "name",
      header: "App",
      cell: ({ row }) => (
        <div className="min-w-0">
          <span className="flex flex-wrap items-center gap-1.5">
            <span className="font-medium text-primary [overflow-wrap:anywhere]">{row.original.name}</span>
            {appHasLiveTools(row.original) && (
              <span className="inline-flex items-center gap-1 text-sm text-muted-foreground">
                <Icon icon={FlashIcon} className="size-3.5" /> {liveToolsLabel(row.original)}
              </span>
            )}
          </span>
          {row.original.description && (
            <p className="mt-0.5 line-clamp-2 text-sm text-muted-foreground">
              {stripMarkdown(row.original.description)}
            </p>
          )}
        </div>
      ),
    },
    {
      id: "author",
      accessorKey: "owner_label",
      header: "Author",
      cell: ({ row }) => (
        <span className="flex min-w-0 items-center gap-1.5">
          <Avatar
            src={row.original.owner_avatar_url}
            name={row.original.owner_label}
            alt={row.original.owner_label}
            className="size-5 text-3xs"
          />
          <FadeText>{row.original.owner_label}</FadeText>
        </span>
      ),
    },
    {
      id: "access",
      accessorFn: (app) => (app.owner_user_id === me?.id ? "Owned by you" : "Shared"),
      header: "Access",
    },
    {
      accessorKey: "updated_at",
      header: "Updated",
      cell: ({ row }) => <time dateTime={row.original.updated_at}>{relativeTime(row.original.updated_at)}</time>,
    },
  ];
  return (
    <section data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
      <div className="work-page-content py-6 sm:py-10">
        <PageHeader title="Apps" description="Browse apps published to this workspace." />
        <DataTable
          columns={columns}
          data={apps}
          search={(app) => `${app.name} ${app.description ?? ""} ${app.owner_label}`}
          searchPlaceholder="Search apps"
          onRowClick={(app) => navigate({ appId: app.id })}
          empty={
            <EmptyState icon={DashboardSquare01Icon} title={apps?.length ? "No matching apps" : "No apps published"} />
          }
        />
      </div>
    </section>
  );
}
