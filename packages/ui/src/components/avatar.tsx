// Member/owner avatar with deterministic initials fallback, plus compact UserIdentity helper.

import { useState } from "react";

import { cn } from "../lib/utils";
import { FadeText } from "./fade-text";

const INITIALS_PALETTE = [
  "bg-blue-500/15 text-blue-700 dark:text-blue-300 border-blue-500/20",
  "bg-emerald-500/15 text-emerald-700 dark:text-emerald-300 border-emerald-500/20",
  "bg-violet-500/15 text-violet-700 dark:text-violet-300 border-violet-500/20",
  "bg-amber-500/15 text-amber-700 dark:text-amber-300 border-amber-500/20",
  "bg-rose-500/15 text-rose-700 dark:text-rose-300 border-rose-500/20",
  "bg-cyan-500/15 text-cyan-700 dark:text-cyan-300 border-cyan-500/20",
  "bg-indigo-500/15 text-indigo-700 dark:text-indigo-300 border-indigo-500/20",
  "bg-teal-500/15 text-teal-700 dark:text-teal-300 border-teal-500/20",
] as const;

export function getInitials(name?: string | null, email?: string | null): string {
  const cleanName = (name ?? "").trim();
  if (cleanName) {
    const parts = cleanName.split(/\s+/).filter(Boolean);
    if (parts.length >= 2) {
      return `${parts[0][0]}${parts[parts.length - 1][0]}`.toUpperCase();
    }
    return cleanName.slice(0, 2).toUpperCase();
  }
  const cleanEmail = (email ?? "").trim();
  if (cleanEmail) {
    const local = cleanEmail.split("@")[0] ?? cleanEmail;
    const parts = local.split(/[._-]+/).filter(Boolean);
    if (parts.length >= 2) {
      return `${parts[0][0]}${parts[1][0]}`.toUpperCase();
    }
    return local.slice(0, 2).toUpperCase();
  }
  return "?";
}

function paletteIndex(seed: string): number {
  let hash = 0;
  for (let i = 0; i < seed.length; i++) {
    hash = (hash * 31 + seed.charCodeAt(i)) | 0;
  }
  return Math.abs(hash) % INITIALS_PALETTE.length;
}

export function Avatar({
  src,
  name,
  email,
  alt = "",
  className,
}: {
  src?: string | null;
  name?: string | null;
  email?: string | null;
  alt?: string;
  className?: string;
}) {
  const url = src?.trim();
  const [failedUrl, setFailedUrl] = useState<string>();
  if (url && failedUrl !== url) {
    return (
      <img
        key={url}
        src={url}
        alt={alt}
        referrerPolicy="no-referrer"
        onError={() => setFailedUrl(url)}
        className={cn("shrink-0 rounded-full object-cover", className)}
      />
    );
  }
  const seed = (name ?? "").trim() || (email ?? "").trim();
  if (!seed) return null;
  const initials = getInitials(name, email);
  const tone = INITIALS_PALETTE[paletteIndex(seed.toLowerCase())];
  return (
    <span
      aria-hidden={alt === "" ? true : undefined}
      title={alt || seed}
      className={cn(
        "inline-flex shrink-0 select-none items-center justify-center rounded-full border font-medium leading-none tracking-tight",
        tone,
        className ?? "size-6 text-[10px]",
      )}
    >
      {initials}
    </span>
  );
}

const AVATAR_SIZE_CLASS = {
  xs: "size-5 text-[9px]",
  sm: "size-6 text-[10px]",
  md: "size-8 text-sm",
  lg: "size-11 text-sm",
} as const;

export function UserIdentity({
  name,
  email,
  avatarUrl,
  size = "sm",
  showEmail = true,
  inline = false,
  className,
}: {
  name?: string | null;
  email?: string | null;
  avatarUrl?: string | null;
  size?: keyof typeof AVATAR_SIZE_CLASS;
  showEmail?: boolean;
  inline?: boolean;
  className?: string;
}) {
  const cleanName = (name ?? "").trim();
  const cleanEmail = (email ?? "").trim();
  const primary = cleanName || cleanEmail || "Unknown user";
  const secondary =
    showEmail && cleanName && cleanEmail && cleanName.toLowerCase() !== cleanEmail.toLowerCase() ? cleanEmail : "";

  if (inline) {
    return (
      <span className={cn("inline-flex min-w-0 items-center gap-2", className)}>
        <Avatar src={avatarUrl} name={cleanName} email={cleanEmail} className={AVATAR_SIZE_CLASS[size]} />
        <FadeText className="font-medium text-foreground">{primary}</FadeText>
        {secondary && <FadeText className="text-sm text-muted-foreground">{secondary}</FadeText>}
      </span>
    );
  }

  return (
    <div className={cn("flex min-w-0 items-center gap-2.5", className)}>
      <Avatar src={avatarUrl} name={cleanName} email={cleanEmail} className={AVATAR_SIZE_CLASS[size]} />
      <div className="min-w-0">
        <FadeText as="p" className="font-medium text-foreground leading-tight">
          {primary}
        </FadeText>
        {secondary && (
          <FadeText as="p" className="text-sm text-muted-foreground leading-tight mt-0.5">
            {secondary}
          </FadeText>
        )}
      </div>
    </div>
  );
}
