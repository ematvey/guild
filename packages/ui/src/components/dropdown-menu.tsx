import type * as React from "react";
import * as DropdownMenuPrimitive from "@radix-ui/react-dropdown-menu";

import { cn } from "../lib/utils";

const DropdownMenu = DropdownMenuPrimitive.Root;
const DropdownMenuTrigger = DropdownMenuPrimitive.Trigger;
const DropdownMenuGroup = DropdownMenuPrimitive.Group;

function DropdownMenuContent({
  className,
  sideOffset = 6,
  ...props
}: React.ComponentProps<typeof DropdownMenuPrimitive.Content>) {
  return (
    <DropdownMenuPrimitive.Portal>
      <DropdownMenuPrimitive.Content
        sideOffset={sideOffset}
        className={cn(
          "guild-menu-surface z-50 min-w-[9rem] overflow-hidden rounded-2xl border border-foreground/[0.08] bg-card/95 p-1.5 text-card-foreground shadow-[0_14px_38px_-6px_rgba(0,0,0,0.22)] backdrop-blur-xl dark:bg-[#1a1a1a]/96 dark:shadow-[0_16px_42px_-6px_rgba(0,0,0,0.62)]",
          className,
        )}
        {...props}
      />
    </DropdownMenuPrimitive.Portal>
  );
}

function DropdownMenuItem({ className, ...props }: React.ComponentProps<typeof DropdownMenuPrimitive.Item>) {
  return (
    <DropdownMenuPrimitive.Item
      className={cn(
        "relative flex cursor-default select-none items-center gap-2.5 rounded-lg px-2.5 py-2 text-sm outline-none transition-colors duration-100 focus:bg-foreground/[0.07] focus:text-foreground data-[disabled]:pointer-events-none data-[disabled]:opacity-45 [&_svg]:pointer-events-none [&_svg]:size-4 [&_svg]:shrink-0 [&_svg]:text-muted-foreground [&_svg]:transition-colors focus:[&_svg]:text-foreground [&.text-destructive_svg]:text-destructive/80 focus:[&.text-destructive_svg]:text-destructive",
        className,
      )}
      {...props}
    />
  );
}

function DropdownMenuLabel({ className, ...props }: React.ComponentProps<typeof DropdownMenuPrimitive.Label>) {
  return (
    <DropdownMenuPrimitive.Label
      className={cn("px-2.5 pb-1 pt-1.5 text-xs font-medium text-muted-foreground", className)}
      {...props}
    />
  );
}

function DropdownMenuSeparator({ className, ...props }: React.ComponentProps<typeof DropdownMenuPrimitive.Separator>) {
  return (
    <DropdownMenuPrimitive.Separator className={cn("mx-2 my-1.5 h-px bg-foreground/[0.07]", className)} {...props} />
  );
}

export interface ContextMenuPoint {
  x: number;
  y: number;
}

/** Right-click context menu anchored at the exact pointer coordinates using Radix DropdownMenu. */
function PointerContextMenu({
  point,
  onClose,
  children,
  className,
}: {
  point: ContextMenuPoint | null;
  onClose: () => void;
  children: React.ReactNode;
  className?: string;
}) {
  return (
    <DropdownMenu open={point !== null} onOpenChange={(open) => !open && onClose()}>
      <DropdownMenuTrigger asChild>
        <span
          aria-hidden="true"
          className="pointer-events-none fixed z-0 size-px opacity-0"
          style={point ? { left: point.x, top: point.y } : { left: -9999, top: -9999 }}
        />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" side="bottom" sideOffset={2} className={className}>
        {children}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

export {
  DropdownMenu,
  DropdownMenuTrigger,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuGroup,
  PointerContextMenu,
};
