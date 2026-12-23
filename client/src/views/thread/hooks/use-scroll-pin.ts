// The transcript pane's scroll geometry: the saved reading position per
// chat, the older-page anchor, and the bottom pin that follows a live turn
// while the reader is at the bottom. The scroll handler keeps
// `stick.current` truthful; scrolling up detaches into free scroll and
// scrolling back to the last character re-attaches.
import { useCallback, useEffect, useLayoutEffect, useRef, useState, type RefObject } from "react";
import type { RenderBlock } from "../../../lib/thread-reducer";

/** Distance from the top of the scroll pane where older history starts
 *  prefetching so the reader does not hit the top edge mid-gesture. */
const MIN_TOP_LOAD_PX = 400;

export function nearTopThreshold(el: Pick<HTMLElement, "clientHeight">): number {
  return Math.max(MIN_TOP_LOAD_PX, Math.round(el.clientHeight * 0.5));
}

export interface EarlierAnchor {
  chatId?: string | null;
  height: number;
  top: number;
  /** Top-most visible transcript children captured right before a prepend.
   *  Holding several lets restoration fall through if the first child remounts
   *  (e.g. a WorkedForBlock whose key changes when earlier work merges in). */
  entries?: { node: Element; offsetTop: number }[];
}

/** Captures the pane's visual reading position immediately before prepending
 *  older blocks. Prefer DOM element offsets so height changes below the
 *  viewport never shift the reader; scrollHeight delta remains the fallback. */
export function captureEarlierAnchor(el: HTMLDivElement, chatId?: string | null): EarlierAnchor {
  const paneTop = el.getBoundingClientRect().top;
  const content = el.firstElementChild;
  const entries: { node: Element; offsetTop: number }[] = [];
  if (content) {
    for (const child of Array.from(content.children)) {
      if (child.hasAttribute("data-earlier-loader")) continue;
      const rect = child.getBoundingClientRect();
      if (rect.height === 0 && rect.top === 0 && rect.bottom === 0) continue;
      if (rect.bottom > paneTop) {
        entries.push({ node: child, offsetTop: rect.top - paneTop });
        if (entries.length >= 4) break;
      }
    }
  }
  return { chatId, height: el.scrollHeight, top: el.scrollTop, entries };
}

function restoreEarlierAnchor(el: HTMLDivElement, anchor: EarlierAnchor): void {
  if (anchor.entries && anchor.entries.length > 0) {
    const paneTop = el.getBoundingClientRect().top;
    for (const entry of anchor.entries) {
      if (!entry.node.isConnected) continue;
      const delta = entry.node.getBoundingClientRect().top - paneTop - entry.offsetTop;
      if (delta !== 0) el.scrollTop += delta;
      return;
    }
  }
  const delta = el.scrollHeight - anchor.height;
  el.scrollTop = anchor.top + delta;
}

export function useScrollPin(input: {
  pane: RefObject<HTMLDivElement | null>;
  stick: RefObject<boolean>;
  setAtBottom: (atBottom: boolean) => void;
  /** Set by a swap: the reading position the displayed chat returns to. */
  scrollRestoreRef: RefObject<{ chatId: string | null; top: number; atBottom: boolean } | null>;
  /** Set right before an older page is prepended: the geometry to hold. */
  earlierAnchor: RefObject<EarlierAnchor | null>;
  /** Monotonic counter bumped on every older-page prepend, so the anchor
   *  effect still runs when the final page carries no new blocks and only
   *  unmounts the "Load earlier messages" button. */
  prependVersion?: number;
  displayedChatId: string | null;
  blocks: RenderBlock[];
  /** State-only height changes with no block change (the subagent tree,
   *  compaction line, working indicator, banners, the older-page button). */
  repinKeys: readonly unknown[];
  /** The reader scrolled near the top of the loaded window. */
  onNearTop: () => void;
  /** When true, the latest turn is top-anchored in a reserved viewport stage
   *  and bottom-pinning must stay off so the viewport stays fixed while the
   *  agent works and while the final answer phases in. */
  stageAnchored?: boolean;
}) {
  const {
    pane,
    stick,
    setAtBottom,
    scrollRestoreRef,
    earlierAnchor,
    prependVersion = 0,
    displayedChatId,
    blocks,
    repinKeys,
    onNearTop,
    stageAnchored = false,
  } = input;
  const stageAnchoredRef = useRef(stageAnchored);
  stageAnchoredRef.current = stageAnchored;
  // The composer floats over the chat content; the scroll pane needs its
  // live height as bottom padding — a fixed guess breaks as soon as the
  // composer stack grows (queued chips, attachments, a taller textarea).
  // The element arrives via callback ref: the Skills/Settings routes swap
  // the whole chat column out, so the composer remounts and an
  // observe-once effect would keep watching the detached node while the
  // padding froze at a stale height.
  const [composerEl, setComposerEl] = useState<HTMLDivElement | null>(null);
  const [composerH, setComposerH] = useState(128);
  const [paneH, setPaneH] = useState(0);
  // The content column is observed together with the pane: any change in
  // either height re-pins the bottom while the reader is at the bottom.
  const [contentEl, setContentEl] = useState<HTMLDivElement | null>(null);
  const contentElRef = useRef<HTMLDivElement | null>(null);
  contentElRef.current = contentEl;
  const lastObservedContentH = useRef<number | null>(null);
  const anchorGuard = useRef(false);
  const anchorGuardRafs = useRef<[number, number]>([0, 0]);
  useEffect(() => {
    if (!composerEl) return;
    const ro = new ResizeObserver(() => setComposerH(composerEl.offsetHeight));
    ro.observe(composerEl);
    setComposerH(composerEl.offsetHeight);
    return () => ro.disconnect();
  }, [composerEl]);

  useEffect(
    () => () => {
      if (anchorGuardRafs.current[0]) cancelAnimationFrame(anchorGuardRafs.current[0]);
      if (anchorGuardRafs.current[1]) cancelAnimationFrame(anchorGuardRafs.current[1]);
    },
    [],
  );

  // Restore the visible chat's saved reading position once per swap. A chat
  // that was at the bottom (or was never opened) pins to the bottom; one
  // that was scrolled up returns to the same offset.
  useLayoutEffect(() => {
    const restore = scrollRestoreRef.current;
    if (!restore) return;
    const el = pane.current;
    if (!el) return;
    scrollRestoreRef.current = null;
    earlierAnchor.current = null;
    if (restore.atBottom) {
      stick.current = true;
      setAtBottom(true);
      el.scrollTop = el.scrollHeight;
    } else {
      stick.current = false;
      setAtBottom(false);
      el.scrollTop = restore.top;
    }
    if (contentElRef.current) lastObservedContentH.current = contentElRef.current.offsetHeight;
  }, [displayedChatId, blocks, scrollRestoreRef, earlierAnchor]);

  // Scroll anchor for the older-page prepend: keep the reader on the same
  // content after blocks are inserted above the viewport (or the loader row
  // unmounts). The guard holds across two animation frames because
  // ResizeObserver runs after the first rAF in the same rendering frame.
  useLayoutEffect(() => {
    const anchor = earlierAnchor.current;
    if (!anchor) return;
    if (anchor.chatId !== undefined && anchor.chatId !== displayedChatId) {
      earlierAnchor.current = null;
      return;
    }
    const el = pane.current;
    if (!el) return;
    earlierAnchor.current = null;
    restoreEarlierAnchor(el, anchor);
    if (contentElRef.current) lastObservedContentH.current = contentElRef.current.offsetHeight;
    anchorGuard.current = true;
    if (anchorGuardRafs.current[0]) cancelAnimationFrame(anchorGuardRafs.current[0]);
    if (anchorGuardRafs.current[1]) cancelAnimationFrame(anchorGuardRafs.current[1]);
    anchorGuardRafs.current[0] = requestAnimationFrame(() => {
      anchorGuardRafs.current[0] = 0;
      anchorGuardRafs.current[1] = requestAnimationFrame(() => {
        anchorGuardRafs.current[1] = 0;
        anchorGuard.current = false;
      });
    });
  }, [blocks, prependVersion, displayedChatId, earlierAnchor]);

  // State-only height changes have no block change to trigger the observer.
  // Re-pin them explicitly; the observer covers the rest.
  useLayoutEffect(() => {
    if (!stick.current || anchorGuard.current || stageAnchoredRef.current) return;
    const el = pane.current;
    if (el) el.scrollTop = el.scrollHeight;
    // The caller's repin keys are a dependency list of their own, spread in.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...repinKeys, composerH, displayedChatId]);

  // Geometry pin: observe the content column and the pane. The observer
  // catches late blocks, removed tail blocks, window/sidebar/column resizes
  // and the mobile keyboard's visual-viewport shrink. One rAF coalesces a
  // burst of resize callbacks into one scroll write.
  const empty = blocks.length === 0;
  useEffect(() => {
    const paneEl = pane.current;
    if (!paneEl || !contentEl) return;
    lastObservedContentH.current = contentEl.offsetHeight;
    let lastPaneH = paneEl.clientHeight;
    setPaneH(lastPaneH);
    let raf = 0;
    const pin = () => {
      const nextContentH = contentEl.offsetHeight;
      const nextPaneH = paneEl.clientHeight;
      const changed = nextContentH !== lastObservedContentH.current || nextPaneH !== lastPaneH;
      lastObservedContentH.current = nextContentH;
      if (nextPaneH !== lastPaneH) {
        lastPaneH = nextPaneH;
        setPaneH(nextPaneH);
      }
      if (!changed || anchorGuard.current) return;
      if (stageAnchoredRef.current || !stick.current) {
        const near = paneEl.scrollHeight - paneEl.scrollTop - paneEl.clientHeight < 64;
        setAtBottom(near);
        return;
      }
      if (raf) cancelAnimationFrame(raf);
      raf = requestAnimationFrame(() => {
        raf = 0;
        if (!stick.current || anchorGuard.current || stageAnchoredRef.current) return;
        paneEl.scrollTop = paneEl.scrollHeight;
      });
    };
    const observer = new ResizeObserver(pin);
    observer.observe(contentEl);
    observer.observe(paneEl);
    return () => {
      if (raf) cancelAnimationFrame(raf);
      observer.disconnect();
    };
  }, [contentEl, displayedChatId, empty, setAtBottom]);

  const onScroll = useCallback(() => {
    const el = pane.current;
    if (!el) return;
    // near-bottom counts as bottom (sub-pixel/rounding slack)
    const near = el.scrollHeight - el.scrollTop - el.clientHeight < 64;
    if (!stageAnchoredRef.current) stick.current = near;
    setAtBottom(near);
    if (!anchorGuard.current && el.scrollTop < nearTopThreshold(el)) onNearTop();
  }, [pane, stick, setAtBottom, onNearTop]);

  const scrollToBottom = useCallback(() => {
    const el = pane.current;
    if (!el) return;
    stick.current = !stageAnchoredRef.current;
    setAtBottom(true);
    const reduced = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches ?? false;
    if (typeof el.scrollTo === "function") {
      el.scrollTo({ top: el.scrollHeight, behavior: reduced ? "instant" : "smooth" });
    } else {
      el.scrollTop = el.scrollHeight;
    }
  }, [pane, stick, setAtBottom]);

  /** Scrolls a specific user turn (`data-user-turn="<key>"`) cleanly to the
   *  top of the scroll pane (with 24px breathing room) and keeps the viewport
   *  fixed there instead of chasing the bottom. */
  const scrollToTurn = useCallback(
    (turnKey: string, behavior: ScrollBehavior = "smooth") => {
      const el = pane.current;
      if (!el) return;
      const escaped = typeof CSS !== "undefined" && typeof CSS.escape === "function" ? CSS.escape(turnKey) : turnKey;
      const node = el.querySelector<HTMLElement>(`[data-user-turn="${escaped}"]`);
      if (!node) return;
      stick.current = false;
      const paneTop = el.getBoundingClientRect().top;
      const nodeTop = node.getBoundingClientRect().top;
      const targetTop = Math.max(0, Math.round(el.scrollTop + (nodeTop - paneTop) - 24));
      if (Math.abs(targetTop - el.scrollTop) > 2) {
        const reduced = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches ?? false;
        const effective: ScrollBehavior = reduced ? "instant" : behavior;
        if (typeof el.scrollTo === "function") {
          el.scrollTo({ top: targetTop, behavior: effective });
        } else {
          el.scrollTop = targetTop;
        }
      }
      const near = el.scrollHeight - targetTop - el.clientHeight < 64;
      setAtBottom(near);
    },
    [pane, stick, setAtBottom],
  );

  /** Continuously scrubs scroll position along user turns during a drag on
   *  the left turn rail. Integer values `0..N-1` align squarely with turn `i`
   *  (24px inset); fractional values interpolate smoothly between consecutive
   *  turns; values in `(N-1, N-0.5]` interpolate from the last turn down to
   *  the bottom of the pane. */
  const scrubToTurn = useCallback(
    (position: number): string | null => {
      const el = pane.current;
      if (!el) return null;
      const nodes = Array.from(el.querySelectorAll<HTMLElement>("[data-user-turn]"));
      if (nodes.length === 0) return null;
      const paneTop = el.getBoundingClientRect().top;
      const maxScroll = Math.max(0, el.scrollHeight - el.clientHeight);
      const stops = nodes.map((node) =>
        Math.min(maxScroll, Math.max(0, el.scrollTop + (node.getBoundingClientRect().top - paneTop) - 24)),
      );
      const lastIdx = stops.length - 1;
      const clamped = Math.max(0, Math.min(lastIdx + 0.5, position));
      let targetTop: number;
      if (clamped <= lastIdx) {
        const lo = Math.floor(clamped);
        const hi = Math.min(lastIdx, lo + 1);
        const frac = clamped - lo;
        targetTop = stops[lo]! + (stops[hi]! - stops[lo]!) * frac;
      } else {
        const tailFrac = (clamped - lastIdx) / 0.5;
        targetTop = stops[lastIdx]! + (maxScroll - stops[lastIdx]!) * tailFrac;
      }
      stick.current = false;
      el.scrollTop = Math.round(targetTop);
      const near = el.scrollHeight - el.scrollTop - el.clientHeight < 64;
      setAtBottom(near);
      const nearestIdx = Math.min(lastIdx, Math.max(0, Math.round(clamped)));
      return nodes[nearestIdx]?.getAttribute("data-user-turn") ?? null;
    },
    [pane, stick, setAtBottom],
  );

  // A frame toggle grows the content under the reader. Stop following the
  // bottom, or the pin scrolls the row that was just clicked out from under
  // the pointer one frame after the click.
  const onFrameToggle = useCallback(() => {
    stick.current = false;
    setAtBottom(false);
  }, [stick, setAtBottom]);

  return {
    composerH,
    paneH,
    setComposerEl,
    setContentEl,
    onScroll,
    scrollToBottom,
    scrollToTurn,
    scrubToTurn,
    onFrameToggle,
  };
}
