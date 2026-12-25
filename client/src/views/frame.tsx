// The transcript's collapsible block: a clickable text row on the page with
// no chip background, and its content below once opened. Tools, reasoning,
// approvals and subagent records all use it, so a record in the thread looks
// the same whatever it carries.

import { createContext, useContext, useState } from "react";
import { ArrowDown01Icon, ArrowUp01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { FadeText } from "@guild/ui/components/fade-text";

/// Notified when the user opens or closes a frame. The transcript pane uses
/// it to stop following the bottom: a frame grows under the reader, so a pin
/// to the bottom would move the row that was just clicked.
export const FrameToggleContext = createContext<(() => void) | null>(null);

/// The row that every transcript chrome block shares: tools, reasoning,
/// subagent records, compaction, live phase, and worked-for groups. Fixed
/// 28px minimum height (`min-h-7 py-1 text-sm leading-tight`) guarantees 0px
/// shift at the middle text size; larger text sizes grow the row instead of
/// clipping it. This keeps LivePhaseRow → WorkedForBlock replacement stable.
export const FRAME_ROW_CLASS =
  "flex min-h-7 w-full items-center gap-2 py-1 text-left text-sm leading-tight outline-none transition-colors hover:text-foreground";

/// The body below an opened row: smaller, grayer, indented under the label.
export const FRAME_BODY_CLASS = "mb-2 pl-[22px] text-sm text-muted-foreground";

export function Frame({
  icon,
  title,
  badge,
  defaultOpen = false,
  forceOpen = false,
  className,
  children,
}: {
  icon?: React.ReactNode;
  /** A node, or a render function receiving `open` (to e.g. hide the
   * collapsed-row preview once the full content is shown below). */
  title: React.ReactNode | ((open: boolean) => React.ReactNode);
  badge?: React.ReactNode;
  defaultOpen?: boolean;
  /** Opens the frame when flipped to true (e.g. jumping to a matched search
   *  message folded inside a worked-for run). */
  forceOpen?: boolean;
  className?: string;
  children: React.ReactNode;
}) {
  const [open, setOpen] = useState(defaultOpen || forceOpen);
  const [forced, setForced] = useState(forceOpen);
  // Apply a flip to forceOpen during render so the opened body joins the
  // same DOM commit. A passive effect would expand only after the parent's
  // jump effect has already searched the transcript for the target element.
  if (forceOpen !== forced) {
    setForced(forceOpen);
    if (forceOpen) setOpen(true);
  }
  const onToggle = useContext(FrameToggleContext);
  const titleNode = typeof title === "function" ? title(open) : title;
  return (
    <div className={`flex w-full flex-col text-sm ${className ?? ""}`}>
      <button
        onClick={() => {
          onToggle?.();
          setOpen((o) => !o);
        }}
        className={FRAME_ROW_CLASS}
      >
        {icon}
        <FadeText className="min-w-0 flex-1 text-muted-foreground">{titleNode}</FadeText>
        {badge}
        {open ? (
          <Icon icon={ArrowUp01Icon} className="size-3 shrink-0 text-muted-foreground/60" />
        ) : (
          <Icon icon={ArrowDown01Icon} className="size-3 shrink-0 text-muted-foreground/60" />
        )}
      </button>
      {open && (
        // No card boundary: the content just continues below the row as
        // smaller, grayer text, indented under the label.
        <div className={FRAME_BODY_CLASS}>{children}</div>
      )}
    </div>
  );
}
