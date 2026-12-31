import type { ReactNode } from "react";
import {
  HashtagIcon,
  InboxIcon,
  Layers01Icon,
  Message01Icon,
  PanelLeftIcon,
  PlugSocketIcon,
  Robot01Icon,
  Search01Icon,
  SidebarLeftIcon,
  Task01Icon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import { useIsMobile } from "@guild/ui/hooks/use-mobile";
import { TooltipContent, TooltipProvider, TooltipRoot, TooltipTrigger } from "@guild/ui/components/tooltip";
import { modKey } from "../../components/hotkey-hint";
import { OVERLAY_TITLE_BAR, TOP_ROW, titleBarDrag, titleBarDragDeep } from "../../lib/titlebar";

export type SidebarSectionMode = "chats" | "channels" | "work" | "agents" | "knowledge" | "inbox";

export const WORKSPACE_RAIL_WIDTH = 52;

/** True when running inside the Tauri or Electron desktop shell where
 *  Cmd/Ctrl+1..6 belong to the app instead of browser tab switching. */
export function isDesktopShell(): boolean {
  return (
    typeof window !== "undefined" &&
    ("__TAURI_INTERNALS__" in window || "electron" in window)
  );
}

/** Modifier prefix for numbered rail shortcuts: `mod` on desktop, `Alt` on web. */
export function railShortcutModifier(): "mod" | "Alt" {
  return isDesktopShell() ? "mod" : "Alt";
}

function formatKeyPart(part: string): string {
  if (part === "mod") return modKey();
  if (part === "Alt") return modKey() === "⌘" ? "⌥" : "Alt";
  return part;
}

interface RailModeItem {
  id: Exclude<SidebarSectionMode, "inbox">;
  label: string;
  description: string;
  digit: string;
  icon: IconData;
}

export const RAIL_MODES: readonly RailModeItem[] = [
  { id: "chats", label: "Chats", description: "Direct threads & routines", digit: "1", icon: Message01Icon },
  { id: "channels", label: "Channels", description: "Team rooms", digit: "2", icon: HashtagIcon },
  { id: "work", label: "Work", description: "Boards & tasks", digit: "3", icon: Task01Icon },
  { id: "agents", label: "Agents", description: "Profiles, graph & runtime", digit: "4", icon: Robot01Icon },
  { id: "knowledge", label: "Knowledge", description: "Spaces, apps & skills", digit: "5", icon: Layers01Icon },
];

function RailTooltip({
  label,
  description,
  hint,
  hotkey,
  children,
}: {
  label: string;
  description?: string;
  hint?: string;
  hotkey?: string;
  children: ReactNode;
}) {
  const isMobile = useIsMobile();
  if (isMobile) return <>{children}</>;
  const parts = hotkey ? hotkey.split("+") : null;
  return (
    <TooltipRoot>
      <TooltipTrigger asChild>{children}</TooltipTrigger>
      <TooltipContent
        side="right"
        sideOffset={10}
        className="z-50 flex flex-col gap-0.5 rounded-xl border border-foreground/[0.12] bg-popover/78 px-3 py-2 text-popover-foreground shadow-[0_12px_36px_rgba(0,0,0,0.22)] backdrop-blur-xl backdrop-saturate-150 dark:border-white/[0.14] dark:bg-neutral-900/75 dark:text-neutral-100 dark:shadow-[0_12px_36px_rgba(0,0,0,0.5)]"
      >
        <div className="flex items-center gap-2.5">
          <span className="text-xs font-semibold tracking-tight">{label}</span>
          {hint && <span className="text-2xs font-medium text-muted-foreground">{hint}</span>}
          {parts && (
            <span className="ml-auto inline-flex items-center gap-0.5 pl-1">
              {parts.map((part) => (
                <kbd
                  key={part}
                  className="inline-flex min-w-[18px] items-center justify-center rounded-md bg-foreground/[0.08] px-1 py-0.5 font-sans text-2xs font-medium leading-none text-foreground/80 dark:bg-white/[0.12] dark:text-neutral-200"
                >
                  {formatKeyPart(part)}
                </kbd>
              ))}
            </span>
          )}
        </div>
        {description && <span className="text-2xs text-muted-foreground">{description}</span>}
      </TooltipContent>
    </TooltipRoot>
  );
}

export interface WorkspaceRailProps {
  activeMode: SidebarSectionMode;
  onSelectMode: (mode: SidebarSectionMode) => void;
  onToggleSidebar?: () => void;
  sidebarExpanded?: boolean;
  hasUnreadChannels?: boolean;
  needsReviewCount?: number;
  agentsCount?: number;
  attentionActive?: boolean;
  attentionCount?: number;
  onOpenAttention: () => void;
  onOpenSearch: () => void;
  connectionsActive?: boolean;
  requiredConnectionsCount?: number;
  onOpenConnections: () => void;
  footer?: ReactNode;
}

export function WorkspaceRail({
  activeMode,
  onSelectMode,
  onToggleSidebar,
  sidebarExpanded = true,
  hasUnreadChannels = false,
  needsReviewCount = 0,
  agentsCount = 0,
  attentionActive = false,
  attentionCount = 0,
  onOpenAttention,
  onOpenSearch,
  connectionsActive = false,
  requiredConnectionsCount = 0,
  onOpenConnections,
  footer,
}: WorkspaceRailProps) {
  const railMod = railShortcutModifier();
  const modeButtonClass = (active: boolean) =>
    `relative inline-flex size-9 shrink-0 items-center justify-center rounded-lg outline-none transition-colors focus-visible:bg-sidebar-accent/70 ${
      active
        ? "bg-sidebar-accent text-sidebar-foreground"
        : "text-muted-foreground hover:bg-sidebar-accent/70 hover:text-sidebar-foreground"
    }`;

  const sidebarToggleButton = onToggleSidebar ? (
    <RailTooltip label={sidebarExpanded ? "Hide sidebar" : "Show sidebar"} hotkey="mod+B">
      <button
        type="button"
        aria-label="Toggle sidebar"
        aria-expanded={sidebarExpanded}
        aria-controls="work-sidebar"
        onClick={onToggleSidebar}
        className={modeButtonClass(false)}
      >
        <Icon
          icon={sidebarExpanded ? PanelLeftIcon : SidebarLeftIcon}
          className="size-4"
          aria-hidden="true"
        />
      </button>
    </RailTooltip>
  ) : null;

  return (
    <TooltipProvider delayDuration={60} skipDelayDuration={0}>
      <nav
        aria-label="Workspace sections"
        {...titleBarDrag}
        className="flex w-[52px] shrink-0 flex-col items-center border-r border-border/70 bg-sidebar pb-2 text-sidebar-foreground"
      >
        {OVERLAY_TITLE_BAR ? (
          <div
            aria-hidden="true"
            {...titleBarDragDeep}
            className={`w-full shrink-0 border-b border-border/40 ${TOP_ROW}`}
          />
        ) : (
          sidebarToggleButton && (
            <div
              {...titleBarDragDeep}
              className={`flex w-full shrink-0 items-center justify-center border-b border-border/40 ${TOP_ROW}`}
            >
              {sidebarToggleButton}
            </div>
          )
        )}

        <div className="flex w-full flex-1 flex-col items-center gap-1 pt-2">
          {OVERLAY_TITLE_BAR && sidebarToggleButton}
          {RAIL_MODES.map((item) => {
            const isActive = !attentionActive && !connectionsActive && activeMode === item.id;
            const showChannelDot = item.id === "channels" && hasUnreadChannels;
            const showWorkDot = item.id === "work" && needsReviewCount > 0;
            const hint =
              item.id === "channels" && hasUnreadChannels
                ? "Unread"
                : item.id === "work" && needsReviewCount > 0
                  ? `${needsReviewCount} in review`
                  : item.id === "agents" && agentsCount > 0
                    ? `${agentsCount}`
                    : undefined;

            return (
              <RailTooltip
                key={item.id}
                label={item.label}
                description={item.description}
                hint={hint}
                hotkey={`${railMod}+${item.digit}`}
              >
                <button
                  type="button"
                  aria-label={item.label}
                  aria-pressed={isActive}
                  onClick={() => onSelectMode(item.id)}
                  className={modeButtonClass(isActive)}
                >
                  <Icon icon={item.icon} className="size-4" aria-hidden="true" />
                  {showChannelDot && (
                    <span
                      aria-hidden="true"
                      className="pointer-events-none absolute right-1.5 top-1.5 size-1.5 rounded-full bg-blue-500"
                    />
                  )}
                  {showWorkDot && (
                    <span
                      aria-hidden="true"
                      className="pointer-events-none absolute right-1.5 top-1.5 size-1.5 rounded-full bg-violet-500"
                    />
                  )}
                </button>
              </RailTooltip>
            );
          })}

          <div aria-hidden="true" className="my-1 h-px w-5 shrink-0 bg-border/70" />

          <RailTooltip
            label="Inbox"
            description="Mentions, approvals & alerts"
            hint={attentionCount > 0 ? `${attentionCount} pending` : undefined}
            hotkey={`${railMod}+6`}
          >
            <button
              type="button"
              aria-label={attentionCount > 0 ? `Inbox (${attentionCount})` : "Inbox"}
              aria-current={attentionActive ? "page" : undefined}
              onClick={onOpenAttention}
              className={modeButtonClass(attentionActive)}
            >
              <Icon icon={InboxIcon} className="size-4" aria-hidden="true" />
              {attentionCount > 0 && (
                <span
                  aria-hidden="true"
                  className="pointer-events-none absolute right-1.5 top-1.5 size-1.5 rounded-full bg-amber-500"
                />
              )}
            </button>
          </RailTooltip>

          <div className="flex-1" />

          <RailTooltip label="Search" description="Jump to chats, channels & tasks" hotkey="mod+K">
            <button
              type="button"
              aria-label="Search"
              aria-haspopup="dialog"
              onClick={onOpenSearch}
              className={modeButtonClass(false)}
            >
              <Icon icon={Search01Icon} className="size-4" aria-hidden="true" />
            </button>
          </RailTooltip>

          <RailTooltip
            label="Connections"
            description="Connected apps & tools"
            hint={requiredConnectionsCount > 0 ? `${requiredConnectionsCount} required` : undefined}
          >
            <button
              type="button"
              aria-label={
                requiredConnectionsCount > 0 ? `Connections (${requiredConnectionsCount} required)` : "Connections"
              }
              aria-current={connectionsActive ? "page" : undefined}
              onClick={onOpenConnections}
              className={modeButtonClass(connectionsActive)}
            >
              <Icon icon={PlugSocketIcon} className="size-4" aria-hidden="true" />
              {requiredConnectionsCount > 0 && (
                <span
                  aria-hidden="true"
                  className="pointer-events-none absolute right-1.5 top-1.5 size-1.5 rounded-full bg-amber-500"
                />
              )}
            </button>
          </RailTooltip>

          {footer && (
            <>
              <div aria-hidden="true" className="my-1 h-px w-5 shrink-0 bg-border/70" />
              <div className="flex flex-col items-center gap-1">{footer}</div>
            </>
          )}
        </div>
      </nav>
    </TooltipProvider>
  );
}
