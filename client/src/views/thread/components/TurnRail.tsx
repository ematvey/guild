// Message-to-message navigation rail floating along the left edge of the
// transcript pane. Each horizontal notch represents one user turn: clicking
// jumps smoothly to that message, clicking and dragging scrubs continuously
// across the conversation, and hovering reveals a compact prompt preview list.

import { memo, useCallback, useRef, useState, type PointerEvent as ReactPointerEvent } from "react";
import { FadeText } from "@guild/ui/components/fade-text";

export interface TurnRailItem {
  key: string;
  index: number;
  preview: string;
  working: boolean;
}

const DRAG_THRESHOLD_PX = 4;

export const TurnRail = memo(function TurnRail({
  items,
  activeKey,
  onSelect,
  onScrub,
}: {
  items: TurnRailItem[];
  activeKey: string | null;
  onSelect: (turnKey: string) => void;
  /** Continuous scrub position across turns (`0..items.length - 0.5`). */
  onScrub?: (position: number) => void;
}) {
  const [hovered, setHovered] = useState(false);
  const [dragging, setDragging] = useState(false);
  const trackRef = useRef<HTMLDivElement>(null);
  const pointerRef = useRef<{
    id: number;
    startY: number;
    moved: boolean;
    clickedKey: string | null;
  } | null>(null);

  const positionFromClientY = useCallback(
    (clientY: number): number => {
      const track = trackRef.current;
      if (!track || items.length === 0) return 0;
      const rect = track.getBoundingClientRect();
      if (rect.height <= 0) return 0;
      const step = rect.height / items.length;
      const raw = (clientY - (rect.top + step * 0.5)) / step;
      return Math.max(0, Math.min(items.length - 0.5, raw));
    },
    [items.length],
  );

  const handleTrackPointerDown = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      if (e.button !== 0 || items.length < 2) return;
      const targetBtn = (e.target as HTMLElement | null)?.closest<HTMLButtonElement>("[data-rail-turn]");
      const clickedKey = targetBtn?.getAttribute("data-rail-turn") ?? null;
      pointerRef.current = {
        id: e.pointerId,
        startY: e.clientY,
        moved: false,
        clickedKey,
      };
      e.currentTarget.setPointerCapture?.(e.pointerId);
    },
    [items.length],
  );

  const handleTrackPointerMove = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      const state = pointerRef.current;
      if (!state || state.id !== e.pointerId) return;
      if (!state.moved && Math.abs(e.clientY - state.startY) >= DRAG_THRESHOLD_PX) {
        state.moved = true;
        setDragging(true);
      }
      if (!state.moved) return;
      const pos = positionFromClientY(e.clientY);
      if (onScrub) {
        onScrub(pos);
      } else {
        const idx = Math.min(items.length - 1, Math.max(0, Math.round(pos)));
        const item = items[idx];
        if (item) onSelect(item.key);
      }
    },
    [items, onScrub, onSelect, positionFromClientY],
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
        if (state.clickedKey) {
          onSelect(state.clickedKey);
        } else {
          const pos = positionFromClientY(e.clientY);
          const idx = Math.min(items.length - 1, Math.max(0, Math.round(pos)));
          const item = items[idx];
          if (item) onSelect(item.key);
        }
      }
    },
    [items, onSelect, positionFromClientY],
  );

  if (items.length < 2) return null;

  const showPreview = hovered || dragging;

  return (
    <nav
      aria-label="Conversation messages"
      data-turn-rail
      data-dragging={dragging ? "true" : undefined}
      onMouseEnter={() => setHovered(true)}
      onMouseLeave={() => setHovered(false)}
      className="pointer-events-auto absolute left-2.5 top-1/2 z-10 hidden -translate-y-1/2 select-none items-center md:flex"
    >
      <div
        ref={trackRef}
        data-turn-rail-track
        onPointerDown={handleTrackPointerDown}
        onPointerMove={handleTrackPointerMove}
        onPointerUp={(e) => finishDrag(e, false)}
        onPointerCancel={(e) => finishDrag(e, true)}
        className={`flex max-h-[60vh] touch-none flex-col items-start gap-0.5 overflow-y-auto py-2 pr-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden ${
          dragging ? "cursor-grabbing" : "cursor-grab"
        }`}
      >
        {items.map((item) => {
          const isActive = item.key === activeKey;
          return (
            <button
              key={item.key}
              type="button"
              data-rail-turn={item.key}
              aria-label={`Jump to message ${item.index}: ${item.preview}`}
              aria-current={isActive ? "true" : undefined}
              onClick={(e) => {
                // Pointer interactions are handled on the track (click vs drag);
                // keep click handler for keyboard activation (Enter/Space, detail === 0).
                if (e.detail === 0) onSelect(item.key);
              }}
              className={`group/tick flex h-3.5 w-7 items-center py-1 outline-none ${
                dragging ? "cursor-grabbing" : "cursor-grab"
              }`}
            >
              <span
                className={`block rounded-full transition-all duration-150 ${
                  isActive
                    ? "h-[2.5px] w-5 bg-foreground/85"
                    : item.working
                      ? "h-[2px] w-3.5 animate-pulse bg-foreground/65"
                      : "h-[2px] w-2.5 bg-muted-foreground/35 group-hover/tick:w-4 group-hover/tick:bg-foreground/70"
                }`}
              />
            </button>
          );
        })}
      </div>

      {showPreview && (
        <div
          role="list"
          className="ml-1 flex max-h-[60vh] w-64 flex-col gap-0.5 overflow-y-auto rounded-xl border border-border/80 bg-popover/95 p-1.5 shadow-lg backdrop-blur-md"
        >
          {items.map((item) => {
            const isActive = item.key === activeKey;
            return (
              <button
                key={item.key}
                type="button"
                role="listitem"
                onClick={() => {
                  onSelect(item.key);
                  setHovered(false);
                }}
                className={`flex w-full items-center gap-2.5 rounded-lg px-2.5 py-1.5 text-left text-sm transition-colors outline-none ${
                  isActive
                    ? "bg-muted/80 font-medium text-foreground"
                    : "text-muted-foreground hover:bg-muted/50 hover:text-foreground"
                }`}
              >
                <span
                  aria-hidden="true"
                  className={`block h-[2px] shrink-0 rounded-full transition-colors ${
                    isActive
                      ? "w-3 bg-foreground/85"
                      : item.working
                        ? "w-2.5 animate-pulse bg-foreground/60"
                        : "w-2 bg-muted-foreground/40"
                  }`}
                />
                <FadeText className="min-w-0 flex-1">{item.preview}</FadeText>
              </button>
            );
          })}
        </div>
      )}
    </nav>
  );
});
