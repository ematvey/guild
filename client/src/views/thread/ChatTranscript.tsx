import { useCallback, useEffect, useMemo, useRef, useState, type RefObject, type UIEvent, type ReactNode } from "react";
import { ArrowDown02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { FrameToggleContext } from "../frame";
import { CHAT_COLUMN_CLASS, ThreadProgress } from "./blocks";
import { TurnRail, type TurnRailItem } from "./components/TurnRail";

export interface ThreadPaneScroll {
  pane: RefObject<HTMLDivElement | null>;
  onScroll: (e: UIEvent<HTMLDivElement>) => void;
  setContentEl: (el: HTMLDivElement | null) => void;
  composerH: number;
  paneH?: number;
  onFrameToggle: () => void;
  atBottom: boolean;
  scrollToBottom: () => void;
  scrollToTurn?: (turnKey: string, behavior?: ScrollBehavior) => void;
  scrubToTurn?: (position: number) => string | null;
}

export function ChatTranscript({
  scroll,
  turnItems,
  viewChatId,
  busy = false,
  navigating = false,
  inlineHeader = false,
  children,
}: {
  scroll: ThreadPaneScroll;
  turnItems: TurnRailItem[];
  viewChatId: string | null;
  busy?: boolean;
  navigating?: boolean;
  inlineHeader?: boolean;
  children: ReactNode;
}) {
  const [activeTurnKey, setActiveTurnKey] = useState<string | null>(null);
  const effectiveActiveTurnKey = useMemo(() => {
    if (activeTurnKey && turnItems.some((item) => item.key === activeTurnKey)) return activeTurnKey;
    return turnItems.length > 0 ? turnItems[turnItems.length - 1]!.key : null;
  }, [activeTurnKey, turnItems]);

  const syncActiveTurnFromScroll = useCallback(() => {
    const paneEl = scroll.pane.current;
    if (!paneEl || turnItems.length < 2) return;
    const paneTop = paneEl.getBoundingClientRect().top;
    const nodes = paneEl.querySelectorAll<HTMLElement>("[data-user-turn]");
    let best: string | null = null;
    for (const node of nodes) {
      const key = node.getAttribute("data-user-turn");
      if (!key) continue;
      const top = node.getBoundingClientRect().top - paneTop;
      if (top <= 112 || best === null) {
        best = key;
      } else {
        break;
      }
    }
    if (best !== null) {
      setActiveTurnKey((prev) => (prev === best ? prev : best));
    }
  }, [scroll.pane, turnItems.length]);

  useEffect(() => {
    const raf = requestAnimationFrame(syncActiveTurnFromScroll);
    return () => cancelAnimationFrame(raf);
  }, [viewChatId, turnItems.length, busy, syncActiveTurnFromScroll]);

  const activeTurnRafRef = useRef(0);
  useEffect(
    () => () => {
      if (activeTurnRafRef.current) cancelAnimationFrame(activeTurnRafRef.current);
    },
    [],
  );

  const handlePaneScroll = useCallback(
    (e: UIEvent<HTMLDivElement>) => {
      scroll.onScroll(e);
      if (turnItems.length < 2 || activeTurnRafRef.current) return;
      activeTurnRafRef.current = requestAnimationFrame(() => {
        activeTurnRafRef.current = 0;
        syncActiveTurnFromScroll();
      });
    },
    [scroll.onScroll, turnItems.length, syncActiveTurnFromScroll],
  );

  const handleRailSelect = useCallback(
    (turnKey: string) => {
      setActiveTurnKey(turnKey);
      scroll.scrollToTurn?.(turnKey, "smooth");
    },
    [scroll.scrollToTurn],
  );

  const handleRailScrub = useCallback(
    (position: number) => {
      const hit = scroll.scrubToTurn?.(position);
      if (hit) setActiveTurnKey((prev) => (prev === hit ? prev : hit));
    },
    [scroll.scrubToTurn],
  );

  return (
    <div className="relative flex min-h-0 flex-1 flex-col">
      {navigating && <ThreadProgress />}
      <TurnRail
        showOnMobile={inlineHeader}
        items={turnItems}
        activeKey={effectiveActiveTurnKey}
        onSelect={handleRailSelect}
        onScrub={scroll.scrubToTurn ? handleRailScrub : undefined}
      />
      <FrameToggleContext.Provider value={scroll.onFrameToggle}>
        <div
          ref={scroll.pane}
          data-scrollable
          className={`${inlineHeader ? "pl-5" : ""} min-h-0 flex-1 overflow-x-clip overflow-y-auto overscroll-none [overflow-anchor:none] [scrollbar-gutter:stable] md:pl-7 md:pr-2 lg:px-8`}
          onScroll={handlePaneScroll}
        >
          <div
            ref={scroll.setContentEl}
            className={`${CHAT_COLUMN_CLASS} flex flex-col px-4 ${inlineHeader ? "gap-4 pt-3" : "gap-6 pt-[calc(var(--spacing)*20+env(safe-area-inset-top))]"} text-sm text-[var(--chat-foreground)] [&_strong]:text-foreground [&_b]:text-foreground`}
            style={{ paddingBottom: scroll.composerH + 8 }}
          >
            {children}
          </div>
        </div>
      </FrameToggleContext.Provider>
      {/* Subtle bottom overflow veil: whisper-light fade above the composer
          whenever content extends below the viewport, dissolving cleanly once
          the reader reaches the bottom. */}
      <div
        aria-hidden="true"
        data-overflow-fade={!scroll.atBottom ? "true" : undefined}
        className={`pointer-events-none absolute inset-x-0 z-[9] h-8 transition-opacity duration-200 ${
          scroll.atBottom ? "opacity-0" : "opacity-100"
        }`}
        style={{
          bottom: Math.max(0, scroll.composerH - 12),
          background:
            "linear-gradient(to top, color-mix(in srgb, var(--chat-background, var(--background)) 52%, transparent) 0%, color-mix(in srgb, var(--chat-background, var(--background)) 18%, transparent) 55%, transparent 100%)",
        }}
      />
      {/* Floating jump-to-bottom: only while the user reads above the tail,
          above the composer so it never covers it. */}
      {!scroll.atBottom && (
        <div
          className="pointer-events-none absolute inset-x-0 z-20 px-3 sm:px-4 md:pl-10 md:pr-4 lg:px-10"
          style={{ bottom: scroll.composerH }}
        >
          <div className={`${CHAT_COLUMN_CLASS} flex justify-end`}>
            <button
              type="button"
              onClick={scroll.scrollToBottom}
              aria-label="Scroll to the bottom"
              title="Scroll to the bottom"
              className="pointer-events-auto flex size-9 items-center justify-center rounded-full border border-border bg-card text-muted-foreground shadow-lg transition-colors hover:bg-muted hover:text-foreground pointer-coarse:size-10"
            >
              <Icon icon={ArrowDown02Icon} className="size-4" />
            </button>
          </div>
        </div>
      )}
    </div>
  );
}
