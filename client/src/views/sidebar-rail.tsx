import {
  Stack,
  Buildings,
  CalendarDot,
  ArrowLeft,
  ArrowRight,
  Devices,
  Folder,
  MagnifyingGlass,
  NotePencil,
  Gear,
  Plus,
  SquaresFour,
  Package,
  Plug,
} from "@phosphor-icons/react";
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
  return (
    <div
      {...titleBarDragDeep}
      className={`flex shrink-0 items-center gap-1 px-1.5 ${TOP_ROW} ${TRAFFIC_LIGHTS_INSET} ${!onClose ? CAPTION_BUTTONS_INSET : ""} ${showDivider ? "border-b border-border/60" : "border-b border-transparent"}`}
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
            <ArrowLeft />
          </Button>
          <Button
            variant="ghost"
            size="icon"
            className="size-7"
            aria-label="Go forward"
            title="Go forward"
            onClick={() => window.history.forward()}
          >
            <ArrowRight />
          </Button>
        </div>
      )}
      {onClose && <CloseSidebarButton onClose={onClose} />}
    </div>
  );
}

export function WorkNavigation({
  active,
  onNewChat,
  onSearch,
  onProjects,
  onConnections,
  requiredConnectionsCount = 0,
  onTabChange,
  onOpenRoutines,
  showNewChatShortcut = true,
}: {
  active: RailTab | "routines" | "projects" | "connections";
  onNewChat: () => void;
  onSearch: () => void;
  onProjects: () => void;
  onConnections?: () => void;
  requiredConnectionsCount?: number;
  onTabChange: (tab: RailTab) => void;
  onOpenRoutines?: () => void;
  showNewChatShortcut?: boolean;
}) {
  const newChatShortcut = showNewChatShortcut ? `${modKey()}${HAS_SHELL ? "" : "+Alt"}+N` : null;
  const searchShortcut = showNewChatShortcut ? `${modKey()}+K` : null;
  const items = [
    { label: "New", icon: NotePencil, open: onNewChat, shortcut: newChatShortcut },
    { label: "Search", icon: MagnifyingGlass, open: onSearch, shortcut: searchShortcut },
    { id: "projects", label: "Projects", icon: Folder, open: onProjects },
    { id: "spaces", label: "Spaces", icon: Stack, open: () => onTabChange("spaces") },
    { id: "apps", label: "Apps", icon: SquaresFour, open: () => onTabChange("apps") },
    {
      id: "connections",
      label: "Connections",
      icon: Plug,
      open: onConnections,
      badge: requiredConnectionsCount > 0 ? requiredConnectionsCount : undefined,
    },
    { id: "routines", label: "Scheduled tasks", icon: CalendarDot, open: onOpenRoutines },
    { id: "skills", label: "Customize", icon: Package, open: () => onTabChange("skills") },
  ];
  return (
    <nav aria-label="Guild navigation" className="shrink-0 space-y-0.5 pl-1.5 pr-0.5 pb-4 pt-1">
      {items.map(({ id, label, icon: Icon, open, badge, shortcut }) => (
        <Button
          key={label}
          variant="ghost"
          size="sm"
          className="guild-sidebar-current group h-8 w-full justify-start px-2 text-sm font-normal pointer-coarse:h-10"
          aria-current={id === active ? "page" : undefined}
          aria-haspopup={label === "Search" ? "dialog" : undefined}
          onClick={open}
          disabled={!open}
        >
          <Icon aria-hidden="true" />
          <FadeText>{label}</FadeText>
          {badge !== undefined && (
            <span
              aria-label={`${badge} required integrations not connected`}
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
}) {
  const machines = useMachines();
  const onlineCount = (machines ?? []).filter((m) => m.connected).length;
  return (
    <div className="flex shrink-0 items-center gap-1 border-t border-border/60 px-1.5 py-2">
      <div className="min-w-0 flex-1">
        <UserBadge email={email} displayName={displayName} avatarUrl={avatarUrl}>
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
            <Gear />
            Settings
          </DropdownMenuItem>
          <DropdownMenuItem className="text-sm" onSelect={() => onOpenSettings("machine")}>
            <Devices />
            Devices
          </DropdownMenuItem>
          {onOpenOrgSettings && (
            <DropdownMenuItem className="text-sm" onSelect={onOpenOrgSettings}>
              <Buildings />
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
      </div>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            variant="ghost"
            size="icon"
            aria-label={onlineCount > 0 ? `Devices (${onlineCount} online)` : "Devices"}
            title={onlineCount > 0 ? `Devices (${onlineCount} online)` : "Devices"}
            className="relative shrink-0 text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring"
          >
            <Devices />
            {onlineCount > 0 && (
              <span
                aria-hidden="true"
                className="absolute right-1.5 top-1.5 size-2 rounded-full bg-emerald-500 ring-2 ring-sidebar"
              />
            )}
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent side="top" align="end" sideOffset={8} className="w-64 max-w-[calc(100vw-2rem)]">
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
                      <span className="shrink-0 text-xs text-muted-foreground">
                        {m.connected ? "online" : "offline"}
                      </span>
                    </div>
                    {rootCount > 0 && (
                      <span className="pl-3.5 text-xs text-muted-foreground">
                        {rootCount} {rootCount === 1 ? "allowed folder" : "allowed folders"}
                      </span>
                    )}
                  </DropdownMenuItem>
                );
              })}
            </div>
          ) : (
            <div className="px-2 py-2 text-xs text-muted-foreground">No paired devices yet.</div>
          )}
          <DropdownMenuSeparator />
          <DropdownMenuItem className="text-sm" onSelect={() => onOpenSettings("machine")}>
            <Gear />
            Manage devices &amp; folders
          </DropdownMenuItem>
          <DropdownMenuItem className="text-sm" onSelect={onSetupDevice}>
            <Plus />
            Set up a device
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
}
