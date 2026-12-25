// Shared subtle access-state pill for Spaces ("Private", "Everyone in org",
// "2 teams", "Shared"). Strictly uses Guild semantic tokens and theme type scale.

import { FadeText } from "@guild/ui/components/fade-text";
import { Globe02Icon, SquareLock02Icon, UserMultiple02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import type { SpaceSummary } from "../../lib/api/spaces";

export function resolveAccessSummary(space: Pick<SpaceSummary, "access_summary" | "visibility">): string {
  const summary = space.access_summary?.trim();
  if (summary) return summary;
  return space.visibility === "org" ? "Everyone in org" : "Private";
}

export function accessKindForLabel(label: string): "org" | "private" | "shared" {
  const lower = label.trim().toLowerCase();
  if (lower.includes("everyone") || lower === "org" || lower === "organization") return "org";
  if (lower === "private" || lower === "") return "private";
  return "shared";
}

export function AccessIcon({ label, className = "size-3" }: { label: string; className?: string }) {
  const kind = accessKindForLabel(label);
  if (kind === "org") return <Icon icon={Globe02Icon} className={`${className} shrink-0`} aria-hidden="true" />;
  if (kind === "shared")
    return <Icon icon={UserMultiple02Icon} className={`${className} shrink-0`} aria-hidden="true" />;
  return <Icon icon={SquareLock02Icon} className={`${className} shrink-0`} aria-hidden="true" />;
}

export function AccessSummaryPill({
  label,
  onClick,
  title,
  className = "",
}: {
  label: string;
  onClick?: () => void;
  title?: string;
  className?: string;
}) {
  const base = "inline-flex max-w-full items-center gap-1.5 text-sm text-muted-foreground";
  if (onClick) {
    return (
      <button
        type="button"
        onClick={onClick}
        title={title ?? `Sharing: ${label}`}
        className={`${base} cursor-pointer rounded px-1 py-0.5 transition-colors hover:bg-accent hover:text-foreground ${className}`}
      >
        <AccessIcon label={label} className="size-3.5" />
        <FadeText fadeWidth={12}>{label}</FadeText>
      </button>
    );
  }
  return (
    <span title={title ?? label} className={`${base} ${className}`}>
      <AccessIcon label={label} className="size-3.5" />
      <FadeText fadeWidth={12}>{label}</FadeText>
    </span>
  );
}
