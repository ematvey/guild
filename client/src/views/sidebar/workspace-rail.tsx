import type { ReactNode } from "react";
import {
  HashtagIcon,
  InboxIcon,
  Layers01Icon,
  Message01Icon,
  PanelLeftIcon,
  PlugSocketIcon,
  Search01Icon,
  SidebarLeftIcon,
  Task01Icon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import { DesktopTooltip } from "../../components/desktop-tooltip";
import { TITLE_BAR_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";

export type SidebarSectionMode = "chats" | "channels" | "work" | "knowledge";

export const WORKSPACE_RAIL_WIDTH = 52;

interface RailModeItem {
  id: SidebarSectionMode;
  label: string;
  icon: IconData;
}

const RAIL_MODES: readonly RailModeItem[] = [
  { id: "chats", label: "Chats", icon: Message01Icon },
  { id: "channels", label: "Channels", icon: HashtagIcon },
  { id: "work", label: "Work", icon: Task01Icon },
  { id: "knowledge", label: "Knowledge", icon: Layers01Icon },
];

export interface WorkspaceRailProps {
  activeMode: SidebarSectionMode;
  onSelectMode: (mode: SidebarSectionMode) => void;
  onToggleSidebar?: () => void;
  sidebarExpanded?: boolean;
  hasUnreadChannels?: boolean;
  needsReviewCount?: number;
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
  attentionActive = false,
  attentionCount = 0,
  onOpenAttention,
  onOpenSearch,
  connectionsActive = false,
  requiredConnectionsCount = 0,
  onOpenConnections,
  footer,
}: WorkspaceRailProps) {
  const modeButtonClass = (active: boolean) =>
    `relative inline-flex size-9 shrink-0 items-center justify-center rounded-lg outline-none transition-colors focus-visible:ring-1 focus-visible:ring-ring ${
      active
        ? "bg-sidebar-accent text-sidebar-foreground"
        : "text-muted-foreground hover:bg-sidebar-accent/70 hover:text-sidebar-foreground"
    }`;

  return (
    <nav
      aria-label="Workspace sections"
      className={`flex w-[52px] shrink-0 flex-col items-center border-r border-border/70 bg-sidebar pb-2 text-sidebar-foreground ${TITLE_BAR_INSET}`}
    >
      {onToggleSidebar && (
        <div
          {...titleBarDragDeep}
          className={`flex w-full shrink-0 items-center justify-center border-b border-border/40 ${TOP_ROW}`}
        >
          <DesktopTooltip label="Toggle sidebar" hotkey="mod+B">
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
          </DesktopTooltip>
        </div>
      )}

      <div className="flex w-full flex-1 flex-col items-center gap-1 pt-2">
      {RAIL_MODES.map((item) => {
        const isActive = !attentionActive && !connectionsActive && activeMode === item.id;
        const showChannelDot = item.id === "channels" && hasUnreadChannels;
        const showWorkDot = item.id === "work" && needsReviewCount > 0;
        return (
          <button
            key={item.id}
            type="button"
            title={item.label}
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
        );
      })}

      <div aria-hidden="true" className="my-1 h-px w-5 shrink-0 bg-border/70" />

      <button
        type="button"
        title="Attention"
        aria-label={attentionCount > 0 ? `Attention (${attentionCount})` : "Attention"}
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

      <div className="flex-1" />

      <button
        type="button"
        title="Search"
        aria-label="Search"
        aria-haspopup="dialog"
        onClick={onOpenSearch}
        className={modeButtonClass(false)}
      >
        <Icon icon={Search01Icon} className="size-4" aria-hidden="true" />
      </button>

      <button
        type="button"
        title="Connections"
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

      {footer && (
        <>
          <div aria-hidden="true" className="my-1 h-px w-5 shrink-0 bg-border/70" />
          <div className="flex flex-col items-center gap-1">{footer}</div>
        </>
      )}
      </div>
    </nav>
  );
}
