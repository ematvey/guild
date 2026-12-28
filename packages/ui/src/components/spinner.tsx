import type { ComponentPropsWithoutRef } from "react";

import { cn } from "../lib/utils";

/** A single-arc progress spinner: a faint full ring with one bright rotating
 *  quarter arc. A plain stroke keeps the ring crisp at small sizes. */
function Spinner({ className, ...props }: ComponentPropsWithoutRef<"svg">) {
  const labelled = props["aria-label"] !== undefined;
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 24 24"
      fill="none"
      role={labelled ? "img" : undefined}
      aria-hidden={labelled ? undefined : true}
      className={cn("size-4 shrink-0 animate-spin text-muted-foreground", className)}
      {...props}
    >
      <circle cx="12" cy="12" r="9" stroke="currentColor" strokeWidth="2.2" opacity="0.25" />
      <path d="M21 12a9 9 0 0 0-9-9" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" />
    </svg>
  );
}

export { Spinner };
