// Optional photo for a member or owner. Adjacent text identifies the person.

import { useState } from "react";

import { cn } from "../lib/utils";

export function Avatar({ src, alt = "", className }: {
  src?: string | null;
  alt?: string;
  className?: string;
}) {
  const url = src?.trim();
  const [failedUrl, setFailedUrl] = useState<string>();
  if (!url || failedUrl === url) return null;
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
