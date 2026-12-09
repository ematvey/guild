import { useSyncExternalStore } from "react";
import { useContextUsage } from "../lib/context-usage-store";
import { modelsSnapshot, subscribeModels } from "../lib/models-store";
import { DesktopTooltip } from "./desktop-tooltip";

const count = new Intl.NumberFormat("en", { notation: "compact", maximumFractionDigits: 1 });

/** The composer's context meter. The chat's usage arrives over the member
 *  socket (its sync bracket, then every turn end and compaction); the
 *  denominator is the measured model's context window from the pushed
 *  historical model catalog. */
export function ContextRing({ chatId }: { chatId: string | null }) {
  const pushed = useContextUsage(chatId);
  const models = useSyncExternalStore(subscribeModels, modelsSnapshot, modelsSnapshot);
  const max = models?.find((m) => m.id === pushed?.usage_model)?.context_window ?? null;
  const tokens = pushed?.tokens;
  if (tokens == null) return null;
  const percent = max && max > 0 ? Math.round((tokens / max) * 100) : null;
  const fill = percent === null ? 0 : Math.max(0, Math.min(100, percent));
  const label = percent === null
    ? `Historical context: ~${count.format(tokens)} tokens`
    : `Historical context: ~${count.format(tokens)} / ${count.format(max!)} tokens (${percent}%)`;
  const color =
    percent !== null && percent >= 95
      ? "text-destructive"
      : percent !== null && percent >= 80
        ? "text-amber-500"
        : "text-muted-foreground";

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
          {percent !== null && (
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
          )}
        </svg>
      </span>
    </DesktopTooltip>
  );
}
