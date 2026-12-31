// Markup contracts for the transcript pane's turn folding, staged viewport
// wrapper, and left-side turn rail: while a turn is running its prose folds
// behind the active worked-for row; once settled, the final answer emerges
// underneath while earlier intermediate prose stays tucked in the work run.
import { createRef } from "react";
import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import type { ThreadType } from "../../lib/api/chats";
import type { TurnPhase } from "../../lib/thread-events";
import type { RenderBlock } from "../../lib/thread-reducer";
import { MESSAGE_BODY_CLASS, MessageMarkdown } from "../markdown";
import { ThreadPane } from "./thread-pane";

const blocks: RenderBlock[] = [
  {
    kind: "user",
    text: "go",
    key: "u",
    eventId: "00000000-0000-4000-8000-000000000001",
    ts: "2026-10-15T12:00:00.000Z",
  },
  { kind: "text", text: "first message", key: "x1", ts: "2026-10-15T12:00:01.000Z" },
  {
    kind: "tool",
    text: "",
    key: "t2",
    ts: "2026-10-15T12:00:02.000Z",
    tool: {
      callId: "c",
      name: "sh",
      args: "",
      executor: "server",
      status: "done",
      ts: "2026-10-15T12:00:02.000Z",
      endTs: "2026-10-15T12:00:05.000Z",
    },
  },
  { kind: "text", text: "final message", key: "x3", ts: "2026-10-15T12:00:06.000Z" },
];

function render(
  busy: boolean,
  opts?: {
    blocks?: RenderBlock[];
    threadType?: ThreadType;
    hasMore?: boolean;
    phase?: TurnPhase | null;
    phaseStartedAt?: number | null;
    originLink?: { chat_id: string; title: string } | null;
    originAsThreadLink?: boolean;
    paneH?: number;
    composerH?: number;
    atBottom?: boolean;
  },
): string {
  return renderToStaticMarkup(
    <ThreadPane
      blocks={opts?.blocks ?? blocks}
      loading={false}
      viewChatId="chat"
      threadType={opts?.threadType}
      navigating={false}
      hasMore={opts?.hasMore ?? false}
      loadingEarlier={false}
      onLoadEarlier={() => {}}
      compacting={false}
      busy={busy}
      phase={opts?.phase ?? null}
      phaseStartedAt={opts?.phaseStartedAt ?? null}
      stopping={{}}
      subagentNodes={[]}
      originLink={opts?.originLink ?? null}
      originAsThreadLink={opts?.originAsThreadLink ?? false}
      onOpenChat={() => {}}
      onOpenChildChat={() => {}}
      scroll={{
        pane: createRef<HTMLDivElement>(),
        onScroll: () => {},
        setContentEl: () => {},
        composerH: opts?.composerH ?? 0,
        paneH: opts?.paneH,
        onFrameToggle: () => {},
        atBottom: opts?.atBottom ?? true,
        scrollToBottom: () => {},
      }}
    />,
  );
}

describe("ThreadPane turn folding", () => {
  it("folds active-turn streaming text behind the worked-for row until the turn settles", () => {
    const html = render(true);
    expect(html).toContain("Agent is working");
    expect(html).not.toContain("first message");
    expect(html).not.toContain("final message");
    // Only the user message has a copy button while the turn is running.
    expect(html.match(/aria-label="Copy message"/g)?.length).toBe(1);
  });

  it("uses flex gap layout (no space-y-*) and standardized turn containers", () => {
    const html = render(true);
    expect(html).toContain("flex flex-col gap-6");
    expect(html).not.toContain("space-y-6");
    expect(html).toContain('data-agent-turn="true" class="flex flex-col gap-3');
    expect(html).toContain("padding-bottom:8px");
  });

  it("gives only the settled turn's final message a copy button", () => {
    const html = render(false);
    expect(html.match(/aria-label="Copy message"/g)?.length).toBe(2);
  });

  it("keeps only the final message once the turn settles", () => {
    const html = render(false);
    expect(html).not.toContain("first message");
    expect(html).toContain("final message");
    expect(html).toContain("Agent worked for 4s");
    // Initial settled render never triggers a phase-in animation.
    expect(html).not.toContain("data-agent-reveal");
  });

  it("renders stable per-turn containers without artificial blank spacer height", () => {
    const html = render(true, { paneH: 800, composerH: 120 });
    expect(html).toContain('data-turn-section="00000000-0000-4000-8000-000000000001"');
    expect(html).not.toContain("min-height:");
  });

  it("shows the bottom overflow fade only when content extends below the viewport", () => {
    const atBottomHtml = render(false, { atBottom: true, composerH: 100 });
    expect(atBottomHtml).not.toContain('data-overflow-fade="true"');

    const overflowHtml = render(false, { atBottom: false, composerH: 100 });
    expect(overflowHtml).toContain('data-overflow-fade="true"');
    expect(overflowHtml).toContain("bottom:88px");
  });

  it("renders the left turn rail when at least two user turns exist", () => {
    const oneTurnHtml = render(false);
    expect(oneTurnHtml).not.toContain("data-turn-rail");

    const twoTurns: RenderBlock[] = [
      ...blocks,
      { kind: "user", text: "second prompt", key: "u2", ts: "2026-10-15T12:01:00.000Z" },
      { kind: "text", text: "second answer", key: "x4", ts: "2026-10-15T12:01:05.000Z" },
    ];
    const twoTurnHtml = render(false, { blocks: twoTurns });
    expect(twoTurnHtml).toContain("data-turn-rail");
    expect(twoTurnHtml).toContain("Jump to message 1: go");
    expect(twoTurnHtml).toContain("Jump to message 2: second prompt");
  });

  it("hides partial duration on a leading work run while earlier pages remain", () => {
    const html = render(false, { blocks: blocks.slice(1), hasMore: true });
    expect(html).toContain("Agent worked");
    expect(html).not.toContain("Agent worked for");
  });
});

it("leaves memory out of the message footer", () => {
  expect(render(false)).not.toContain("Remember privately");
});

describe("ThreadPane runtime phase row", () => {
  const userOnly: RenderBlock[] = [blocks[0]!];

  it("shows nothing while starting is under 5s and shows delayed start notice over 5s", () => {
    const freshUser: RenderBlock[] = [{ ...blocks[0]!, ts: new Date().toISOString() }];
    const freshHtml = render(true, { blocks: freshUser, phase: "starting" });
    expect(freshHtml).not.toContain("Starting");
    expect(freshHtml).not.toContain("Waiting for the agent to start");

    const staleHtml = render(true, { blocks: userOnly, phase: "starting" });
    expect(staleHtml).toContain("Waiting for the agent to start");
  });

  it("shows runtime working phase before any work block arrives", () => {
    const html = render(true, { blocks: userOnly, phase: "working" });
    expect(html).toContain("Agent is working");
  });

  it("does not duplicate LivePhaseRow when a trailing WorkedForBlock is already active", () => {
    const withTool: RenderBlock[] = [blocks[0]!, blocks[2]!];
    const html = render(true, { blocks: withTool, phase: "working" });
    expect(html).not.toContain("data-live-phase");
    expect(html).toContain("Agent is working");
  });

  it("renders LivePhaseRow with fixed min-h-7 chrome row geometry before work blocks arrive", () => {
    const html = render(true, { blocks: userOnly, phase: "working" });
    expect(html).toContain('<div class="min-h-7"><div role="status" data-live-phase="working"');
    expect(html).toContain("min-h-7 w-full items-center gap-2 py-1 text-left text-sm leading-tight");
  });
});

it("wraps markdown tables inside a horizontal scroll container with cell-code wrapping", () => {
  const tableBlocks: RenderBlock[] = [
    {
      kind: "text",
      key: "t-md",
      text: "| Family | Target | Verified |\n| --- | --- | --- |\n| `clickhouse-{au,ca,eu,ru,us}` | `analytics.example.com` | yes |",
    },
  ];
  const html = render(false, { blocks: tableBlocks });
  expect(html).toContain('class="my-2 w-full max-w-full overflow-x-auto"><table>');
  expect(html).toContain("[&amp;_td_code]:[overflow-wrap:anywhere]");
  expect(html).not.toContain("[&amp;_table]:block");
});

describe("ThreadPane routine origin link", () => {
  it("renders a delivery thread's latest run as a thread-level link, not under the first message", () => {
    const posted: RenderBlock[] = [
      blocks[0]!,
      { kind: "text", text: "routine result", key: "r1", ts: "2026-10-15T12:00:01.000Z", posted: true },
    ];
    const html = render(false, {
      blocks: posted,
      originLink: { chat_id: "run-chat", title: "Morning digest — 2026-10-15T12:00:00Z" },
      originAsThreadLink: true,
    });
    expect(html).toContain("Latest routine run");
    expect(html).toContain("Morning digest — 2026-10-15T12:00:00Z");
    expect(html).not.toContain("Opened by the agent run");
  });
});

describe("ThreadPane automated trigger messages", () => {
  it("renders automated trigger messages distinctly from human user chat bubbles", () => {
    const autoBlocks: RenderBlock[] = [
      {
        kind: "user",
        text: "You have been assigned a task on channel #ops.\n\nTitle: Audit GPU cluster",
        key: "u-auto",
        eventId: "00000000-0000-4000-8000-000000000010",
        ts: "2026-10-15T12:00:00.000Z",
      },
      { kind: "text", text: "Completed audit.", key: "x-auto", ts: "2026-10-15T12:00:05.000Z" },
    ];
    const html = render(false, { blocks: autoBlocks });
    expect(html).toContain('data-automated-trigger="true"');
    expect(html).toContain("Task dispatch");
    expect(html).not.toContain("ml-auto w-fit max-w-[80%]");
  });

  it("renders metadata-flagged automated messages with source label", () => {
    const metaBlocks: RenderBlock[] = [
      {
        kind: "user",
        text: "Run nightly health sweep",
        key: "u-cron",
        eventId: "00000000-0000-4000-8000-000000000011",
        automated: true,
        triggerSource: "routine",
        ts: "2026-10-15T12:00:00.000Z",
      },
    ];
    const html = render(false, { blocks: metaBlocks });
    expect(html).toContain('data-automated-trigger="true"');
    expect(html).toContain("Routine trigger");
  });

  it("renders plain-text user_message in a routine thread as a Routine trigger", () => {
    const routineBlocks: RenderBlock[] = [
      {
        kind: "user",
        text: "Summarize unread emails from the last 24 hours and highlight anything urgent.",
        key: "u-routine-hist",
        eventId: "00000000-0000-4000-8000-000000000012",
        ts: "2026-10-15T12:00:00.000Z",
      },
      {
        kind: "text",
        text: "Here is your morning email digest.",
        key: "x-routine-hist",
        ts: "2026-10-15T12:00:05.000Z",
      },
    ];
    const html = render(false, { blocks: routineBlocks, threadType: "routine" });
    expect(html).toContain('data-automated-trigger="true"');
    expect(html).toContain("Routine trigger");
    expect(html).not.toContain("ml-auto w-fit max-w-[80%]");
  });

  it("renders plain-text user_message in a subagent thread as a Subagent dispatch", () => {
    const subagentBlocks: RenderBlock[] = [
      {
        kind: "user",
        text: "Inspect the logs and report root cause.",
        key: "u-sub-hist",
        eventId: "00000000-0000-4000-8000-000000000013",
        ts: "2026-10-15T12:00:00.000Z",
      },
    ];
    const html = render(false, { blocks: subagentBlocks, threadType: "subagent" });
    expect(html).toContain('data-automated-trigger="true"');
    expect(html).toContain("Subagent dispatch");
    expect(html).not.toContain("ml-auto w-fit max-w-[80%]");
  });
});

describe("MESSAGE_BODY_CLASS and MessageMarkdown cn() merging", () => {
  it("omits hardcoded text-foreground so dark-mode --chat-foreground is preserved and merges overrides cleanly", () => {
    expect(MESSAGE_BODY_CLASS).not.toContain("text-foreground");
    const html = renderToStaticMarkup(
      <MessageMarkdown className="space-y-2.5 text-xs leading-relaxed text-muted-foreground">
        Hello world
      </MessageMarkdown>,
    );
    expect(html).toContain("space-y-2.5");
    expect(html).not.toContain("space-y-4");
    expect(html).toContain("text-xs");
    expect(html).not.toContain("text-base");
    expect(html).toContain("leading-relaxed");
    expect(html).not.toContain("leading-[1.85]");
    expect(html).toContain("text-muted-foreground");
  });
});
