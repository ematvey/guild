// A full main-column page under the rail, with the mobile bar that opens
// the drawer (a route page has no drawer control of its own).
import type { ReactNode } from "react";
import { ArrowLeft02Icon, ArrowRight02Icon, SidebarLeftIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { CAPTION_BUTTONS_INSET, TITLE_BAR_FIXED, TRAFFIC_LIGHTS_INSET, titleBarDragDeep } from "../../../lib/titlebar";
import { FadeText } from "@guild/ui/components/fade-text";

/** Mobile: a route page has no drawer control of its own, so it gets this
 *  bar. The chat view carries the drawer button in its own header. */
export function MobileNavBar({ onOpenDrawer, title }: { onOpenDrawer: () => void; title?: string }) {
  return (
    <header
      {...titleBarDragDeep}
      className={`flex min-h-11 shrink-0 items-center gap-2 border-b border-border px-3 py-1 pt-[max(0.25rem,env(safe-area-inset-top))] text-sm ${TITLE_BAR_FIXED} ${TRAFFIC_LIGHTS_INSET} ${CAPTION_BUTTONS_INSET}`}
    >
      <div className="flex shrink-0 items-center gap-0.5">
        <Button
          variant="ghost"
          size="icon"
          className="-ml-1.5 size-9 pointer-coarse:size-10"
          onClick={onOpenDrawer}
          aria-label="Open sidebar"
          title="Open sidebar"
        >
          <Icon icon={SidebarLeftIcon} />
        </Button>
        <Button
          variant="ghost"
          size="icon"
          className="size-8 pointer-coarse:size-9"
          onClick={() => window.history.back()}
          aria-label="Go back"
          title="Go back"
        >
          <Icon icon={ArrowLeft02Icon} />
        </Button>
        <Button
          variant="ghost"
          size="icon"
          className="size-8 pointer-coarse:size-9"
          onClick={() => window.history.forward()}
          aria-label="Go forward"
          title="Go forward"
        >
          <Icon icon={ArrowRight02Icon} />
        </Button>
      </div>
      {title !== undefined && <FadeText className="min-w-0 flex-1 font-medium">{title}</FadeText>}
    </header>
  );
}

/** A route page under the optional mobile bar. Views that render their own
 *  44px TOP_ROW header pass `ownHeader` so mobile never stacks two bars. */
export function RoutePage({
  title,
  onOpenDrawer,
  ownHeader = false,
  children,
}: {
  title?: string;
  onOpenDrawer?: () => void;
  ownHeader?: boolean;
  children: ReactNode;
}) {
  return (
    <section aria-label={title} className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-background text-sm">
      {!ownHeader && onOpenDrawer && <MobileNavBar onOpenDrawer={onOpenDrawer} title={title} />}
      {children}
    </section>
  );
}
