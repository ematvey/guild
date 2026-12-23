// @vitest-environment happy-dom
// Scroll anchoring and older-page history loading: verifies that prepending
// older thread events locks the reader's current visual position without
// snapping back to pre-fetch offsets, handles remounted/empty pages, aborts
// cleanly on chat switch, and chains through zero-height pages.
import { useRef, useState } from "react";
import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ThreadEventRow, ThreadEventsPage } from "../../../lib/thread-events";
import * as threadEvents from "../../../lib/thread-events";
import { captureEarlierAnchor, nearTopThreshold, useScrollPin, type EarlierAnchor } from "./use-scroll-pin";
import { useThreadStore } from "./use-thread-store";

const CHAT_A = "chat-a";
const CHAT_B = "chat-b";

function userRow(chatId: string, seq: number, content: string): ThreadEventRow {
  return {
    id: `${chatId}-e${seq}`,
    chat_id: chatId,
    seq,
    event: { type: "user_message", content, attachments: [] },
    created_at: "2026-10-15T12:00:00.000Z",
  };
}

function toolRow(chatId: string, seq: number, callId: string): ThreadEventRow {
  return {
    id: `${chatId}-e${seq}`,
    chat_id: chatId,
    seq,
    event: {
      type: "assistant_message",
      blocks: [{ type: "tool_call", id: callId, name: "sh", arguments: "{}" }],
      turn: 1,
      step: 0,
      model: "test-model",
      usage: { tokens_in: 0, tokens_out: 0, cost_usd: 0 },
    },
    created_at: "2026-10-15T12:00:01.000Z",
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

class FakeResizeObserver {
  static instances: FakeResizeObserver[] = [];
  readonly observed = new Set<Element>();
  constructor(private readonly cb: ResizeObserverCallback) {
    FakeResizeObserver.instances.push(this);
  }
  observe(el: Element) {
    this.observed.add(el);
    // Spec behavior: ResizeObserver delivers an initial notification on observe.
    this.cb([], this as unknown as ResizeObserver);
  }
  unobserve(el: Element) {
    this.observed.delete(el);
  }
  disconnect() {
    this.observed.clear();
  }
  trigger() {
    this.cb([], this as unknown as ResizeObserver);
  }
}

function makeScrollPane(initial: { scrollHeight: number; clientHeight: number; scrollTop: number }) {
  const pane = document.createElement("div");
  const content = document.createElement("div");
  pane.appendChild(content);
  let scrollHeight = initial.scrollHeight;
  let clientHeight = initial.clientHeight;
  let contentOffsetH = initial.scrollHeight;
  Object.defineProperty(pane, "scrollHeight", {
    configurable: true,
    get: () => scrollHeight,
  });
  Object.defineProperty(pane, "clientHeight", {
    configurable: true,
    get: () => clientHeight,
  });
  Object.defineProperty(content, "offsetHeight", {
    configurable: true,
    get: () => contentOffsetH,
  });
  pane.scrollTop = initial.scrollTop;
  document.body.appendChild(pane);
  return {
    pane,
    content,
    setGeometry(next: Partial<{ scrollHeight: number; clientHeight: number; contentOffsetH: number }>) {
      if (next.scrollHeight !== undefined) scrollHeight = next.scrollHeight;
      if (next.clientHeight !== undefined) clientHeight = next.clientHeight;
      if (next.contentOffsetH !== undefined) contentOffsetH = next.contentOffsetH;
    },
  };
}

function setRect(el: Element, top: number, height: number) {
  el.getBoundingClientRect = () =>
    ({
      top,
      bottom: top + height,
      left: 0,
      right: 600,
      width: 600,
      height,
      x: 0,
      y: top,
      toJSON: () => ({}),
    }) as DOMRect;
}

describe("useScrollPin and older-page history loading", () => {
  const origRO = globalThis.ResizeObserver;
  const origRAF = globalThis.requestAnimationFrame;
  const origCAF = globalThis.cancelAnimationFrame;
  let rafQueue: Array<{ id: number; cb: FrameRequestCallback }> = [];
  let nextRafId = 1;

  function flushRaf() {
    const batch = rafQueue;
    rafQueue = [];
    for (const item of batch) item.cb(performance.now());
  }

  beforeEach(() => {
    FakeResizeObserver.instances = [];
    rafQueue = [];
    nextRafId = 1;
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver;
    globalThis.requestAnimationFrame = (cb: FrameRequestCallback) => {
      const id = nextRafId++;
      rafQueue.push({ id, cb });
      return id;
    };
    globalThis.cancelAnimationFrame = (id: number) => {
      rafQueue = rafQueue.filter((item) => item.id !== id);
    };
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = "";
    globalThis.ResizeObserver = origRO;
    globalThis.requestAnimationFrame = origRAF;
    globalThis.cancelAnimationFrame = origCAF;
  });

  it("captures the scroll anchor after the fetch resolves so mid-flight scrolling never snaps back", async () => {
    const pending = deferred<ThreadEventsPage>();
    vi.spyOn(threadEvents, "fetchThreadEventsPage").mockReturnValueOnce(pending.promise);

    const dom = makeScrollPane({ scrollHeight: 2000, clientHeight: 600, scrollTop: 350 });

    const { result } = renderHook(() => {
      const thread = useThreadStore(CHAT_A);
      // Simulate real DOM layout growth during React render when prepended blocks arrive.
      if (thread.view.blocks.length >= 2) {
        dom.setGeometry({ scrollHeight: 2160, contentOffsetH: 2160 });
      }
      const scroll = useScrollPin({
        pane: thread.pane,
        stick: thread.stick,
        setAtBottom: thread.setAtBottom,
        scrollRestoreRef: thread.scrollRestoreRef,
        earlierAnchor: thread.earlierAnchor,
        prependVersion: thread.prependVersion,
        displayedChatId: thread.view.displayedChatId,
        blocks: thread.view.blocks,
        repinKeys: [thread.view.hasMore],
        onNearTop: () => void thread.loadEarlier(),
      });
      return { thread, scroll };
    });

    // Attach the scroll pane and open CHAT_A with hasMore=true.
    result.current.thread.pane.current = dom.pane;
    act(() => {
      result.current.scroll.setContentEl(dom.content);
      result.current.thread.openForChat(CHAT_A);
      result.current.thread.applyChatTree({
        chat_id: CHAT_A,
        title: "Test",
        parent_chat_id: null,
        type: "user",
      } as never);
      result.current.thread.store.mutate((r) =>
        r.applyState({
          type: "thread_state",
          chat_id: CHAT_A,
          seq: 200,
          events: [userRow(CHAT_A, 150, "tail")],
          text: "",
          thinking: "",
          generating: false,
          has_more_events: true,
        }),
      );
      result.current.thread.onThreadStateApplied(CHAT_A);
    });

    // Reader scrolls up into the prefetch zone (scrollTop = 350 < 400).
    dom.pane.scrollTop = 350;
    act(() => {
      result.current.scroll.onScroll();
    });
    expect(result.current.thread.loadingEarlier).toBe(true);

    // While the network request is in flight, the reader keeps scrolling up to scrollTop = 20.
    dom.pane.scrollTop = 20;

    // The older page arrives and adds 160px above the viewport during render.
    await act(async () => {
      pending.resolve({ events: [userRow(CHAT_A, 100, "earlier")], has_more: false });
      await pending.promise;
    });

    // Scroll position must anchor from 20 (+160 = 180), NOT snap back to 350 (+160 = 510).
    expect(dom.pane.scrollTop).toBe(180);
    expect(result.current.thread.loadingEarlier).toBe(false);
    expect(result.current.thread.earlierAnchor.current).toBeNull();
  });

  it("locks onto the first surviving visible DOM entry, ignoring height changes below", () => {
    const dom = makeScrollPane({ scrollHeight: 2000, clientHeight: 600, scrollTop: 100 });
    setRect(dom.pane, 0, 600);

    const loader = document.createElement("div");
    loader.setAttribute("data-earlier-loader", "");
    setRect(loader, -40, 56);
    dom.content.appendChild(loader);

    const workRow = document.createElement("div");
    setRect(workRow, 24, 36);
    dom.content.appendChild(workRow);

    const answer = document.createElement("div");
    setRect(answer, 84, 1500);
    dom.content.appendChild(answer);

    const { result, rerender } = renderHook(
      ({ blocks, version }: { blocks: { kind: "text"; text: string; key: string }[]; version: number }) => {
        const pane = useRef<HTMLDivElement | null>(dom.pane);
        const stick = useRef(false);
        const [, setAtBottom] = useState(false);
        const scrollRestoreRef = useRef<{ chatId: string | null; top: number; atBottom: boolean } | null>(null);
        const earlierAnchor = useRef<EarlierAnchor | null>(null);
        const scroll = useScrollPin({
          pane,
          stick,
          setAtBottom,
          scrollRestoreRef,
          earlierAnchor,
          prependVersion: version,
          displayedChatId: CHAT_A,
          blocks,
          repinKeys: [],
          onNearTop: () => {},
        });
        return { earlierAnchor, scroll };
      },
      { initialProps: { blocks: [{ kind: "text" as const, text: "answer", key: "2:0" }], version: 0 } },
    );

    // Capture anchor right before prepend: skips loader, captures workRow and answer.
    const captured = captureEarlierAnchor(dom.pane, CHAT_A);
    expect(captured.entries?.map((e) => e.node)).toEqual([workRow, answer]);
    result.current.earlierAnchor.current = captured;

    // Simulate prepend:
    // - workRow remounts (detached)
    // - loader unmounts (-56px) and user bubble prepends (+120px) => answer moves down by +64px
    // - content BELOW answer grows by +500px (should NOT affect scrollTop!)
    workRow.remove();
    loader.remove();
    setRect(answer, 84 + 64, 2000);
    dom.setGeometry({ scrollHeight: 2564, contentOffsetH: 2564 });

    act(() => {
      rerender({
        blocks: [
          { kind: "text" as const, text: "older", key: "1:0" },
          { kind: "text" as const, text: "answer", key: "2:0" },
        ],
        version: 1,
      });
    });

    // Adjusted by exact +64px (not +564px from scrollHeight growth below).
    expect(dom.pane.scrollTop).toBe(164);
  });

  it("applies and clears earlierAnchor even when the final page returns 0 events and only removes the loader", async () => {
    vi.spyOn(threadEvents, "fetchThreadEventsPage").mockResolvedValueOnce({ events: [], has_more: false });

    const dom = makeScrollPane({ scrollHeight: 2000, clientHeight: 600, scrollTop: 120 });

    const { result } = renderHook(() => {
      const thread = useThreadStore(CHAT_A);
      // Simulate the 56px "Load earlier messages" row unmounting when hasMore flips false.
      if (thread.view.displayedChatId === CHAT_A && !thread.view.hasMore) {
        dom.setGeometry({ scrollHeight: 1944, contentOffsetH: 1944 });
      }
      const scroll = useScrollPin({
        pane: thread.pane,
        stick: thread.stick,
        setAtBottom: thread.setAtBottom,
        scrollRestoreRef: thread.scrollRestoreRef,
        earlierAnchor: thread.earlierAnchor,
        prependVersion: thread.prependVersion,
        displayedChatId: thread.view.displayedChatId,
        blocks: thread.view.blocks,
        repinKeys: [thread.view.hasMore],
        onNearTop: () => void thread.loadEarlier(),
      });
      return { thread, scroll };
    });

    result.current.thread.pane.current = dom.pane;
    act(() => {
      result.current.scroll.setContentEl(dom.content);
      result.current.thread.openForChat(CHAT_A);
      result.current.thread.applyChatTree({
        chat_id: CHAT_A,
        title: "Test",
        parent_chat_id: null,
        type: "user",
      } as never);
      result.current.thread.store.mutate((r) =>
        r.applyState({
          type: "thread_state",
          chat_id: CHAT_A,
          seq: 200,
          events: [userRow(CHAT_A, 150, "tail")],
          text: "",
          thinking: "",
          generating: false,
          has_more_events: true,
        }),
      );
      result.current.thread.onThreadStateApplied(CHAT_A);
    });

    dom.pane.scrollTop = 120;
    const blocksBefore = result.current.thread.view.blocks;

    // Loader button (-56px) unmounts when has_more becomes false, while blocks stay identical.
    await act(async () => {
      await result.current.thread.loadEarlier();
    });

    expect(result.current.thread.view.blocks).toBe(blocksBefore);
    expect(result.current.thread.view.hasMore).toBe(false);
    expect(dom.pane.scrollTop).toBe(64);
    expect(result.current.thread.earlierAnchor.current).toBeNull();
  });

  it("aborts in-flight earlier-page load and clears loadingEarlier when switching chats", async () => {
    let capturedSignal: AbortSignal | undefined;
    const pending = deferred<ThreadEventsPage>();
    vi.spyOn(threadEvents, "fetchThreadEventsPage").mockImplementationOnce((_cid, _before, _limit, signal) => {
      capturedSignal = signal;
      return pending.promise;
    });

    const { result } = renderHook(() => useThreadStore(CHAT_A));

    act(() => {
      result.current.openForChat(CHAT_A);
      result.current.applyChatTree({ chat_id: CHAT_A, title: "A", parent_chat_id: null, type: "user" } as never);
      result.current.store.mutate((r) =>
        r.applyState({
          type: "thread_state",
          chat_id: CHAT_A,
          seq: 200,
          events: [userRow(CHAT_A, 150, "a")],
          text: "",
          thinking: "",
          generating: false,
          has_more_events: true,
        }),
      );
      result.current.onThreadStateApplied(CHAT_A);
    });

    act(() => {
      void result.current.loadEarlier();
    });
    expect(result.current.loadingEarlier).toBe(true);
    expect(capturedSignal?.aborted).toBe(false);

    // Switch to CHAT_B before CHAT_A's request resolves.
    act(() => {
      result.current.openForChat(CHAT_B);
    });
    expect(capturedSignal?.aborted).toBe(true);
    expect(result.current.loadingEarlier).toBe(false);
    expect(result.current.earlierAnchor.current).toBeNull();
  });

  it("auto-continues loading when a page of collapsed tool calls leaves the reader near the top", async () => {
    const fetchSpy = vi
      .spyOn(threadEvents, "fetchThreadEventsPage")
      .mockResolvedValueOnce({ events: [toolRow(CHAT_A, 100, "call-2")], has_more: true })
      .mockResolvedValueOnce({ events: [userRow(CHAT_A, 50, "initial prompt")], has_more: false });

    const dom = makeScrollPane({ scrollHeight: 2000, clientHeight: 600, scrollTop: 50 });

    const { result } = renderHook(() => {
      const thread = useThreadStore(CHAT_A);
      const scroll = useScrollPin({
        pane: thread.pane,
        stick: thread.stick,
        setAtBottom: thread.setAtBottom,
        scrollRestoreRef: thread.scrollRestoreRef,
        earlierAnchor: thread.earlierAnchor,
        prependVersion: thread.prependVersion,
        displayedChatId: thread.view.displayedChatId,
        blocks: thread.view.blocks,
        repinKeys: [thread.view.hasMore],
        onNearTop: () => void thread.loadEarlier(),
      });
      return { thread, scroll };
    });

    result.current.thread.pane.current = dom.pane;
    act(() => {
      result.current.scroll.setContentEl(dom.content);
      result.current.thread.openForChat(CHAT_A);
      result.current.thread.applyChatTree({
        chat_id: CHAT_A,
        title: "Test",
        parent_chat_id: null,
        type: "user",
      } as never);
      result.current.thread.store.mutate((r) =>
        r.applyState({
          type: "thread_state",
          chat_id: CHAT_A,
          seq: 200,
          events: [toolRow(CHAT_A, 150, "call-3")],
          text: "",
          thinking: "",
          generating: false,
          has_more_events: true,
        }),
      );
      result.current.thread.onThreadStateApplied(CHAT_A);
    });

    dom.pane.scrollTop = 50;
    expect(nearTopThreshold(dom.pane)).toBeGreaterThanOrEqual(400);

    // Page 1 loads tool calls that add 0px of visible height; scrollTop stays 50.
    await act(async () => {
      await result.current.thread.loadEarlier();
    });
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    // Next rAF sees scrollTop (50) < threshold and hasMore=true, so it chains Page 2.
    await act(async () => {
      flushRaf();
      await Promise.resolve();
    });
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    expect(result.current.thread.view.hasMore).toBe(false);
    expect(result.current.thread.view.oldestSeq).toBe(50);
  });

  it("does not let ResizeObserver snap to bottom on initial observe or during an older-page prepend", () => {
    const dom = makeScrollPane({ scrollHeight: 900, clientHeight: 600, scrollTop: 280 });

    const { result, rerender } = renderHook(
      ({ blocks, version }: { blocks: { kind: "text"; text: string; key: string }[]; version: number }) => {
        const pane = useRef<HTMLDivElement | null>(dom.pane);
        const stick = useRef(true);
        const [, setAtBottom] = useState(true);
        const scrollRestoreRef = useRef<{ chatId: string | null; top: number; atBottom: boolean } | null>(null);
        const earlierAnchor = useRef<EarlierAnchor | null>(null);
        const scroll = useScrollPin({
          pane,
          stick,
          setAtBottom,
          scrollRestoreRef,
          earlierAnchor,
          prependVersion: version,
          displayedChatId: CHAT_A,
          blocks,
          repinKeys: [],
          onNearTop: () => {},
        });
        return { stick, earlierAnchor, scroll };
      },
      { initialProps: { blocks: [{ kind: "text" as const, text: "a", key: "2:0" }], version: 0 } },
    );

    act(() => {
      result.current.scroll.setContentEl(dom.content);
    });

    // Reader nudged slightly up (still within 64px of bottom so stick=true);
    // initial observe() callback had no real height change and must not snap back.
    dom.pane.scrollTop = 270;
    act(() => {
      flushRaf();
    });
    expect(dom.pane.scrollTop).toBe(270);

    // Prepend adds 400px while stick=true: anchor moves scrollTop by +400 -> 670,
    // and ResizeObserver firing after the first rAF must not yank scrollTop to scrollHeight (1300).
    result.current.earlierAnchor.current = { chatId: CHAT_A, height: 900, top: 270 };
    dom.setGeometry({ scrollHeight: 1300, contentOffsetH: 1300 });
    act(() => {
      rerender({
        blocks: [
          { kind: "text" as const, text: "old", key: "1:0" },
          { kind: "text" as const, text: "a", key: "2:0" },
        ],
        version: 1,
      });
    });
    expect(dom.pane.scrollTop).toBe(670);

    // First rAF + ResizeObserver firing in the same frame must keep scrollTop at 670.
    act(() => {
      flushRaf();
      for (const ro of FakeResizeObserver.instances) ro.trigger();
      flushRaf();
    });
    expect(dom.pane.scrollTop).toBe(670);
  });

  it("scrolls to bottom on submit, fits short answers at exact height, and docks overflowing answers at the user turn", () => {
    let now = 1000;
    const nowSpy = vi.spyOn(performance, "now").mockImplementation(() => now);
    const finishScrollAnim = () => {
      now += 300;
      let guard = 0;
      while (rafQueue.length > 0 && guard < 10) {
        guard += 1;
        flushRaf();
      }
    };

    try {
      const dom = makeScrollPane({ scrollHeight: 1600, clientHeight: 600, scrollTop: 1000 });
      setRect(dom.pane, 100, 600);

      const turnNode1 = document.createElement("div");
      turnNode1.setAttribute("data-user-turn", "u1");
      setRect(turnNode1, -836, 60); // absolute stop: 1000 + (-836 - 100) - 64 = 0
      dom.content.appendChild(turnNode1);

      const turnNode2 = document.createElement("div");
      turnNode2.setAttribute("data-user-turn", "u2");
      setRect(turnNode2, 564, 60); // near bottom: 1000 + (564 - 100) - 64 = 1400
      dom.content.appendChild(turnNode2);

      const { result, rerender } = renderHook(
        ({ busy, turnId }: { busy: boolean; turnId: string | null }) => {
          const pane = useRef<HTMLDivElement | null>(dom.pane);
          const stick = useRef(true);
          const [atBottom, setAtBottom] = useState(true);
          const scrollRestoreRef = useRef<{ chatId: string | null; top: number; atBottom: boolean } | null>(null);
          const earlierAnchor = useRef<EarlierAnchor | null>(null);
          const scroll = useScrollPin({
            pane,
            stick,
            setAtBottom,
            scrollRestoreRef,
            earlierAnchor,
            displayedChatId: CHAT_A,
            blocks: [{ kind: "user", text: "hi", key: "u2" }],
            repinKeys: [],
            onNearTop: () => {},
            busy,
            lastUserTurnId: turnId,
          });
          return { stick, atBottom, scroll };
        },
        { initialProps: { busy: false, turnId: "u1" as string | null } },
      );

      act(() => {
        result.current.scroll.setContentEl(dom.content);
      });

      // 1. User submits u2: animates briskly to bottom (maxScroll = 1080).
      dom.setGeometry({ scrollHeight: 1680, contentOffsetH: 1680 });
      act(() => {
        rerender({ busy: true, turnId: "u2" });
      });
      act(() => {
        finishScrollAnim();
      });
      expect(dom.pane.scrollTop).toBe(1080);

      // 2. Short answer arrives (+140px -> scrollHeight 1820, maxScroll = 1220 < userTargetTop 1400):
      //    glides ONLY up to maxScroll (1220), keeping prior context visible above u2!
      setRect(turnNode2, 484, 60); // 1080 + (484 - 100) - 64 = 1400
      dom.setGeometry({ scrollHeight: 1820, contentOffsetH: 1820 });
      act(() => {
        rerender({ busy: false, turnId: "u2" });
      });
      act(() => {
        finishScrollAnim();
      });
      expect(dom.pane.scrollTop).toBe(1220);
      expect(result.current.atBottom).toBe(true);

      // 3. Submit u3, then a LONG overflowing answer arrives (+1400px -> maxScroll 2820 > userTargetTop 1800):
      //    glides up until u3 docks at top (1800) and STOPS there, with atBottom=false!
      const turnNode3 = document.createElement("div");
      turnNode3.setAttribute("data-user-turn", "u3");
      dom.content.appendChild(turnNode3);
      result.current.stick.current = true;
      dom.setGeometry({ scrollHeight: 1920, contentOffsetH: 1920 });
      act(() => {
        rerender({ busy: true, turnId: "u3" });
      });
      act(() => {
        finishScrollAnim();
      });
      expect(dom.pane.scrollTop).toBe(1320);

      setRect(turnNode3, 644, 60); // 1320 + (644 - 100) - 64 = 1800
      dom.setGeometry({ scrollHeight: 3420, contentOffsetH: 3420 }); // maxScroll = 2820
      act(() => {
        rerender({ busy: false, turnId: "u3" });
      });
      act(() => {
        finishScrollAnim();
      });
      expect(dom.pane.scrollTop).toBe(1800);
      expect(result.current.atBottom).toBe(false);

      // ResizeObserver firing right after settle must NOT yank scrollTop to bottom.
      act(() => {
        for (const ro of FakeResizeObserver.instances) ro.trigger();
        flushRaf();
      });
      expect(dom.pane.scrollTop).toBe(1800);

      // 4. Continuous rail scrubbing interpolates smoothly between turns and to maxScroll.
      setRect(turnNode1, -1636, 60); // stop 0: 1800 + (-1636 - 100) - 64 = 0
      setRect(turnNode2, -236, 60); // stop 1: 1800 + (-236 - 100) - 64 = 1400
      setRect(turnNode3, 164, 60); // stop 2: 1800 + (164 - 100) - 64 = 1800
      let hit: string | null = null;
      act(() => {
        hit = result.current.scroll.scrubToTurn(0.5);
      });
      expect(dom.pane.scrollTop).toBe(700);
      expect(hit).toBe("u2");
    } finally {
      nowSpy.mockRestore();
    }
  });
});
