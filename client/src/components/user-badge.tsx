// Sidebar account button and its caller-supplied menu.

import { ArrowDown01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuTrigger } from "@guild/ui/components/dropdown-menu";
import { FadeTitle } from "../views/sidebar/chrome";

export function UserBadge({
  email,
  displayName,
  avatarUrl,
  compact = false,
  children,
}: {
  email: string;
  displayName?: string | null;
  avatarUrl?: string | null;
  compact?: boolean;
  children?: React.ReactNode;
}) {
  const name = displayName?.trim() || email;
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        {compact ? (
          <Button
            variant="ghost"
            size="icon"
            title={name}
            aria-label={name}
            className="size-9 rounded-lg text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground data-[state=open]:bg-sidebar-accent focus-visible:ring-1 focus-visible:ring-ring"
          >
            <Avatar src={avatarUrl} name={displayName} email={email} className="size-6 shrink-0 text-2xs" />
          </Button>
        ) : (
          <Button
            variant="ghost"
            title="Account"
            aria-label={name}
            className="max-w-full justify-start gap-2 px-2 text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground data-[state=open]:bg-sidebar-accent focus-visible:ring-1 focus-visible:ring-ring"
          >
            <Avatar src={avatarUrl} name={displayName} email={email} className="size-6 shrink-0 text-2xs" />
            <span className="flex min-w-0 text-left">
              <FadeTitle text={name} />
            </span>
            <Icon icon={ArrowDown01Icon} className="text-muted-foreground" aria-hidden="true" />
          </Button>
        )}
      </DropdownMenuTrigger>
      <DropdownMenuContent
        side={compact ? "right" : "top"}
        align={compact ? "end" : "start"}
        sideOffset={compact ? 8 : undefined}
        className="w-56"
      >
        {children}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
