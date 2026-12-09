import { Input } from "@guild/ui/components/input";
import { DataTable } from "@guild/ui/components/data-table";
import type { ColumnDef } from "@tanstack/react-table";
import { PageHeader } from "../../components/page-header";
// App collections and details have separate URLs. The member socket supplies the collection.

import { useEffect, useState } from "react";
import { ChevronDown, Plus, Globe, LayoutGrid, MessageSquare, ShieldCheck, Trash2, Users } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import type { App } from "@guild/wire/rest";
import { useMemberProfile } from "../../lib/profile-store";
import { CAPTION_BUTTONS_INSET } from "../../lib/titlebar";
import { relativeTime } from "../../lib/relative-time";
import { useApps } from "./apps-store";
import { APPS_HOME, type AppsRoute } from "./apps-route";
import { clearAppGrants, deleteApp, getAppDetail, type AppDetail } from "./apps-api";
import { AppFrame } from "./AppFrame";
import { AccessPanel } from "../access/AccessPanel";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";

type Navigate = (next: AppsRoute, options?: { replace?: boolean }) => void;

function AppRow({ app, selected, onClick }: { app: App; selected: boolean; onClick: () => void }) {
  return (
    <li>
      <button
        type="button"
        onClick={onClick}
        aria-current={selected ? "page" : undefined}
        className={`flex w-full items-start gap-3 rounded-md px-2.5 py-2 text-left outline-none transition-colors focus-visible:ring-2 focus-visible:ring-ring ${
          selected ? "bg-sidebar-accent" : "hover:bg-sidebar-accent/60"
        }`}
      >
        <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-background text-muted-foreground">
          <LayoutGrid className="size-4" />
        </span>
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-1.5">
            <span className="truncate text-sm font-medium">{app.name}</span>
            {app.visibility === "org" && <Globe aria-label="Shared with the org" className="size-3 shrink-0" />}
          </span>
          <span className="block truncate text-xs text-muted-foreground">
            {app.description !== "" ? app.description : `by ${app.owner_label}`}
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
        icon={LayoutGrid}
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
  onBack,
  onOpenChat,
  onDeleted,
  onGrantsCleared,
  onEditAccess,
}: {
  app: App;
  detail: AppDetail | null;
  canShare: boolean;
  canDelete: boolean;
  onBack: () => void;
  onOpenChat: ((chatId: string) => void) | null;
  onDeleted: () => void;
  onGrantsCleared: () => void;
  onEditAccess: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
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
  const unavailable = (detail?.functions ?? []).filter((fn) => !fn.available);
  const asks = (detail?.functions ?? []).some((fn) => fn.available && fn.confirm);
  const work = import.meta.env.MODE !== "control";
  const metadata = (
    <span
      className={
        work ? "whitespace-normal break-words text-muted-foreground" : "truncate text-xs text-muted-foreground"
      }
    >
      {app.visibility === "org" ? "Shared with the org" : "Private"} · by {app.owner_label}
      {app.agent_name !== null ? ` with ${app.agent_name}` : ""} · v{app.version} · updated{" "}
      {relativeTime(app.updated_at)}
    </span>
  );
  const hasActions = canShare || canDelete || asks || (onOpenChat !== null && app.chat_id !== null);
  const actions = (work || hasActions) && (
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
          {work ? <ChevronDown aria-hidden="true" /> : "Manage"}
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align={work ? "start" : "end"} className={work ? "w-80 max-w-[calc(100vw-2rem)]" : "w-56"}>
        {work && (
          <>
            <div className="px-2 py-1.5">{metadata}</div>
            {hasActions && <DropdownMenuSeparator />}
          </>
        )}
        {onOpenChat !== null && app.chat_id !== null && (
          <DropdownMenuItem onSelect={() => onOpenChat(app.chat_id!)}>
            <MessageSquare className="size-4" /> Open the chat that built it
          </DropdownMenuItem>
        )}
        {asks && (
          <DropdownMenuItem
            onSelect={() =>
              void act(async () => {
                await clearAppGrants(app.id);
                onGrantsCleared();
              })
            }
          >
            <ShieldCheck className="size-4" /> Ask again before data access
          </DropdownMenuItem>
        )}
        {canShare && (
          <DropdownMenuItem onSelect={() => onEditAccess()}>
            <Users className="size-4" /> Sharing
          </DropdownMenuItem>
        )}
        {canDelete && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem
              className="text-destructive focus:text-destructive"
              onSelect={() => {
                if (!window.confirm(`Delete ${app.name}? Everyone it is shared with loses it.`)) return;
                void act(async () => {
                  await deleteApp(app.id);
                  onDeleted();
                });
              }}
            >
              <Trash2 className="size-4" /> Delete
            </DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
  return (
    <div
      className={`shrink-0 border-b border-border bg-background ${work ? "" : `px-4 py-3 ${CAPTION_BUTTONS_INSET}`}`}
    >
      {work ? (
        <PageHeader
          variant="work"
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
        <p role="alert" className={`mt-2 text-xs text-destructive ${work ? "work-page-content" : ""}`}>
          {error}
        </p>
      )}
      {unavailable.length > 0 && (
        <p className={`mt-2 text-xs text-muted-foreground ${work ? "work-page-content" : ""}`}>
          Some data is not available to you:{" "}
          {unavailable.map((fn) => `${fn.name} (${fn.reason ?? "no access"})`).join(", ")}.
        </p>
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
}: {
  app: App;
  management: boolean;
  me: { id: string; role: string } | null;
  navigate: Navigate;
  onOpenChat: ((chatId: string) => void) | null;
}) {
  const [detail, setDetail] = useState<AppDetail | null>(null);
  const [error, setError] = useState<string | null>(null);
  // Bumped when the viewer clears their grants: the detail re-reads and the
  // frame starts over, so its next calls ask again.
  const [epoch, setEpoch] = useState(0);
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
  }, [app.id, app.version, epoch]);
  const isOwner = me !== null && app.owner_user_id === me.id;
  const admin = me?.role === "admin";
  const canDelete = isOwner || (management && admin);
  const canShare = isOwner || (app.can_edit && (!admin || management));
  const [accessOpen, setAccessOpen] = useState(false);
  const current = detail !== null && detail.app.id === app.id ? detail : null;
  return (
    <div className="flex h-full min-h-0 flex-col">
      <AppHeader
        app={app}
        detail={current}
        canShare={canShare}
        canDelete={canDelete}
        onBack={() => navigate(APPS_HOME)}
        onOpenChat={onOpenChat}
        onDeleted={() => navigate(APPS_HOME, { replace: true })}
        onGrantsCleared={() => setEpoch((n) => n + 1)}
        onEditAccess={() => setAccessOpen(true)}
      />
      <Dialog open={accessOpen} onOpenChange={setAccessOpen}>
        <DialogContent className="max-h-[85vh] max-w-2xl overflow-y-auto" aria-describedby={undefined}>
          <DialogHeader>
            <DialogTitle>Sharing</DialogTitle>
          </DialogHeader>
          <AccessPanel kind="app" id={app.id} />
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
          <AppFrame
            key={epoch}
            app={{ id: app.id, name: app.name, version: current.app.version }}
            functions={current.functions}
          />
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
}: {
  route: AppsRoute;
  navigate: Navigate;
  onOpenChat: ((chatId: string) => void) | null;
  onCreateApp?: () => void;
}) {
  const apps = useApps();
  const [query, setQuery] = useState("");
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
      />
    ) : missing ? (
      <div className="flex h-full items-center justify-center p-6">
        <EmptyState
          icon={LayoutGrid}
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
    const visible = apps?.filter((app) => `${app.name} ${app.description}`.toLowerCase().includes(needle));
    const groups = [
      { label: "Your apps", items: visible?.filter((app) => app.owner_user_id === me?.id) ?? [] },
      { label: "Shared with you", items: visible?.filter((app) => app.owner_user_id !== me?.id) ?? [] },
    ];
    return (
      <div className="flex min-h-0 flex-1 flex-col">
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
                <Plus />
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
        <div className="min-h-0 flex-1 overflow-auto">
          <div className="work-page-content space-y-6 pb-8 pt-3">
            {visible === undefined ? (
              <SkeletonRows rows={4} />
            ) : apps?.length === 0 ? (
              <NoApps />
            ) : visible.length === 0 ? (
              <EmptyState icon={LayoutGrid} title="No matching apps" />
            ) : (
              groups
                .filter(({ items }) => items.length > 0)
                .map(({ label, items }) => (
                  <section key={label} className="space-y-2">
                    <h2 className="text-base font-semibold">{label}</h2>
                    <ul className="divide-y divide-border border-y border-border">
                      {items.map((app) => (
                        <AppRow key={app.id} app={app} selected={false} onClick={() => navigate({ appId: app.id })} />
                      ))}
                    </ul>
                  </section>
                ))
            )}
          </div>
        </div>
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
          <span className="font-medium text-primary [overflow-wrap:anywhere]">{row.original.name}</span>
          {row.original.description && (
            <p className="mt-0.5 line-clamp-2 text-xs text-muted-foreground">{row.original.description}</p>
          )}
        </div>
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
    <section className="console-content min-h-0 overflow-y-auto">
      <PageHeader title="Apps" description="Browse apps published to this workspace." />
      <DataTable
        columns={columns}
        data={apps}
        search={(app) => `${app.name} ${app.description ?? ""}`}
        searchPlaceholder="Search apps"
        onRowClick={(app) => navigate({ appId: app.id })}
        empty={<EmptyState icon={LayoutGrid} title={apps?.length ? "No matching apps" : "No apps published"} />}
      />
    </section>
  );
}
