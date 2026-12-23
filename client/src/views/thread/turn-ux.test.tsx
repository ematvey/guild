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
    stagedTurnKey: "u1",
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

  it("hides streaming prose while busy and phases in the final answer on settle", () => {
    const { container, rerender } = render(<ThreadPane {...baseProps} busy />);

    expect(container.textContent).not.toContain("Here is the final answer.");
    expect(container.querySelector('[data-agent-reveal="true"]')).toBeNull();

    rerender(<ThreadPane {...baseProps} busy={false} phase={null} />);

    expect(container.textContent).toContain("Here is the final answer.");
    const revealed = container.querySelector('[data-agent-reveal="true"]');
    expect(revealed).not.toBeNull();
    expect(revealed?.className).toContain("guild-message-reveal");
  });

  it("does not trigger phase-in reveal when opening an already-settled thread", () => {
    const { container } = render(<ThreadPane {...baseProps} busy={false} phase={null} stagedTurnKey={null} />);
    expect(container.textContent).toContain("Here is the final answer.");
    expect(container.querySelector('[data-agent-reveal="true"]')).toBeNull();
  });

  it("keeps the staged turn and prior turn DOM mounted when the server echoes the user message or a new turn starts", () => {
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

    const { container, rerender } = render(
      <ThreadPane {...baseProps} blocks={turn1} busy={false} phase={null} stagedTurnKey="evt-1" />,
    );
    const turn1Section = container.querySelector('[data-turn-section="evt-1"]');
    expect(turn1Section).not.toBeNull();

    // Submit turn 2 optimistically: turn 1 stays the exact same DOM node, turn 2 stages.
    rerender(
      <ThreadPane {...baseProps} blocks={[...turn1, optimisticTurn2]} busy phase="working" stagedTurnKey="cmd-2" />,
    );
    expect(container.querySelector('[data-turn-section="evt-1"]')).toBe(turn1Section);
    const turn2Section = container.querySelector('[data-staged-turn="true"]');
    expect(turn2Section).not.toBeNull();

    // Server echoes turn 2 (`key` changes from "cmd-2" to "3:0", `eventId` stays "cmd-2"):
    // staged turn DOM node and min-height stay continuous with zero collapse.
    rerender(<ThreadPane {...baseProps} blocks={[...turn1, echoedTurn2]} busy phase="working" stagedTurnKey="cmd-2" />);
    expect(container.querySelector('[data-staged-turn="true"]')).toBe(turn2Section);
    expect((turn2Section as HTMLElement).style.minHeight).toBe("668px");
  });
});

describe("TurnRail", () => {
  const items: TurnRailItem[] = [
    { key: "u1", index: 1, preview: "First question", working: false },
    { key: "u2", index: 2, preview: "Follow-up question", working: true },
  ];

  it("returns null when fewer than two turns exist", () => {
    const { container } = render(<TurnRail items={[items[0]!]} activeKey="u1" onSelect={() => {}} />);
    expect(container.querySelector("[data-turn-rail]")).toBeNull();
  });

  it("jumps when clicking a tick or a hover preview entry, and scrubs on pointer drag", () => {
    const onSelect = vi.fn();
    const onScrub = vi.fn();
    const { container, getByLabelText, getByText } = render(
      <TurnRail items={items} activeKey="u2" onSelect={onSelect} onScrub={onScrub} />,
    );

    const track = container.querySelector<HTMLElement>("[data-turn-rail-track]")!;
    track.getBoundingClientRect = () =>
      ({
        top: 100,
        bottom: 200,
        left: 0,
        right: 28,
        width: 28,
        height: 100,
        x: 0,
        y: 100,
        toJSON: () => ({}),
      }) as DOMRect;

    // Click a tick (pointerdown + pointerup without dragging).
    const tick1 = getByLabelText("Jump to message 1: First question");
    fireEvent.pointerDown(tick1, { pointerId: 1, button: 0, clientY: 125 });
    fireEvent.pointerUp(track, { pointerId: 1, button: 0, clientY: 125 });
    expect(onSelect).toHaveBeenCalledWith("u1");
    expect(onScrub).not.toHaveBeenCalled();

    // Drag along the rail from tick 1 center (y=125) down to tick 2 center (y=175).
    onSelect.mockClear();
    fireEvent.pointerDown(track, { pointerId: 2, button: 0, clientY: 125 });
    fireEvent.pointerMove(track, { pointerId: 2, button: 0, clientY: 150 });
    fireEvent.pointerMove(track, { pointerId: 2, button: 0, clientY: 175 });
    fireEvent.pointerUp(track, { pointerId: 2, button: 0, clientY: 175 });
    expect(onScrub).toHaveBeenCalledWith(0.5);
    expect(onScrub).toHaveBeenCalledWith(1);
    expect(onSelect).not.toHaveBeenCalled();

    // Hover preview list click still jumps cleanly.
    const nav = container.querySelector("[data-turn-rail]")!;
    fireEvent.mouseEnter(nav);
    fireEvent.click(getByText("Follow-up question"));
    expect(onSelect).toHaveBeenCalledWith("u2");
  });
});
