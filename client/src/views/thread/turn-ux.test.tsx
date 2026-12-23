// @vitest-environment happy-dom
// Interactive tests for the chat output UX: phase-in reveal when a live turn
// settles, and clicking/hovering the left-side TurnRail to jump between turns.
import { createRef } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render } from "@testing-library/react";
import type { RenderBlock } from "../../lib/thread-reducer";
import { ThreadPane } from "./thread-pane";
import { TurnRail, type TurnRailItem } from "./components/TurnRail";

afterEach(cleanup);

describe("ThreadPane phase-in reveal", () => {
  const turnBlocks: RenderBlock[] = [
    { kind: "user", text: "Explain staging", key: "u1", ts: "2026-10-15T12:00:00.000Z" },
    { kind: "text", text: "checking...", key: "x1", ts: "2026-10-15T12:00:01.000Z" },
    {
      kind: "tool",
      text: "",
      key: "t1",
      ts: "2026-10-15T12:00:02.000Z",
      tool: {
        callId: "c1",
        name: "sh",
        args: "",
        executor: "server",
        status: "done",
        ts: "2026-10-15T12:00:02.000Z",
        endTs: "2026-10-15T12:00:04.000Z",
      },
    },
    { kind: "text", text: "Here is the final answer.", key: "x2", ts: "2026-10-15T12:00:05.000Z" },
  ];

  const baseProps = {
    blocks: turnBlocks,
    loading: false,
    viewChatId: "chat-1",
    navigating: false,
    hasMore: false,
    loadingEarlier: false,
    onLoadEarlier: () => {},
    compacting: false,
    phase: "working" as const,
    phaseStartedAt: null,
    stopping: {},
    subagentNodes: [],
    originLink: null,
    onOpenChat: () => {},
    onOpenChildChat: () => {},
    scroll: {
      pane: createRef<HTMLDivElement>(),
      onScroll: () => {},
      setContentEl: () => {},
      composerH: 100,
      paneH: 800,
      onFrameToggle: () => {},
      atBottom: true,
      scrollToBottom: () => {},
    },
  };

  it("hides streaming prose while busy, starts curtain reveal at opacity 0 on frame 0, and clears mask on finish", () => {
    const rafQueue: FrameRequestCallback[] = [];
    const origRaf = globalThis.requestAnimationFrame;
    const origCaf = globalThis.cancelAnimationFrame;
    const nowSpy = vi.spyOn(performance, "now").mockReturnValue(1000);
    globalThis.requestAnimationFrame = (cb) => {
      rafQueue.push(cb);
      return rafQueue.length;
    };
    globalThis.cancelAnimationFrame = () => {};

    try {
      const { container, rerender } = render(<ThreadPane {...baseProps} busy />);

      expect(container.textContent).not.toContain("Here is the final answer.");
      expect(container.querySelector('[data-agent-reveal="true"]')).toBeNull();

      rerender(<ThreadPane {...baseProps} busy={false} phase={null} />);

      expect(container.textContent).toContain("Here is the final answer.");
      const revealed = container.querySelector<HTMLElement>('[data-agent-reveal="true"]');
      expect(revealed).not.toBeNull();
      // Hidden synchronously on frame 0 before the first rAF tick.
      expect(revealed?.style.opacity).toBe("0");
      expect(revealed?.style.maskImage).toContain("linear-gradient");

      // Advance past completion: mask and opacity inline styles clear cleanly.
      nowSpy.mockReturnValue(2500);
      while (rafQueue.length > 0) {
        const cb = rafQueue.shift()!;
        cb(2500);
      }
      expect(revealed?.style.opacity).toBe("");
      expect(revealed?.style.maskImage).toBe("");
    } finally {
      nowSpy.mockRestore();
      globalThis.requestAnimationFrame = origRaf;
      globalThis.cancelAnimationFrame = origCaf;
    }
  });

  it("does not trigger phase-in reveal when opening an already-settled thread", () => {
    const { container } = render(<ThreadPane {...baseProps} busy={false} phase={null} />);
    expect(container.textContent).toContain("Here is the final answer.");
    expect(container.querySelector('[data-agent-reveal="true"]')).toBeNull();
  });

  it("keeps turn containers mounted when the server echoes the user message or a new turn starts", () => {
    const turn1: RenderBlock[] = [
      { kind: "user", text: "First prompt", key: "1:0", eventId: "evt-1", ts: "2026-10-15T12:00:00.000Z" },
      { kind: "text", text: "Large previous response", key: "2:0", ts: "2026-10-15T12:00:05.000Z" },
    ];
    const optimisticTurn2: RenderBlock = {
      kind: "user",
      text: "Follow up",
      key: "cmd-2",
      eventId: "cmd-2",
      pending: true,
      ts: "2026-10-15T12:01:00.000Z",
    };
    const echoedTurn2: RenderBlock = {
      kind: "user",
      text: "Follow up",
      key: "3:0",
      eventId: "cmd-2",
      ts: "2026-10-15T12:01:00.000Z",
    };

    const { container, rerender } = render(<ThreadPane {...baseProps} blocks={turn1} busy={false} phase={null} />);
    const turn1Section = container.querySelector('[data-turn-section="evt-1"]');
    expect(turn1Section).not.toBeNull();

    // Submit turn 2 optimistically: turn 1 stays the exact same DOM node, turn 2 mounts cleanly.
    rerender(<ThreadPane {...baseProps} blocks={[...turn1, optimisticTurn2]} busy phase="working" />);
    expect(container.querySelector('[data-turn-section="evt-1"]')).toBe(turn1Section);
    const turn2Section = container.querySelector('[data-turn-section="cmd-2"]');
    expect(turn2Section).not.toBeNull();

    // Server echoes turn 2 (`key` changes from "cmd-2" to "3:0", `eventId` stays "cmd-2"):
    // turn 2 container stays the exact same DOM node with zero remount.
    rerender(<ThreadPane {...baseProps} blocks={[...turn1, echoedTurn2]} busy phase="working" />);
    expect(container.querySelector('[data-turn-section="cmd-2"]')).toBe(turn2Section);
  });
});

describe("TurnRail", () => {
  const yesterday = new Date(Date.now() - 86_400_000 * 2).toISOString();
  const today = new Date().toISOString();
  const items: TurnRailItem[] = [
    { key: "u1", index: 1, preview: "First question", working: false, ts: yesterday },
    { key: "u2", index: 2, preview: "Follow-up question", working: true, ts: today },
  ];

  it("returns null when fewer than two turns exist", () => {
    const { container } = render(<TurnRail items={[items[0]!]} activeKey="u1" onSelect={() => {}} />);
    expect(container.querySelector("[data-turn-rail]")).toBeNull();
  });

  it("jumps on click, scrubs on drag, shows a single floating tooltip on hover, and caps notches for long threads", () => {
    const onSelect = vi.fn();
    const onScrub = vi.fn();
    const { container, getByLabelText, unmount } = render(
      <TurnRail items={items} activeKey="u2" onSelect={onSelect} onScrub={onScrub} />,
    );

    const track = container.querySelector<HTMLElement>("[data-turn-rail-track]")!;
    track.getBoundingClientRect = () =>
      ({
        top: 100,
        bottom: 216,
        left: 0,
        right: 28,
        width: 28,
        height: 116, // pad=8 -> innerH=100, notch 0 center at y=133, notch 1 center at y=183
        x: 0,
        y: 100,
        toJSON: () => ({}),
      }) as DOMRect;

    // Hovering notch 1 (2 days ago) shows a single floating tooltip with date.
    expect(container.querySelector("[data-turn-rail-tooltip]")).toBeNull();
    fireEvent.pointerMove(track, { pointerId: 1, clientY: 133 });
    const tip = container.querySelector("[data-turn-rail-tooltip]");
    expect(tip).not.toBeNull();
    expect(tip?.textContent).toContain("1/2");
    expect(tip?.textContent).toContain("First question");
    expect(tip?.textContent).not.toContain("Follow-up question");
    expect(tip?.querySelectorAll("span").length).toBeGreaterThanOrEqual(2);

    // Moving pointer down to notch 2 (today) omits the date.
    fireEvent.pointerMove(track, { pointerId: 1, clientY: 183 });
    expect(tip?.textContent).toBe("2/2Follow-up question");

    // Click notch 1 (pointerdown + pointerup without dragging).
    const tick1 = getByLabelText("Jump to message 1: First question");
    fireEvent.pointerDown(tick1, { pointerId: 2, button: 0, clientY: 133 });
    fireEvent.pointerUp(track, { pointerId: 2, button: 0, clientX: 10, clientY: 133 });
    expect(onSelect).toHaveBeenCalledWith("u1");
    expect(onScrub).not.toHaveBeenCalled();

    // Drag along the rail from notch 1 center (y=133) to midpoint (y=158) and notch 2 center (y=183).
    onSelect.mockClear();
    fireEvent.pointerDown(track, { pointerId: 3, button: 0, clientY: 133 });
    fireEvent.pointerMove(track, { pointerId: 3, button: 0, clientY: 158 });
    fireEvent.pointerMove(track, { pointerId: 3, button: 0, clientY: 183 });
    fireEvent.pointerUp(track, { pointerId: 3, button: 0, clientX: 10, clientY: 183 });
    expect(onScrub).toHaveBeenCalledWith(0.5);
    expect(onScrub).toHaveBeenCalledWith(1);
    expect(onSelect).not.toHaveBeenCalled();

    // Leaving the track hides the tooltip cleanly.
    fireEvent.pointerLeave(track);
    expect(container.querySelector("[data-turn-rail-tooltip]")).toBeNull();

    // Long thread (120 turns) caps rendered notches at 64 so the rail never overflows.
    unmount();
    const manyItems: TurnRailItem[] = Array.from({ length: 120 }, (_, i) => ({
      key: `u${i + 1}`,
      index: i + 1,
      preview: `Message ${i + 1}`,
      working: false,
    }));
    const { container: longContainer } = render(
      <TurnRail items={manyItems} activeKey="u60" onSelect={onSelect} onScrub={onScrub} />,
    );
    expect(longContainer.querySelectorAll("[data-rail-turn]").length).toBe(64);
  });
});
