import { cn } from "@guild/ui/lib/utils";
import { Icon } from "@guild/ui/components/icon";
import { GoogleGeminiIcon } from "@hugeicons/core-free-icons";
import antigravityIconUrl from "./harness-icons/antigravity.png";
import claudeIconUrl from "./harness-icons/claude.svg";
import codexIconUrl from "./harness-icons/codex.svg";
import piIconUrl from "./harness-icons/pi.svg";

export type HarnessKind = "agy" | "claude" | "codex" | "pi" | "gemini" | "guild";

export const HARNESS_DISPLAY_NAMES: Record<HarnessKind, string> = {
  agy: "Antigravity",
  claude: "Claude Code",
  codex: "Codex CLI",
  pi: "Pi",
  gemini: "Gemini CLI",
  guild: "Guild",
};

const HARNESS_ALIASES: Record<string, HarnessKind> = {
  agy: "agy",
  antigravity: "agy",
  claude: "claude",
  "claude-code": "claude",
  claude_code: "claude",
  codex: "codex",
  "codex-cli": "codex",
  openai: "codex",
  pi: "pi",
  "pi-agent": "pi",
  pi_agent: "pi",
  gemini: "gemini",
  "gemini-cli": "gemini",
  guild: "guild",
};

export function normalizeHarness(harness: string): HarnessKind {
  const key = harness.trim().toLowerCase();
  return HARNESS_ALIASES[key] ?? "guild";
}

export function formatHarnessName(harness: string): string {
  const trimmed = harness.trim();
  if (!trimmed) return HARNESS_DISPLAY_NAMES.guild;

  const matched = HARNESS_ALIASES[trimmed.toLowerCase()];
  if (matched) return HARNESS_DISPLAY_NAMES[matched];

  return trimmed
    .split(/[-_\s]+/)
    .filter(Boolean)
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(" ");
}

export interface HarnessIconProps {
  harness: string;
  className?: string;
  title?: string;
}

export function HarnessIcon({ harness, className, title }: HarnessIconProps) {
  const kind = normalizeHarness(harness);

  if (kind === "agy") {
    return (
      <img
        src={antigravityIconUrl}
        alt={title || ""}
        title={title}
        aria-hidden={!title}
        data-harness-icon={kind}
        className={cn("size-3.5 shrink-0 object-contain", className)}
      />
    );
  }

  if (kind === "claude") {
    return (
      <img
        src={claudeIconUrl}
        alt={title || ""}
        title={title}
        aria-hidden={!title}
        data-harness-icon={kind}
        className={cn("size-3.5 shrink-0 object-contain", className)}
      />
    );
  }

  if (kind === "codex") {
    return (
      <img
        src={codexIconUrl}
        alt={title || ""}
        title={title}
        aria-hidden={!title}
        data-harness-icon={kind}
        className={cn("size-3.5 shrink-0 object-contain dark:invert", className)}
      />
    );
  }

  if (kind === "gemini") {
    return (
      <span
        data-harness-icon={kind}
        title={title}
        aria-label={title || undefined}
        aria-hidden={!title}
        className={cn("inline-flex size-3.5 shrink-0 items-center justify-center", className)}
      >
        <Icon icon={GoogleGeminiIcon} className="size-full" aria-hidden="true" />
      </span>
    );
  }

  if (kind === "pi") {
    return (
      <img
        src={piIconUrl}
        alt={title || ""}
        title={title}
        aria-hidden={!title}
        data-harness-icon={kind}
        className={cn("size-3.5 shrink-0 object-contain dark:invert", className)}
      />
    );
  }

  return (
    <img
      src="/brand/guild-icon-square.svg"
      alt={title || ""}
      title={title}
      aria-hidden={!title}
      data-harness-icon={kind}
      className={cn("size-3.5 shrink-0 rounded-[3px] object-contain", className)}
    />
  );
}
