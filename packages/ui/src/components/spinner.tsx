import { SpinnerGap } from "@phosphor-icons/react";

import { cn } from "../lib/utils";

function Spinner({ className }: { className?: string }) {
  return <SpinnerGap className={cn("size-4 animate-spin text-muted-foreground", className)} />;
}

export { Spinner };
