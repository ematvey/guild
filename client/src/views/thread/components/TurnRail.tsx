// Message-to-message navigation rail floating along the left edge of the
// transcript pane. Renders an adaptive, non-scrolling track of horizontal
// notches across all loaded user turns: clicking jumps smoothly to a turn,
// clicking and dragging scrubs continuously across the whole conversation, and
// hovering or dragging shows a single compact tooltip aligned to that notch.

import { memo, useCallback, useMemo, useRef, useState, type PointerEvent as ReactPointerEvent } from "react";
import { FadeText } from "@guild/ui/components/fade-text";

export interface TurnRailItem {
  key: string;
  index: number;
  preview: string;
  working: boolean;
  ts?: string;
}

/** Formats a compact date (`Dec 22`, or `Dec 22, 2025` across years) only when
 *  the timestamp is not from today; today's messages omit the date. */
function railDateLabel(iso?: string): string | null {
  if (!iso) return null;
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return null;
  const now = new Date();
  if (d.toDateString() === now.toDateString()) return null;
  const opts: Intl.DateTimeFormatOptions = { month: "short", day: "numeric" };
  if (d.getFullYear() !== now.getFullYear()) opts.year = "numeric";
  return d.toLocaleDateString(undefined, opts);
}

interface RailNotch {
  item: TurnRailItem;
  itemIndex: number;
}

const DRAG_THRESHOLD_PX = 4;
const COMPACT_THRESHOLD = 32;
const MAX_NOTCHES = 64;

/** Builds the visible notches so the rail always fits vertically on screen
 *  without clipping or hidden scrolling. Up to 64 turns render 1:1; longer
 *  threads sample 64 evenly-spaced milestones while scrubbing still covers
 *  every single turn continuously. */
function buildNotches(items: TurnRailItem[]): RailNotch[] {
  if (items.length <= MAX_NOTCHES) {
    return items.map((item, itemIndex) => ({ item, itemIndex }));
  }
  const out: RailNotch[] = [];
  const last = items.length - 1;
  for (let k = 0; k < MAX_NOTCHES; k += 1) {
    const itemIndex = Math.round((k / (MAX_NOTCHES - 1)) * last);
    out.push({ item: items[itemIndex]!, itemIndex });
  }
  return out;
}

export const TurnRail = memo(function TurnRail({
  items,
  showOnMobile = false,
  activeKey,
  onSelect,
  onScrub,
}: {
  showOnMobile?: boolean;
  items: TurnRailItem[];
  activeKey: string | null;
  onSelect: (turnKey: string) => void;
  /** Continuous scrub position across turns (`0..items.length - 0.5`). */
  onScrub?: (position: number) => void;
}) {
  const [focused, setFocused] = useState<{ itemIndex: number; y: number } | null>(null);
  const [dragging, setDragging] = useState(false);
  const trackRef = useRef<HTMLDivElement>(null);
  const pointerRef = useRef<{
    id: number;
    startY: number;
    moved: boolean;
    clickedItemIndex: number | null;
  } | null>(null);

  const notches = useMemo(() => buildNotches(items), [items]);
  const compact = items.length > COMPACT_THRESHOLD;

  const activeItemIndex = useMemo(() => {
    if (!activeKey) return items.length - 1;
    const idx = items.findIndex((it) => it.key === activeKey);
    return idx >= 0 ? idx : items.length - 1;
  }, [items, activeKey]);

  const activeNotchIndex = useMemo(() => {
    if (notches.length === 0) return -1;
    let best = 0;
    let bestDist = Math.abs(notches[0]!.itemIndex - activeItemIndex);
    for (let i = 1; i < notches.length; i += 1) {
      const dist = Math.abs(notches[i]!.itemIndex - activeItemIndex);
      if (dist < bestDist) {
        best = i;
        bestDist = dist;
      }
    }
    return best;
  }, [notches, activeItemIndex]);

  const measurePointer = useCallback(
    (clientY: number): { pos: number; itemIndex: number; notchY: number; clampedY: number } => {
      const track = trackRef.current;
      if (!track || items.length === 0) return { pos: 0, itemIndex: 0, notchY: 0, clampedY: 0 };
      const rect = track.getBoundingClientRect();
      if (rect.height <= 0) return { pos: 0, itemIndex: 0, notchY: 0, clampedY: 0 };
      // Account for py-2 (8px top/bottom track padding) so centers align with notches.
      const pad = 8;
      const innerH = Math.max(1, rect.height - pad * 2);
      const count = notches.length;
      const notchStep = innerH / count;
      const relY = clientY - (rect.top + pad);
      const clampedY = Math.max(pad, Math.min(rect.height - pad, clientY - rect.top));
      // Continuous position in [0, items.length - 0.5] across the whole thread.
      const firstCenter = notchStep * 0.5;
      const lastCenter = innerH - notchStep * 0.5;
      const span = Math.max(1, lastCenter - firstCenter);
      const norm = (relY - firstCenter) / span;
      let pos: number;
      if (norm <= 1) {
        pos = Math.max(0, norm * (items.length - 1));
      } else {
        // Bottom half of the last notch scrubs smoothly down to the tail of the last response.
        const extra = Math.min(1, (relY - lastCenter) / Math.max(1, notchStep * 0.5));
        pos = items.length - 1 + extra * 0.5;
      }
      const itemIndex = Math.min(items.length - 1, Math.max(0, Math.round(pos)));
      const notchIdx = Math.min(count - 1, Math.max(0, Math.round(Math.max(0, Math.min(1, norm)) * (count - 1))));
      const notchY = pad + (notchIdx + 0.5) * notchStep;
      return { pos, itemIndex, notchY, clampedY };
    },
    [items.length, notches.length],
  );

  const handleTrackPointerDown = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      if (e.button !== 0 || items.length < 2) return;
      const targetBtn = (e.target as HTMLElement | null)?.closest<HTMLButtonElement>("[data-rail-item-index]");
      const parsed = targetBtn ? Number(targetBtn.getAttribute("data-rail-item-index")) : Number.NaN;
      const clickedItemIndex = Number.isFinite(parsed) ? parsed : null;
      const m = measurePointer(e.clientY);
      pointerRef.current = {
        id: e.pointerId,
        startY: e.clientY,
        moved: false,
        clickedItemIndex,
      };
      setFocused({ itemIndex: clickedItemIndex ?? m.itemIndex, y: m.notchY });
      e.currentTarget.setPointerCapture?.(e.pointerId);
    },
    [items.length, measurePointer],
  );

  const handleTrackPointerMove = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      const state = pointerRef.current;
      const m = measurePointer(e.clientY);
      if (!state) {
        setFocused({ itemIndex: m.itemIndex, y: m.notchY });
        return;
      }
      if (state.id !== e.pointerId) return;
      if (!state.moved && Math.abs(e.clientY - state.startY) >= DRAG_THRESHOLD_PX) {
        state.moved = true;
        setDragging(true);
      }
      if (!state.moved) return;
      setFocused({ itemIndex: m.itemIndex, y: m.clampedY });
      if (onScrub) {
        onScrub(m.pos);
      } else {
        const item = items[m.itemIndex];
        if (item) onSelect(item.key);
      }
    },
    [items, measurePointer, onScrub, onSelect],
  );

  const finishDrag = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>, cancelled: boolean) => {
      const state = pointerRef.current;
      if (!state || state.id !== e.pointerId) return;
      pointerRef.current = null;
      if (e.currentTarget.hasPointerCapture?.(e.pointerId)) {
        e.currentTarget.releasePointerCapture(e.pointerId);
      }
      setDragging(false);
      if (!cancelled && !state.moved) {
        const idx = state.clickedItemIndex ?? measurePointer(e.clientY).itemIndex;
        const item = items[idx];
        if (item) onSelect(item.key);
      }
      // Clear tooltip if pointer ended outside the track bounds.
      const track = trackRef.current;
      if (track) {
        const rect = track.getBoundingClientRect();
        const inside =
          e.clientX >= rect.left && e.clientX <= rect.right && e.clientY >= rect.top && e.clientY <= rect.bottom;
        if (!inside) setFocused(null);
      }
    },
    [items, measurePointer, onSelect],
  );

  const handleTrackPointerLeave = useCallback(() => {
    if (!pointerRef.current) setFocused(null);
  }, []);

  if (items.length < 2) return null;

  const focusedItem = focused !== null ? (items[focused.itemIndex] ?? null) : null;
  const focusedDate = focusedItem ? railDateLabel(focusedItem.ts) : null;

  return (
    <nav
      aria-label="Conversation messages"
      data-turn-rail
      data-dragging={dragging ? "true" : undefined}
      className={`pointer-events-auto absolute top-1/2 z-20 -translate-y-1/2 select-none items-center md:left-2.5 md:flex ${showOnMobile ? "left-1 flex" : "hidden"}`}
    >
      <div
        ref={trackRef}
        data-turn-rail-track
        onPointerDown={handleTrackPointerDown}
        onPointerMove={handleTrackPointerMove}
        onPointerUp={(e) => finishDrag(e, false)}
        onPointerCancel={(e) => finishDrag(e, true)}
        onPointerLeave={handleTrackPointerLeave}
        className={`relative flex max-h-[55vh] touch-none flex-col items-start gap-0 py-2 ${showOnMobile ? "max-md:w-6" : ""} pr-2 ${
          dragging ? "cursor-grabbing" : "cursor-grab"
        }`}
      >
        {notches.map((notch, notchIdx) => {
          const isActive = notchIdx === activeNotchIndex;
          const isFocused = focused !== null && notch.itemIndex === focused.itemIndex;
          return (
            <button
              key={notch.item.key}
              type="button"
              data-rail-turn={notch.item.key}
              data-rail-item-index={notch.itemIndex}
              aria-label={`Jump to message ${notch.item.index}: ${notch.item.preview}`}
              aria-current={isActive ? "true" : undefined}
              onClick={(e) => {
                // Pointer interactions are handled on the track (click vs drag);
                // keep click handler for keyboard activation (Enter/Space, detail === 0).
                if (e.detail === 0) onSelect(notch.item.key);
              }}
              className={`group/tick flex w-7 items-center outline-none ${compact ? "h-1.5" : "h-2.5 py-0.5"} ${
                dragging ? "cursor-grabbing" : "cursor-grab"
              }`}
            >
              <span
                className={`block rounded-full transition-all duration-150 ${
                  isActive
                    ? "h-[2.5px] w-5 bg-foreground/85"
                    : isFocused
                      ? "h-[2px] w-4 bg-foreground/75"
                      : notch.item.working
                        ? "h-[2px] w-3.5 animate-pulse bg-foreground/65"
                        : "h-[2px] w-2.5 bg-muted-foreground/35 group-hover/tick:w-4 group-hover/tick:bg-foreground/70"
                }`}
              />
            </button>
          );
        })}

        {focusedItem && focused && (
          <div
            role="tooltip"
            data-turn-rail-tooltip
            style={{ top: focused.y }}
            className={`pointer-events-none absolute left-full ml-1.5 flex w-max max-w-[min(18rem,80vw)] -translate-y-1/2 items-center gap-2 rounded-xl border border-border/80 bg-popover/95 px-3 py-1.5 shadow-lg backdrop-blur-md ${
              dragging ? "transition-none" : "transition-[top] duration-75 ease-out"
            }`}
          >
            <span className="shrink-0 text-sm tabular-nums text-muted-foreground">
              {focusedItem.index}/{items.length}
            </span>
            <FadeText className="min-w-0 flex-1 text-sm text-foreground">{focusedItem.preview}</FadeText>
            {focusedDate && <span className="shrink-0 text-sm text-muted-foreground">{focusedDate}</span>}
          </div>
        )}
      </div>
    </nav>
  );
});
