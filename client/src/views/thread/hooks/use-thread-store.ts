// The open thread's view state: the visible-thread store (blocks, window,
// navigation), the live turn's local input, scroll geometry and the
// thread-tree node the member socket pushes.
import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from "react";
import { toast } from "sonner";
import type { ChatTree } from "../../../lib/api/chats";
import { fetchThreadEventsPage } from "../../../lib/thread-events";
import { traceEvent } from "../../../lib/telemetry";
import { EARLIER_PAGE_SIZE } from "../mentions";
import type { NavigationEvent } from "../navigation";
import { pendingAfterFrame } from "../status";
import { createThreadViewStore } from "../thread-view-store";
import { captureEarlierAnchor, nearTopThreshold, type EarlierAnchor } from "./use-scroll-pin";

/** How long a first visit waits for the chat's tree facts after its state
 *  is in. The sync bracket sends the tree first, so this only bounds a
 *  bracket whose tree read failed; the header fills in when a later push
 *  lands. */
const TREE_WAIT_MS = 600;
/** A first visit that receives no ThreadState in this window asks for one
 *  more sync, then gives up and falls back to the old view instead of
 *  holding navigation forever. A dead socket (the reconnect case) is what
 *  the second window covers. */
const STATE_WAIT_MS = 5_000;

type ScrollMemory = { top: number; atBottom: boolean };

export function useThreadStore(
  chatId: string | null,
  onCancelPending?: (failedChatId: string, fallbackChatId: string | null) => void,
) {
  const [store] = useState(() => createThreadViewStore(chatId));
  const onCancelPendingRef = useRef(onCancelPending);
  onCancelPendingRef.current = onCancelPending;
  const view = useSyncExternalStore(store.subscribe, store.getSnapshot, store.getSnapshot);
  const [loadingEarlier, setLoadingEarlier] = useState(false);
  const loadingEarlierRef = useRef(false);
  const [prependVersion, setPrependVersion] = useState(0);
  /** Scroll geometry captured right before a prepend; the layout effect in
   *  the view restores the reader's position (the prepended blocks would
   *  otherwise push the view down by their height). */
  const earlierAnchor = useRef<EarlierAnchor | null>(null);
  // The context ring's revision: the displayed chat's newest applied seq.
  // Every chat's tree facts the socket pushed: the sync bracket of each
  // opened chat, then every change to its title, run status, parent or
  // flags. A repeat visit renders the cached facts at once.
  const childTreesRef = useRef(new Map<string, ChatTree>());
  const [childTrees, setChildTrees] = useState<Record<string, ChatTree>>({});
  // Cancellation-in-progress, per chat: a stop click flags the chat the
  // moment it lands so the composer's Stop button and the feed's shimmer
  // acknowledge it immediately. The server's stop is cooperative — the
  // runner observes the flag inside journaled steps — so the authoritative
  // generating=false push trails the click by the epilogue's round trips;
  // pruneStopping lifts the flag when that push lands, requestStop on a
  // rejected/failed stop.
  const [stopping, setStopping] = useState<Record<string, true>>({});
  // The local half of the composer's turn state: the chat this client sent
  // to whose own frame has not arrived yet. It is the only stored input —
  // `busy` derives from it plus the server's `generating` (see `busyFrom`),
  // so no handler has to clear a flag it did not set.
  const [pendingSend, setPendingSendState] = useState<string | null>(null);
  // Synchronous mirror: frame handlers retire a pending send before React
  // re-renders.
  const pendingSendRef = useRef<string | null>(null);
  // The id of the user message the pending send carries: a state that does
  // not show it yet predates the server's accept and says nothing about it.
  const pendingKeyRef = useRef<string | null>(null);
  const setSendPending = (chatId: string | null, source: string, key: string | null = null): void => {
    pendingKeyRef.current = chatId === null ? null : key;
    if (pendingSendRef.current === chatId) return;
    traceEvent("busy.pending", { chat: chatId ?? "-", source, action: chatId === null ? "clear" : "set" });
    pendingSendRef.current = chatId;
    setPendingSendState(chatId);
  };
  /** The server spoke for this chat about this send: its `generating` owns
   *  the turn now. `accepted` says whether the frame reflects the send. */
  const retireSendPending = (chatId: string, source: string, accepted: (key: string) => boolean): void => {
    if (pendingAfterFrame(pendingSendRef.current, chatId) !== null) return;
    const key = pendingKeyRef.current;
    if (key !== null && !accepted(key)) return;
    setSendPending(null, source);
  };

  // Sticky-scroll: while streaming, follow the generated text ONLY when the
  // pane is already at the bottom; scrolling up detaches into free scroll,
  // scrolling back to the last character re-attaches. The scroll handler
  // keeps `stick.current` truthful.
  const pane = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const [atBottom, setAtBottom] = useState(true);
  const loadSeq = useRef(0); // guards against stale chat switches landing last
  const openChatIdRef = useRef<string | null>(chatId);
  openChatIdRef.current = chatId;

  // Per-chat reading position: a revisit returns where the reader left,
  // and only a chat that was at the bottom pins to the bottom again.
  const scrollMemory = useRef(new Map<string, ScrollMemory>());
  const scrollRestoreRef = useRef<{ chatId: string | null; top: number; atBottom: boolean } | null>(null);
  const treeTimer = useRef<number | null>(null);
  const stateTimer = useRef<number | null>(null);
  const stateTimerTarget = useRef<string | null>(null);
  /** The pending chat that already asked for a second sync: one retry per
   *  open, then the toast. */
  const stateRetried = useRef<string | null>(null);
  /** The socket's resync, wired by the view that owns the socket. */
  const resyncRef = useRef<() => void>(() => {});

  const clearTreeTimer = () => {
    if (treeTimer.current !== null) {
      window.clearTimeout(treeTimer.current);
      treeTimer.current = null;
    }
  };

  const clearStateTimer = () => {
    if (stateTimer.current !== null) {
      window.clearTimeout(stateTimer.current);
      stateTimer.current = null;
    }
    stateTimerTarget.current = null;
    stateRetried.current = null;
  };

  /** Both windows spent: the thread never answered, so the view goes back
   *  to the chat it showed and the user is told. */
  const onStateWaitExpired = () => {
    stateTimer.current = null;
    stateTimerTarget.current = null;
    stateRetried.current = null;
    const nav = store.navigation();
    const failed = nav.pendingChatId;
    const fallback = nav.displayedChatId;
    toast.error("Thread did not load");
    dispatchNavRef.current({ type: "cancel" });
    if (failed !== null) onCancelPendingRef.current?.(failed, fallback);
  };

  const saveScroll = (cid: string | null) => {
    const el = pane.current;
    if (!el || cid === null) return;
    const near = el.scrollHeight - el.scrollTop - el.clientHeight < 64;
    scrollMemory.current.set(cid, { top: el.scrollTop, atBottom: near });
  };

  /** Applies one chat's pushed tree facts; a pending first visit to that
   *  chat may swap once its state is also in. */
  const applyChatTree = useCallback((tree: ChatTree) => {
    childTreesRef.current.set(tree.chat_id, tree);
    setChildTrees((prev) => ({ ...prev, [tree.chat_id]: tree }));
    dispatchNavRef.current({ type: "tree", chatId: tree.chat_id });
  }, []);

  /** Applies one navigation event to the store and runs its side effects:
   *  the swap's scroll restore and the wait timers. */
  const dispatchNav = (event: NavigationEvent) => {
    const decision = store.navigate(event);
    if (decision.swapTo !== undefined) {
      clearTreeTimer();
      clearStateTimer();
      const target = decision.swapTo;
      const memory = target === null ? undefined : scrollMemory.current.get(target);
      scrollRestoreRef.current = {
        chatId: target,
        top: memory?.top ?? 0,
        atBottom: memory?.atBottom ?? true,
      };
      return;
    }
    if (decision.state.pendingChatId !== null && !decision.state.stateReady) {
      const target = decision.state.pendingChatId;
      if (stateTimer.current === null || stateTimerTarget.current !== target) {
        clearStateTimer();
        if (stateRetried.current !== target) stateRetried.current = null;
        stateTimerTarget.current = target;
        stateTimer.current = window.setTimeout(() => {
          stateTimer.current = null;
          if (stateRetried.current !== target) {
            // The bracket may have died with its socket: ask again once
            // before telling the user the thread is gone.
            stateRetried.current = target;
            traceEvent("thread.sync_retry", { chat: target });
            resyncRef.current();
            stateTimerTarget.current = target;
            stateTimer.current = window.setTimeout(onStateWaitExpired, STATE_WAIT_MS);
            return;
          }
          stateTimerTarget.current = null;
          onStateWaitExpired();
        }, STATE_WAIT_MS);
      }
    } else {
      clearStateTimer();
    }
    if (decision.state.pendingChatId !== null && decision.state.stateReady && !decision.state.treeReady) {
      if (treeTimer.current === null) {
        const target = decision.state.pendingChatId;
        treeTimer.current = window.setTimeout(() => {
          treeTimer.current = null;
          dispatchNavRef.current({ type: "tree-timeout", chatId: target });
        }, TREE_WAIT_MS);
      }
    } else {
      clearTreeTimer();
    }
  };
  const dispatchNavRef = useRef(dispatchNav);
  dispatchNavRef.current = dispatchNav;

  /** Drops the pending target when its sync fails. The displayed chat stays. */
  const cancelPending = useCallback(
    (cid: string) => {
      const nav = store.navigation();
      if (nav.pendingChatId === cid) {
        const fallback = nav.displayedChatId;
        dispatchNavRef.current({ type: "cancel" });
        onCancelPendingRef.current?.(cid, fallback);
      }
    },
    [store],
  );

  /** A ThreadState reached the reducer: the pending target can swap once its
   *  tree is also in. */
  const onThreadStateApplied = useCallback(
    (cid: string) => {
      store.markSynced(cid);
      dispatchNavRef.current({ type: "state", chatId: cid });
    },
    [store],
  );

  /** Loads the page before the displayed view's oldest loaded event. */
  const earlierController = useRef<AbortController | null>(null);
  const continueEarlierRaf = useRef<number>(0);
  const cancelEarlierLoad = useCallback(() => {
    if (continueEarlierRaf.current) {
      cancelAnimationFrame(continueEarlierRaf.current);
      continueEarlierRaf.current = 0;
    }
    if (earlierController.current) {
      earlierController.current.abort();
      earlierController.current = null;
    }
    loadingEarlierRef.current = false;
    setLoadingEarlier(false);
    earlierAnchor.current = null;
  }, []);
  const loadEarlier = useCallback(async () => {
    const before = store.getSnapshot();
    const cid = before.displayedChatId;
    if (!cid || before.pendingChatId !== null || loadingEarlierRef.current || !before.hasMore) return;
    if (before.oldestSeq < 0) return;
    if (continueEarlierRaf.current) {
      cancelAnimationFrame(continueEarlierRaf.current);
      continueEarlierRaf.current = 0;
    }
    loadingEarlierRef.current = true;
    setLoadingEarlier(true);
    const controller = new AbortController();
    earlierController.current = controller;
    let shouldContinue = false;
    try {
      const page = await fetchThreadEventsPage(cid, before.oldestSeq, EARLIER_PAGE_SIZE, controller.signal);
      const now = store.getSnapshot();
      if (
        cid !== now.displayedChatId ||
        now.pendingChatId !== null ||
        now.oldestSeq !== before.oldestSeq ||
        controller.signal.aborted
      ) {
        return;
      }
      // Capture the scroll anchor right before committing the prepend, not
      // before the network request: the reader keeps scrolling while the
      // page is in flight.
      const el = pane.current;
      earlierAnchor.current = el ? captureEarlierAnchor(el, cid) : null;
      const after = store.mutate((r) => r.prependEvents(cid, page.events, page.has_more));
      setPrependVersion((v) => v + 1);
      shouldContinue = page.has_more && page.events.length > 0 && after.oldestSeq < before.oldestSeq;
    } catch {
      if (!controller.signal.aborted) toast.error("Could not load earlier messages");
    } finally {
      if (earlierController.current === controller) {
        earlierController.current = null;
        loadingEarlierRef.current = false;
        setLoadingEarlier(false);
      }
    }
    if (shouldContinue) {
      // A page of collapsed tool calls can add zero visible height, leaving
      // the reader still in the top zone with no scroll event to trigger the
      // next page. Re-check once layout settles.
      continueEarlierRaf.current = requestAnimationFrame(() => {
        continueEarlierRaf.current = 0;
        const el = pane.current;
        if (!el) return;
        const snap = store.getSnapshot();
        if (snap.displayedChatId !== cid || snap.pendingChatId !== null || !snap.hasMore) return;
        if (el.scrollTop < nearTopThreshold(el)) void loadEarlier();
      });
    }
  }, [store]);
  useEffect(
    () => () => {
      if (continueEarlierRaf.current) cancelAnimationFrame(continueEarlierRaf.current);
      earlierController.current?.abort();
      clearTreeTimer();
      clearStateTimer();
    },
    [],
  );

  /** Opens a chat: a cached (synced) view swaps at once, a first visit keeps
   *  the old view until its state and child tree are in. The route chat is
   *  always the reducer's current view, so the socket buffers its state
   *  while the old view stays visible. */
  const openForChat = (cid: string | null) => {
    loadSeq.current++;
    const nav = store.navigation();
    if (cid === nav.displayedChatId && nav.pendingChatId === null) return;
    cancelEarlierLoad();
    // Navigation never touches the turn state: `busy` derives from the open
    // chat id, so the target's own frame decides and the old chat's turn
    // cannot leak into it.
    saveScroll(nav.displayedChatId);
    const opened = store.mutate((r) => r.open(cid));
    dispatchNavRef.current({
      type: "open",
      chatId: cid,
      cached: opened.synced,
      treeKnown: cid !== null && childTreesRef.current.has(cid),
    });
  };

  const displayedChatId = view.displayedChatId;
  const childTree = displayedChatId !== null ? (childTrees[displayedChatId] ?? null) : null;

  return {
    store,
    view,
    loadingEarlier,
    prependVersion,
    earlierAnchor,
    onThreadStateApplied,
    childTree,
    childTrees,
    applyChatTree,
    stopping,
    setStopping,
    pendingSend,
    pendingSendRef,
    setSendPending,
    retireSendPending,
    pane,
    stick,
    atBottom,
    setAtBottom,
    loadSeq,
    openChatIdRef,
    scrollRestoreRef,
    loadEarlier,
    openForChat,
    cancelPending,
    resyncRef,
  };
}

/** What one thread view holds: its store, view snapshot and callbacks. */
export type ThreadStoreHandle = ReturnType<typeof useThreadStore>;
