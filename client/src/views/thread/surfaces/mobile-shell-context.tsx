// Shared context for mobile drawer access and macOS traffic-light clearance
// inside views that render their own 44px TOP_ROW header.
import { createContext, useContext } from "react";
import { SidebarLeftIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { OVERLAY_TITLE_BAR } from "../../../lib/titlebar";

export interface MobileShellContextValue {
  /** Opens the mobile navigation drawer when on a mobile viewport. */
  openDrawer?: () => void;
  /** True on macOS desktop when the contextual sidebar is collapsed beside
   *  the 52px WorkspaceRail, so main-pane TOP_ROW headers reserve 36px of
   *  leading clearance (52 + 36 = 88px > 84px traffic lights). */
  collapsedTrafficInset?: boolean;
}

export const MobileShellContext = createContext<MobileShellContextValue>({});

export function useMobileShell(): MobileShellContextValue {
  return useContext(MobileShellContext);
}

/** Leading header slot for views that own their 44px TOP_ROW header:
 *  - On macOS desktop when `collapsedTrafficInset` is true: renders a 36px
 *    spacer (`pl-[36px]`) so traffic lights never overlap breadcrumbs/titles.
 *  - On narrow macOS desktop (`< 768px`, when `openDrawer` is set and
 *    `OVERLAY_TITLE_BAR` is true): reserves full traffic-light clearance
 *    (`pl-[72px]`, with header `px-3` = 84px) before the drawer trigger.
 *  - On mobile when `openDrawer` is provided: renders the SidebarLeftIcon
 *    drawer trigger. */
export function MobileShellHeaderLeading({ className }: { className?: string }) {
  const { openDrawer, collapsedTrafficInset } = useMobileShell();
  if (!openDrawer && !collapsedTrafficInset) return null;
  return (
    <>
      {collapsedTrafficInset ? (
        <span aria-hidden="true" data-traffic-inset="" className="shrink-0 pl-[36px]" />
      ) : openDrawer && OVERLAY_TITLE_BAR ? (
        <span aria-hidden="true" data-traffic-inset="" className="shrink-0 pl-[72px] md:hidden" />
      ) : null}
      {openDrawer && (
        <Button
          type="button"
          variant="ghost"
          size="icon"
          onClick={openDrawer}
          aria-label="Open sidebar"
          title="Open sidebar"
          className={`-ml-1.5 size-8 shrink-0 text-muted-foreground hover:text-foreground pointer-coarse:size-9 md:hidden ${className ?? ""}`}
        >
          <Icon icon={SidebarLeftIcon} className="size-4" aria-hidden="true" />
        </Button>
      )}
    </>
  );
}
