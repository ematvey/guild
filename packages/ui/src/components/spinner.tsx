import { Loading02Icon } from "@hugeicons/core-free-icons";

import { Icon } from "./icon";
import { cn } from "../lib/utils";

function Spinner({ className }: { className?: string }) {
  return <Icon icon={Loading02Icon} className={cn("size-4 animate-spin text-muted-foreground", className)} />;
}

export { Spinner };
