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

  it("jumps when clicking a tick or a hover preview entry", () => {
    const onSelect = vi.fn();
    const { container, getByLabelText, getByText } = render(
      <TurnRail items={items} activeKey="u2" onSelect={onSelect} />,
    );

    fireEvent.click(getByLabelText("Jump to message 1: First question"));
    expect(onSelect).toHaveBeenCalledWith("u1");

    const nav = container.querySelector("[data-turn-rail]")!;
    fireEvent.mouseEnter(nav);
    fireEvent.click(getByText("Follow-up question"));
    expect(onSelect).toHaveBeenCalledWith("u2");
  });
});
