import { Cancel01Icon, PanelLeftIcon, SidebarLeftIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { DesktopTooltip } from "../../components/desktop-tooltip";

/** Row title that fades out at the right edge when it overflows (instead
 * of an ellipsis); also used by the composer's project chip in WebChat. */
export function FadeTitle({ text, fadeWidth = 22 }: { text: string; fadeWidth?: number }) {
  return (
    <FadeText className="block flex-1" fadeWidth={fadeWidth}>
      {text}
    </FadeText>
  );
}

/** Collapse button shared by every sidebar header (desktop only): the chat,
 *  project, settings, apps and integrations lists all offer it. The tooltip
 *  carries the toggle hotkey like the rail's tooltips do. */
export function CollapseButton({ onCollapse, expanded }: { onCollapse?: () => void; expanded?: boolean }) {
  return onCollapse ? (
    <DesktopTooltip label="Toggle sidebar" hotkey="mod+B">
      <Button
        variant="ghost"
        size="icon"
        className="size-9 text-foreground pointer-coarse:size-10"
        onClick={onCollapse}
        aria-label="Toggle sidebar"
        aria-expanded={expanded}
        aria-controls={expanded === undefined ? undefined : "work-sidebar"}
      >
        {expanded === false ? <Icon icon={SidebarLeftIcon} /> : <Icon icon={PanelLeftIcon} />}
      </Button>
    </DesktopTooltip>
  ) : null;
}

/** Drawer close for the mobile sidebar sheet: the built-in SheetContent
 *  corner close is suppressed there (it would sit on top of the header's
 *  new-thread button), so the header carries its own labeled X. */
export function CloseSidebarButton({ onClose }: { onClose: () => void }) {
  return (
    <Button
      variant="ghost"
      size="icon"
      className="size-9 text-muted-foreground pointer-coarse:size-10"
      onClick={onClose}
      aria-label="Close sidebar"
    >
      <Icon icon={Cancel01Icon} />
    </Button>
  );
}
