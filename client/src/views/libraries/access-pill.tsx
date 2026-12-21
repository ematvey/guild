// Shared subtle access-state pill for Libraries ("Private", "Everyone in org",
// "2 teams", "Shared"). Strictly uses Guild semantic tokens and theme type scale.

import { FadeText } from "@guild/ui/components/fade-text";
import { Globe, Lock, Users } from "lucide-react";
import type { LibrarySummary } from "../../lib/api/libraries";

export function resolveAccessSummary(lib: Pick<LibrarySummary, "access_summary" | "visibility">): string {
  const summary = lib.access_summary?.trim();
  if (summary) return summary;
  return lib.visibility === "org" ? "Everyone in org" : "Private";
}

export function accessKindForLabel(label: string): "org" | "private" | "shared" {
  const lower = label.trim().toLowerCase();
  if (lower.includes("everyone") || lower === "org" || lower === "organization") return "org";
  if (lower === "private" || lower === "") return "private";
  return "shared";
}

export function AccessIcon({ label, className = "size-3" }: { label: string; className?: string }) {
  const kind = accessKindForLabel(label);
  if (kind === "org") return <Globe className={`${className} shrink-0`} aria-hidden="true" />;
  if (kind === "shared") return <Users className={`${className} shrink-0`} aria-hidden="true" />;
  return <Lock className={`${className} shrink-0`} aria-hidden="true" />;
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
  const base =
    "inline-flex max-w-full items-center gap-1 rounded-full border border-border/80 bg-muted/40 px-2 py-0.5 text-2xs font-medium text-muted-foreground";
  if (onClick) {
    return (
      <button
        type="button"
        onClick={onClick}
        title={title ?? `Sharing: ${label}`}
        className={`${base} cursor-pointer transition-colors hover:border-foreground/25 hover:bg-accent hover:text-foreground ${className}`}
      >
        <AccessIcon label={label} className="size-3" />
        <FadeText fadeWidth={12}>{label}</FadeText>
      </button>
    );
  }
  return (
    <span title={title ?? label} className={`${base} ${className}`}>
      <AccessIcon label={label} className="size-3" />
      <FadeText fadeWidth={12}>{label}</FadeText>
    </span>
  );
}
