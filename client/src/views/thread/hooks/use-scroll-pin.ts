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

/** Duration of animated transcript jumps (submit, settle fit, notch click,
 *  jump-to-bottom): brisker and more responsive than browser-native smooth scroll. */
const FAST_SCROLL_MS = 200;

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
  /** Whether the displayed chat currently has a live running turn. When a turn
   *  submits, the pane scrolls naturally to the bottom; when it settles, the
   *  pane fits the response (scrolling to the bottom if it fits, or stopping
   *  with the user message docked at the top if the response overflows). */
  busy?: boolean;
  /** Stable identifier (`eventId ?? key`) of the latest non-queued user turn. */
  lastUserTurnId?: string | null;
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
    busy = false,
    lastUserTurnId = null,
  } = input;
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
  const cancelScrollAnimRef = useRef<(() => void) | null>(null);

  const cancelScrollAnim = useCallback(() => {
    cancelScrollAnimRef.current?.();
    cancelScrollAnimRef.current = null;
  }, []);

  /** Animates `el.scrollTop` smoothly to `targetTop` in ~200ms (ease-out cubic),
   *  canceling immediately if the user touches the wheel, trackpad, or touch. */
  const animateScrollTo = useCallback(
    (el: HTMLDivElement, rawTargetTop: number, behavior: ScrollBehavior = "smooth") => {
      cancelScrollAnim();
      const maxScroll = Math.max(0, el.scrollHeight - el.clientHeight);
      const targetTop = Math.max(0, Math.min(maxScroll, Math.round(rawTargetTop)));
      const startTop = el.scrollTop;
      const delta = targetTop - startTop;
      if (Math.abs(delta) <= 2) return;
      const reduced = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches ?? false;
      if (behavior === "instant" || reduced) {
        el.scrollTop = targetTop;
        return;
      }
      let raf = 0;
      const start = performance.now();
      const stop = () => {
        if (raf) cancelAnimationFrame(raf);
        raf = 0;
        el.removeEventListener("wheel", stop);
        el.removeEventListener("touchstart", stop);
        el.removeEventListener("pointerdown", stop);
        if (cancelScrollAnimRef.current === stop) cancelScrollAnimRef.current = null;
      };
      cancelScrollAnimRef.current = stop;
      el.addEventListener("wheel", stop, { passive: true, once: true });
      el.addEventListener("touchstart", stop, { passive: true, once: true });
      el.addEventListener("pointerdown", stop, { passive: true, once: true });
      const step = (now: number) => {
        const t = Math.min(1, (now - start) / FAST_SCROLL_MS);
        const eased = 1 - (1 - t) ** 3;
        el.scrollTop = Math.round(startTop + delta * eased);
        if (t < 1) {
          raf = requestAnimationFrame(step);
        } else {
          stop();
        }
      };
      raf = requestAnimationFrame(step);
    },
    [cancelScrollAnim],
  );

  useLayoutEffect(() => {
    if (!composerEl) {
      setComposerH(0);
      return;
    }
    const ro = new ResizeObserver(() => setComposerH(composerEl.offsetHeight));
    ro.observe(composerEl);
    setComposerH(composerEl.offsetHeight);
    return () => ro.disconnect();
  }, [composerEl]);

  useEffect(
    () => () => {
      cancelScrollAnim();
      if (anchorGuardRafs.current[0]) cancelAnimationFrame(anchorGuardRafs.current[0]);
      if (anchorGuardRafs.current[1]) cancelAnimationFrame(anchorGuardRafs.current[1]);
    },
    [cancelScrollAnim],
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

  // Track turn lifecycle (submit -> working -> settle) per displayed chat so
  // submitting scrolls naturally to the bottom, and settling fits the final
  // response cleanly without snapping past the start of an overflowing answer.
  const prevTurnRef = useRef<{ chatId: string | null; busy: boolean; turnId: string | null }>({
    chatId: displayedChatId,
    busy,
    turnId: lastUserTurnId,
  });
  const settlingTurn = prevTurnRef.current.chatId === displayedChatId && prevTurnRef.current.busy && !busy;

  useLayoutEffect(() => {
    const prev = prevTurnRef.current;
    const sameChat = prev.chatId === displayedChatId;
    prevTurnRef.current = { chatId: displayedChatId, busy, turnId: lastUserTurnId };
    const el = pane.current;
    if (!el || !sameChat) return;

    // A newly submitted user turn: scroll briskly to the bottom so the new
    // message and live working indicator appear naturally above the composer.
    if (busy && lastUserTurnId !== null && lastUserTurnId !== prev.turnId) {
      if (contentElRef.current) lastObservedContentH.current = contentElRef.current.offsetHeight;
      stick.current = true;
      setAtBottom(true);
      animateScrollTo(el, el.scrollHeight, "smooth");
      return;
    }

    // Turn just settled with its final response: if the reader stayed at the
    // bottom waiting for it, glide briskly to fit the response — to the exact
    // bottom when it fits on screen, or stopping with the user message docked
    // 64px from the top (below the 44px floating liquid-glass header) when the
    // response overflows the viewport.
    if (prev.busy && !busy && lastUserTurnId !== null) {
      const wasFollowing = stick.current;
      if (contentElRef.current) lastObservedContentH.current = contentElRef.current.offsetHeight;
      stick.current = false;
      if (!wasFollowing) {
        const near = el.scrollHeight - el.scrollTop - el.clientHeight < 64;
        setAtBottom(near);
        return;
      }
      const escaped =
        typeof CSS !== "undefined" && typeof CSS.escape === "function" ? CSS.escape(lastUserTurnId) : lastUserTurnId;
      const node = el.querySelector<HTMLElement>(`[data-user-turn="${escaped}"]`);
      const maxScroll = Math.max(0, el.scrollHeight - el.clientHeight);
      const userTargetTop = node
        ? Math.max(
            0,
            Math.round(el.scrollTop + (node.getBoundingClientRect().top - el.getBoundingClientRect().top) - 64),
          )
        : maxScroll;
      const targetTop = Math.min(maxScroll, userTargetTop);
      animateScrollTo(el, targetTop, "smooth");
      const near = el.scrollHeight - targetTop - el.clientHeight < 64;
      setAtBottom(near);
    }
  }, [displayedChatId, busy, lastUserTurnId, pane, stick, setAtBottom, animateScrollTo]);

  // State-only height changes have no block change to trigger the observer.
  // Re-pin them explicitly; the observer covers the rest. Skip on the settle
  // frame so the fit-to-response scroll above owns scrollTop.
  useLayoutEffect(() => {
    if (!stick.current || anchorGuard.current || settlingTurn) return;
    const el = pane.current;
    if (el) el.scrollTop = el.scrollHeight;
    // The caller's repin keys are a dependency list of their own, spread in.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...repinKeys, composerH, displayedChatId]);

  // Geometry pin: observe the content column and the pane. The observer
  // catches late blocks (including OpenUI mounts), removed tail blocks,
  // window/sidebar/column resizes, and the mobile keyboard's visual-viewport
  // shrink. Writing `scrollTop` synchronously inside ResizeObserver updates
  // scroll before the browser paints, avoiding a 1-frame jump on reload.
  const empty = blocks.length === 0;
  useEffect(() => {
    const paneEl = pane.current;
    if (!paneEl || !contentEl) return;
    lastObservedContentH.current = contentEl.offsetHeight;
    let lastPaneH = paneEl.clientHeight;
    setPaneH(lastPaneH);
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
      if (!stick.current) {
        const near = paneEl.scrollHeight - paneEl.scrollTop - paneEl.clientHeight < 64;
        setAtBottom(near);
        return;
      }
      paneEl.scrollTop = paneEl.scrollHeight;
    };
    const observer = new ResizeObserver(pin);
    observer.observe(contentEl);
    observer.observe(paneEl);
    return () => {
      observer.disconnect();
    };
  }, [contentEl, displayedChatId, empty, setAtBottom]);

  const onScroll = useCallback(() => {
    const el = pane.current;
    if (!el) return;
    // near-bottom counts as bottom (sub-pixel/rounding slack)
    const near = el.scrollHeight - el.scrollTop - el.clientHeight < 64;
    stick.current = near;
    setAtBottom(near);
    if (!anchorGuard.current && el.scrollTop < nearTopThreshold(el)) onNearTop();
  }, [pane, stick, setAtBottom, onNearTop]);

  const scrollToBottom = useCallback(() => {
    const el = pane.current;
    if (!el) return;
    stick.current = true;
    setAtBottom(true);
    animateScrollTo(el, el.scrollHeight, "smooth");
  }, [pane, stick, setAtBottom, animateScrollTo]);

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
      const targetTop = Math.max(0, Math.round(el.scrollTop + (nodeTop - paneTop) - 64));
      animateScrollTo(el, targetTop, behavior);
      const near = el.scrollHeight - targetTop - el.clientHeight < 64;
      setAtBottom(near);
    },
    [pane, stick, setAtBottom, animateScrollTo],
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
      cancelScrollAnim();
      const nodes = Array.from(el.querySelectorAll<HTMLElement>("[data-user-turn]"));
      if (nodes.length === 0) return null;
      const paneTop = el.getBoundingClientRect().top;
      const maxScroll = Math.max(0, el.scrollHeight - el.clientHeight);
      const stops = nodes.map((node) =>
        Math.min(maxScroll, Math.max(0, el.scrollTop + (node.getBoundingClientRect().top - paneTop) - 64)),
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
    [pane, stick, setAtBottom, cancelScrollAnim],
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
