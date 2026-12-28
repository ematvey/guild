import { useEffect, useState } from "react";
import {
  Add01Icon,
  ArrowLeft02Icon,
  ArrowRight01Icon,
  ArrowRight02Icon,
  Building03Icon,
  Calendar03Icon,
  DashboardSquare01Icon,
  InboxIcon,
  LaptopPhoneSyncIcon,
  Layers01Icon,
  PackageIcon,
  PencilEdit02Icon,
  PlugSocketIcon,
  Search01Icon,
  Settings01Icon,
  Task01Icon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { Button } from "@guild/ui/components/button";
import { modKey } from "../components/hotkey-hint";
import { useMachines } from "../lib/machines-store";
import { HAS_SHELL } from "../lib/session";
import { UserBadge } from "../components/user-badge";
import { ServerMenuItems } from "./server-menu";
import { CloseSidebarButton, CollapseButton } from "./sidebar/chrome";
import { CAPTION_BUTTONS_INSET, TOP_ROW, TRAFFIC_LIGHTS_INSET, titleBarDragDeep } from "../lib/titlebar";
import type { ChatRoute } from "./thread/route";
import { FadeText } from "@guild/ui/components/fade-text";

export type RailTab = ChatRoute["tab"] | "skills" | "apps" | "spaces";

export function WorkSidebarHeader({
  onToggle,
  expanded,
  onClose,
  showDivider,
}: {
  onToggle?: () => void;
  expanded?: boolean;
  onClose?: () => void;
  showDivider?: boolean;
}) {
  if (onClose) {
    return (
      <div
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 px-2 ${TOP_ROW} ${TRAFFIC_LIGHTS_INSET} ${showDivider ? "border-b border-border/60" : "border-b border-transparent"}`}
      >
        <div className="flex shrink-0 items-center gap-0.5">
          <Button
            variant="ghost"
            size="icon"
            className="size-8 pointer-coarse:size-9"
            aria-label="Go back"
            title="Go back"
            onClick={() => {
              onClose();
              window.history.back();
            }}
          >
            <Icon icon={ArrowLeft02Icon} />
          </Button>
          <Button
            variant="ghost"
            size="icon"
            className="size-8 pointer-coarse:size-9"
            aria-label="Go forward"
            title="Go forward"
            onClick={() => {
              onClose();
              window.history.forward();
            }}
          >
            <Icon icon={ArrowRight02Icon} />
          </Button>
        </div>
        <CloseSidebarButton onClose={onClose} />
      </div>
    );
  }

  return (
    <div
      {...titleBarDragDeep}
      className={`flex shrink-0 items-center gap-1 px-1.5 ${TOP_ROW} ${TRAFFIC_LIGHTS_INSET} ${CAPTION_BUTTONS_INSET} ${showDivider ? "border-b border-border/60" : "border-b border-transparent"}`}
    >
      <CollapseButton onCollapse={onToggle} expanded={expanded} />
      {onToggle && (
        <div className="flex shrink-0 items-center">
          <Button
            variant="ghost"
            size="icon"
            className="size-7"
            aria-label="Go back"
            title="Go back"
            onClick={() => window.history.back()}
          >
            <Icon icon={ArrowLeft02Icon} />
          </Button>
          <Button
            variant="ghost"
            size="icon"
            className="size-7"
            aria-label="Go forward"
            title="Go forward"
            onClick={() => window.history.forward()}
          >
            <Icon icon={ArrowRight02Icon} />
          </Button>
        </div>
      )}
    </div>
  );
}

export function WorkNavigation({
  active,
  onNewChat,
  onSearch,
  onAttention,
  attentionCount = 0,
  onTasks,
  onConnections,
  requiredConnectionsCount = 0,
  onTabChange,
  onOpenRoutines,
  showNewChatShortcut = true,
}: {
  active: RailTab | "routines" | "projects" | "connections" | "attention" | "tasks";
  onNewChat: () => void;
  onSearch: () => void;
  onAttention?: () => void;
  attentionCount?: number;
  onTasks?: () => void;
  onProjects?: () => void;
  onConnections?: () => void;
  requiredConnectionsCount?: number;
  onTabChange: (tab: RailTab) => void;
  onOpenRoutines?: () => void;
  showNewChatShortcut?: boolean;
}) {
  const secondaryActive = active === "routines" || active === "skills";
  const [moreOpen, setMoreOpen] = useState(secondaryActive);
  useEffect(() => {
    if (secondaryActive) setMoreOpen(true);
  }, [secondaryActive]);

  const newChatShortcut = showNewChatShortcut ? `${modKey()}${HAS_SHELL ? "" : "+Alt"}+N` : null;
  const searchShortcut = showNewChatShortcut ? `${modKey()}+K` : null;

  const primaryItems: {
    id?: string;
    label: string;
    icon: IconData;
    open?: () => void;
    badge?: number;
    badgeLabel?: string;
    shortcut?: string | null;
    haspopup?: "dialog";
  }[] = [
    { label: "New chat", icon: PencilEdit02Icon, open: onNewChat, shortcut: newChatShortcut },
    { label: "Search", icon: Search01Icon, open: onSearch, shortcut: searchShortcut, haspopup: "dialog" },
    {
      id: "attention",
      label: "Attention",
      icon: InboxIcon,
      open: onAttention,
      badge: attentionCount > 0 ? attentionCount : undefined,
      badgeLabel: `${attentionCount} items needing attention`,
    },
    {
      id: "tasks",
      label: "Tasks",
      icon: Task01Icon,
      open: onTasks,
    },
    { id: "spaces", label: "Spaces", icon: Layers01Icon, open: () => onTabChange("spaces") },
    { id: "apps", label: "Apps", icon: DashboardSquare01Icon, open: () => onTabChange("apps") },
    {
      id: "connections",
      label: "Connections",
      icon: PlugSocketIcon,
      open: onConnections,
      badge: requiredConnectionsCount > 0 ? requiredConnectionsCount : undefined,
      badgeLabel: `${requiredConnectionsCount} required integrations not connected`,
    },
  ];
  const secondaryItems: { id: string; label: string; icon: IconData; open?: () => void }[] = [
    { id: "routines", label: "Scheduled tasks", icon: Calendar03Icon, open: onOpenRoutines },
    { id: "skills", label: "Customize", icon: PackageIcon, open: () => onTabChange("skills") },
  ];

  return (
    <nav aria-label="Guild navigation" className="shrink-0 space-y-0.5 px-2 pb-3 pt-1">
      {primaryItems.map(({ id, label, icon, open, badge, badgeLabel, shortcut, haspopup }) => (
        <Button
          key={label}
          variant="ghost"
          size="sm"
          className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
          aria-current={id && id === active ? "page" : undefined}
          aria-haspopup={haspopup}
          onClick={open}
          disabled={!open}
        >
          <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
            <Icon icon={icon} aria-hidden="true" className="size-4" />
          </span>
          <FadeText>{label}</FadeText>
          {badge !== undefined && (
            <span
              aria-label={badgeLabel}
              className="ml-auto tabular-nums text-sm font-medium text-amber-600 dark:text-amber-400"
            >
              {badge}
            </span>
          )}
          {shortcut && (
            <kbd className="invisible ml-auto whitespace-nowrap font-sans text-muted-foreground group-[&:hover]:visible group-focus-visible:visible">
              {shortcut}
            </kbd>
          )}
        </Button>
      ))}
      <div>
        <button
          type="button"
          aria-expanded={moreOpen}
          onClick={() => setMoreOpen((v) => !v)}
          className="flex h-8 w-full items-center gap-2.5 rounded-md px-2 text-left text-sm text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground pointer-coarse:h-10"
        >
          <span className="inline-flex w-4 shrink-0 items-center justify-center">
            <Icon
              icon={ArrowRight01Icon}
              aria-hidden="true"
              className={`size-3.5 shrink-0 transition-transform ${moreOpen ? "rotate-90" : ""}`}
            />
          </span>
          <span>More</span>
          {!moreOpen && (
            <FadeText className="ml-auto text-sm text-muted-foreground/65" fadeWidth={10}>
              Tasks, Customize
            </FadeText>
          )}
        </button>
        {moreOpen && (
          <div className="ml-4 mt-0.5 space-y-0.5 border-l border-foreground/[0.08] pl-2">
            {secondaryItems.map(({ id, label, icon, open }) => (
              <Button
                key={label}
                variant="ghost"
                size="sm"
                className="guild-sidebar-current group h-8 w-full justify-start gap-2.5 px-2 text-sm font-normal text-sidebar-foreground/90 hover:text-sidebar-foreground pointer-coarse:h-10"
                aria-current={id === active ? "page" : undefined}
                onClick={open}
                disabled={!open}
              >
                <span className="inline-flex w-4 shrink-0 items-center justify-center text-muted-foreground group-hover:text-sidebar-foreground">
                  <Icon icon={icon} aria-hidden="true" className="size-4" />
                </span>
                <FadeText>{label}</FadeText>
              </Button>
            ))}
          </div>
        )}
      </div>
    </nav>
  );
}

export function SidebarMenu({
  onOpenSettings,
  onSetupDevice,
  onOpenOrgSettings,
  onOpenHelp,
  email,
  displayName,
  avatarUrl,
  onSignOut,
  onAddWorkspace,
  workspaceName,
  compact = false,
}: {
  onOpenSettings: (section: string) => void;
  onSetupDevice: () => void;
  onOpenOrgSettings?: () => void;
  onOpenHelp: () => void;
  email: string;
  displayName?: string | null;
  avatarUrl?: string | null;
  onSignOut: () => void;
  onAddWorkspace?: (baseUrl?: string) => void;
  workspaceName?: string;
  compact?: boolean;
}) {
  const machines = useMachines();
  const onlineCount = (machines ?? []).filter((m) => m.connected).length;
  const userMenu = (
    <UserBadge email={email} displayName={displayName} avatarUrl={avatarUrl} compact={compact}>
      {onAddWorkspace ? (
        <>
          <ServerMenuItems onAddWorkspace={onAddWorkspace} onReload={() => window.location.reload()} />
          <DropdownMenuSeparator />
        </>
      ) : (
        workspaceName && (
          <>
            <div className="min-w-0 px-2 py-1.5">
              <div className="text-sm text-muted-foreground">Workspace</div>
              <FadeText as="div" className="text-sm font-medium" title={workspaceName}>
                {workspaceName}
              </FadeText>
            </div>
            <DropdownMenuSeparator />
          </>
        )
      )}
      <DropdownMenuItem className="text-sm" onSelect={() => onOpenSettings("account")}>
        <Icon icon={Settings01Icon} />
        Settings
      </DropdownMenuItem>
      <DropdownMenuItem className="text-sm" onSelect={() => onOpenSettings("machine")}>
        <Icon icon={LaptopPhoneSyncIcon} />
        Devices
      </DropdownMenuItem>
      {onOpenOrgSettings && (
        <DropdownMenuItem className="text-sm" onSelect={onOpenOrgSettings}>
          <Icon icon={Building03Icon} />
          Organization settings
        </DropdownMenuItem>
      )}
      <DropdownMenuItem className="text-sm" onClick={onOpenHelp}>
        Help
      </DropdownMenuItem>
      <DropdownMenuSeparator />
      <DropdownMenuItem className="text-sm text-destructive focus:text-destructive" onClick={onSignOut}>
        Sign out
      </DropdownMenuItem>
    </UserBadge>
  );

  const devicesMenu = (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          variant="ghost"
          size="icon"
          aria-label={onlineCount > 0 ? `Devices (${onlineCount} online)` : "Devices"}
          title={onlineCount > 0 ? `Devices (${onlineCount} online)` : "Devices"}
          className={`relative shrink-0 text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring ${compact ? "size-9 rounded-lg" : ""}`}
        >
          <Icon icon={LaptopPhoneSyncIcon} className={compact ? "size-4" : undefined} />
          {onlineCount > 0 && (
            <span
              aria-hidden="true"
              className="absolute right-1.5 top-1.5 size-2 rounded-full bg-emerald-500 ring-2 ring-sidebar"
            />
          )}
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent
        side={compact ? "right" : "top"}
        align="end"
        sideOffset={8}
        className="w-64 max-w-[calc(100vw-2rem)]"
      >
        <DropdownMenuLabel>Devices</DropdownMenuLabel>
        {machines && machines.length > 0 ? (
          <div data-scrollable className="max-h-56 overflow-y-auto py-0.5">
            {machines.map((m) => {
              const rootCount = m.roots?.length ?? 0;
              return (
                <DropdownMenuItem
                  key={m.machine_id}
                  onSelect={() => onOpenSettings("machine")}
                  className="flex flex-col items-start gap-0.5 py-1.5"
                >
                  <div className="flex w-full items-center gap-2">
                    <span
                      aria-hidden="true"
                      className={`size-1.5 shrink-0 rounded-full ${m.connected ? "bg-emerald-500" : "bg-muted-foreground/40"}`}
                    />
                    <FadeText className="min-w-0 flex-1 text-sm font-medium text-foreground" fadeWidth={12}>
                      {m.name}
                    </FadeText>
                    <span className="shrink-0 text-sm text-muted-foreground">
                      {m.connected ? "online" : "offline"}
                    </span>
                  </div>
                  {rootCount > 0 && (
                    <span className="pl-3.5 text-sm text-muted-foreground">
                      {rootCount} {rootCount === 1 ? "allowed folder" : "allowed folders"}
                    </span>
                  )}
                </DropdownMenuItem>
              );
            })}
          </div>
        ) : (
          <div className="px-2 py-2 text-sm text-muted-foreground">No paired devices yet.</div>
        )}
        <DropdownMenuSeparator />
        <DropdownMenuItem className="text-sm" onSelect={() => onOpenSettings("machine")}>
          <Icon icon={Settings01Icon} />
          Manage devices &amp; folders
        </DropdownMenuItem>
        <DropdownMenuItem className="text-sm" onSelect={onSetupDevice}>
          <Icon icon={Add01Icon} />
          Set up a device
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );

  if (compact) {
    return (
      <div className="flex flex-col items-center gap-1">
        {devicesMenu}
        {userMenu}
      </div>
    );
  }

  return (
    <div className="flex shrink-0 items-center gap-1 border-t border-border/60 px-2 py-2">
      <div className="min-w-0 flex-1">{userMenu}</div>
      {devicesMenu}
    </div>
  );
}
