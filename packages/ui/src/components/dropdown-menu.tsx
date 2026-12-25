import * as React from "react";
import * as DropdownMenuPrimitive from "@radix-ui/react-dropdown-menu";

import { cn } from "../lib/utils";

// Global single-active coordinator: opening any DropdownMenu or
// PointerContextMenu closes whichever other popup menu is currently open so
// two menus never stack on top of each other.
let activeMenuCloser: (() => void) | null = null;

function DropdownMenu({
  open: controlledOpen,
  defaultOpen = false,
  onOpenChange,
  modal = false,
  ...props
}: React.ComponentProps<typeof DropdownMenuPrimitive.Root>) {
  const [uncontrolledOpen, setUncontrolledOpen] = React.useState(defaultOpen);
  const isControlled = controlledOpen !== undefined;
  const open = isControlled ? controlledOpen : uncontrolledOpen;
  const onOpenChangeRef = React.useRef(onOpenChange);
  onOpenChangeRef.current = onOpenChange;

  const setOpen = React.useCallback(
    (next: boolean) => {
      if (!isControlled) setUncontrolledOpen(next);
      onOpenChangeRef.current?.(next);
    },
    [isControlled],
  );

  const closerRef = React.useRef<() => void>(() => {});
  closerRef.current = () => setOpen(false);

  const stableClose = React.useCallback(() => {
    closerRef.current();
  }, []);

  React.useEffect(() => {
    if (open) {
      if (activeMenuCloser && activeMenuCloser !== stableClose) {
        activeMenuCloser();
      }
      activeMenuCloser = stableClose;
    } else if (activeMenuCloser === stableClose) {
      activeMenuCloser = null;
    }
  }, [open, stableClose]);

  React.useEffect(
    () => () => {
      if (activeMenuCloser === stableClose) {
        activeMenuCloser = null;
      }
    },
    [stableClose],
  );

  const handleOpenChange = React.useCallback(
    (next: boolean) => {
      if (next && activeMenuCloser && activeMenuCloser !== stableClose) {
        activeMenuCloser();
      }
      setOpen(next);
    },
    [setOpen, stableClose],
  );

  return <DropdownMenuPrimitive.Root open={open} onOpenChange={handleOpenChange} modal={modal} {...props} />;
}

const DropdownMenuTrigger = DropdownMenuPrimitive.Trigger;
const DropdownMenuGroup = DropdownMenuPrimitive.Group;

function DropdownMenuContent({
  className,
  sideOffset = 5,
  ...props
}: React.ComponentProps<typeof DropdownMenuPrimitive.Content>) {
  return (
    <DropdownMenuPrimitive.Portal>
      <DropdownMenuPrimitive.Content
        sideOffset={sideOffset}
        className={cn(
          "guild-menu-surface z-50 min-w-[8.5rem] overflow-hidden rounded-xl border border-foreground/[0.08] bg-card/95 p-1 text-card-foreground shadow-[0_12px_32px_-6px_rgba(0,0,0,0.22)] backdrop-blur-xl dark:bg-[#1a1a1a]/96 dark:shadow-[0_14px_36px_-6px_rgba(0,0,0,0.62)]",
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
        "relative flex cursor-default select-none items-center gap-2 rounded-lg px-2 py-1.5 text-sm outline-none transition-colors duration-100 focus:bg-foreground/[0.07] focus:text-foreground data-[disabled]:pointer-events-none data-[disabled]:opacity-45 [&_svg]:pointer-events-none [&_svg]:size-3.5 [&_svg]:shrink-0 [&_svg]:text-muted-foreground [&_svg]:transition-colors focus:[&_svg]:text-foreground [&.text-destructive_svg]:text-destructive/80 focus:[&.text-destructive_svg]:text-destructive",
        className,
      )}
      {...props}
    />
  );
}

function DropdownMenuLabel({ className, ...props }: React.ComponentProps<typeof DropdownMenuPrimitive.Label>) {
  return (
    <DropdownMenuPrimitive.Label
      className={cn("px-2 pb-0.5 pt-1 text-sm font-medium text-muted-foreground", className)}
      {...props}
    />
  );
}

function DropdownMenuSeparator({ className, ...props }: React.ComponentProps<typeof DropdownMenuPrimitive.Separator>) {
  return (
    <DropdownMenuPrimitive.Separator className={cn("mx-1.5 my-1 h-px bg-foreground/[0.07]", className)} {...props} />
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
      <DropdownMenuContent
        align="start"
        side="bottom"
        sideOffset={2}
        className={className}
        onFocusOutside={(event) => {
          event.preventDefault();
        }}
        onPointerDownOutside={(event) => {
          if (typeof document !== "undefined" && document.documentElement.dataset.touchContextHolding === "1") {
            event.preventDefault();
          }
        }}
      >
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
