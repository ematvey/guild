// Shared trackDrag-backed resizable panel width hook and hairline resize handle.

import { useCallback, useRef, useState, type MouseEvent as ReactMouseEvent } from "react";
import { trackDrag } from "../lib/drag";

export interface UseResizableWidthOptions {
  storageKey: string;
  defaultWidth: number;
  min: number;
  max: number;
  /** Which edge the handle sits on:
   *  - `"left"`: handle on left edge of a right-docked panel (drag left widens).
   *  - `"right"`: handle on right edge of a left-docked panel (drag right widens). */
  edge?: "left" | "right";
}

function clampWidth(value: number, min: number, max: number): number {
  return Math.max(min, Math.min(max, value));
}

function readStoredWidth(storageKey: string, defaultWidth: number, min: number, max: number): number {
  try {
    const raw = window.localStorage.getItem(storageKey);
    if (raw !== null && raw !== "") {
      const parsed = Number(raw);
      if (Number.isFinite(parsed)) {
        return clampWidth(parsed, min, max);
      }
    }
  } catch {
    /* ignore storage errors */
  }
  return clampWidth(defaultWidth, min, max);
}

export function useResizableWidth({
  storageKey,
  defaultWidth,
  min,
  max,
  edge = "left",
}: UseResizableWidthOptions) {
  const [width, setWidth] = useState<number>(() =>
    readStoredWidth(storageKey, defaultWidth, min, max),
  );
  const [isResizing, setIsResizing] = useState(false);
  const widthRef = useRef(width);
  widthRef.current = width;

  const startResize = useCallback(
    (event: ReactMouseEvent<HTMLElement>) => {
      event.preventDefault();
      const startX = event.clientX;
      const startW = widthRef.current;
      let latestW = startW;

      setIsResizing(true);
      const prevCursor = document.body.style.cursor;
      const prevUserSelect = document.body.style.userSelect;
      document.body.style.cursor = "col-resize";
      document.body.style.userSelect = "none";

      trackDrag(
        (clientX) => {
          const delta = edge === "right" ? clientX - startX : startX - clientX;
          latestW = clampWidth(startW + delta, min, max);
          widthRef.current = latestW;
          setWidth(latestW);
        },
        () => {
          document.body.style.cursor = prevCursor;
          document.body.style.userSelect = prevUserSelect;
          setIsResizing(false);
          try {
            window.localStorage.setItem(storageKey, String(Math.round(latestW)));
          } catch {
            /* ignore storage errors */
          }
        },
      );
    },
    [edge, max, min, storageKey],
  );

  const resetWidth = useCallback(() => {
    const next = clampWidth(defaultWidth, min, max);
    widthRef.current = next;
    setWidth(next);
    try {
      window.localStorage.setItem(storageKey, String(Math.round(next)));
    } catch {
      /* ignore storage errors */
    }
  }, [defaultWidth, max, min, storageKey]);

  return { width, isResizing, startResize, resetWidth };
}

/** 4px hit target with a centered 1px hover/active hairline along a panel edge. */
export function ResizeHandle({
  onMouseDown,
  onDoubleClick,
  ariaLabel = "Resize panel",
  side = "left",
  isResizing = false,
  className = "hidden md:block",
}: {
  onMouseDown: (event: ReactMouseEvent<HTMLDivElement>) => void;
  onDoubleClick?: () => void;
  ariaLabel?: string;
  side?: "left" | "right";
  isResizing?: boolean;
  className?: string;
}) {
  return (
    <div
      role="separator"
      aria-orientation="vertical"
      aria-label={ariaLabel}
      data-resizing={isResizing ? "true" : undefined}
      onMouseDown={onMouseDown}
      onDoubleClick={onDoubleClick}
      className={`group/resize absolute inset-y-0 z-20 w-1 cursor-col-resize select-none ${
        side === "right" ? "-right-[2px]" : "-left-[2px]"
      } ${className}`}
    >
      <span
        aria-hidden="true"
        className={`pointer-events-none mx-auto block h-full w-px transition-colors ${
          isResizing
            ? "bg-ring/70"
            : "bg-transparent group-hover/resize:bg-ring/50 group-active/resize:bg-ring/70"
        }`}
      />
    </div>
  );
}
