import { useContextUsage } from "../lib/context-usage-store";
import { DesktopTooltip } from "./desktop-tooltip";

const count = new Intl.NumberFormat("en", { notation: "compact", maximumFractionDigits: 1 });

/** The composer's context meter. Displays strictly from the active Session
 *  Harness occupancy report (`tokens` and `context_limit > 0`) pushed over
 *  the member socket. Hidden whenever either value is missing or invalidated
 *  (including after compaction or Session replacement until a fresh report). */
export function ContextRing({ chatId }: { chatId: string | null }) {
  const pushed = useContextUsage(chatId);
  const tokens = pushed?.tokens ?? null;
  const limit = pushed?.context_limit ?? null;
  if (tokens === null || limit === null || limit <= 0) return null;

  const percent = Math.round((tokens / limit) * 100);
  const fill = Math.max(0, Math.min(100, percent));
  const label = `Context: ~${count.format(tokens)} / ${count.format(limit)} tokens (${percent}%)`;
  const color = percent >= 95 ? "text-destructive" : percent >= 80 ? "text-amber-500" : "text-muted-foreground";

  return (
    <DesktopTooltip label={label} side="top">
      <span
        role="img"
        aria-label={label}
        tabIndex={0}
        data-context-ring
        className={`flex size-8 shrink-0 items-center justify-center rounded-full outline-none focus-visible:ring-2 focus-visible:ring-ring pointer-coarse:size-10 ${color}`}
      >
        <svg width="20" height="20" viewBox="0 0 20 20" fill="none" aria-hidden="true">
          <circle cx="10" cy="10" r="7.5" stroke="currentColor" strokeWidth="2" opacity="0.25" />
          <circle
            cx="10"
            cy="10"
            r="7.5"
            stroke="currentColor"
            strokeWidth="2"
            pathLength="100"
            strokeDasharray={`${fill} 100`}
            strokeLinecap={fill > 0 ? "round" : "butt"}
            transform="rotate(-90 10 10)"
          />
        </svg>
      </span>
    </DesktopTooltip>
  );
}
