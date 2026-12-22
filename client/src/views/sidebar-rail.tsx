import {
  Layers,
  Building2,
  CalendarClock,
  ArrowLeft,
  ArrowRight,
  MonitorSmartphone,
  Folder,
  Search,
  SquarePen,
  Settings,
  LayoutGrid,
  Package,
  Plug,
} from "lucide-react";
import { DropdownMenuItem, DropdownMenuSeparator } from "@guild/ui/components/dropdown-menu";
import { Button } from "@guild/ui/components/button";
import { modKey } from "../components/hotkey-hint";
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
    { label: "New", icon: SquarePen, open: onNewChat, shortcut: newChatShortcut },
    { label: "Search", icon: Search, open: onSearch, shortcut: searchShortcut },
    { id: "projects", label: "Projects", icon: Folder, open: onProjects },
    { id: "spaces", label: "Spaces", icon: Layers, open: () => onTabChange("spaces") },
    { id: "apps", label: "Apps", icon: LayoutGrid, open: () => onTabChange("apps") },
    {
      id: "connections",
      label: "Connections",
      icon: Plug,
      open: onConnections,
      badge: requiredConnectionsCount > 0 ? requiredConnectionsCount : undefined,
    },
    { id: "routines", label: "Scheduled tasks", icon: CalendarClock, open: onOpenRoutines },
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
              className="ml-auto inline-flex min-w-5 items-center justify-center rounded-full bg-amber-500 px-1.5 py-0.5 text-sm font-semibold leading-none text-amber-950"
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
            <Settings />
            Settings
          </DropdownMenuItem>
          <DropdownMenuItem className="text-sm" onSelect={() => onOpenSettings("machine")}>
            <MonitorSmartphone />
            Devices
          </DropdownMenuItem>
          {onOpenOrgSettings && (
            <DropdownMenuItem className="text-sm" onSelect={onOpenOrgSettings}>
              <Building2 />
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
      <Button
        variant="ghost"
        size="icon"
        aria-label="Set up a device"
        title="Set up a device"
        aria-haspopup="dialog"
        className="shrink-0 text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring"
        onClick={onSetupDevice}
      >
        <MonitorSmartphone />
      </Button>
    </div>
  );
}
