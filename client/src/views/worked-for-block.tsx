import { memo, useEffect, useState } from "react";
import { formatDuration } from "../lib/format";
import { FRAME_ROW_CLASS, Frame } from "./frame";
import type { TurnPhase } from "../lib/thread-events";
import type { RenderBlock } from "../lib/thread-reducer";
import { FadeText } from "@guild/ui/components/fade-text";

export type ViewEntry =
  | {
      kind: "plain";
      b: RenderBlock;
      i: number;
      /// A turn message that is not the turn's final message. It renders
      /// compact and carries no timestamp or copy button.
      intermediate?: boolean;
      /// The last message of the still-running turn: it may become
      /// intermediate when the next step arrives, so its final-message
      /// controls wait until the turn settles.
      unsettled?: boolean;
    }
  | { kind: "work"; run: RenderBlock[]; turnStart?: string };

/// Transcript entries. Each CONTIGUOUS agent-work run — thinking, tool
/// calls, subagent lifecycle records and the agent's own intermediate
/// messages — collapses into one work entry; every other block stays 1:1.
/// The pending run is flushed when a non-run block arrives, so a work entry
/// sits where its run was and never trails the text that followed it.
///
/// While a turn is running, all of its non-posted assistant text stays folded
/// inside the active work run alongside thinking and tool calls so partial
/// streaming text never jitters in the main transcript. Once the turn settles,
/// its final message emerges below the worked-for row while earlier
/// intermediate messages remain tucked inside the run. A posted message — a
/// Routine's `send_message`, an agent's message to another thread — belongs to
/// no turn and always stays where it landed.
///
/// The live "Agent is working Ns" clock anchors to the TURN's user message,
/// not the run's own open-time: the turn is what the user is waiting on, so
/// the counter starts at 0 when the agent begins and never resets between
/// steps (per-run open-times are polluted anyway — a state publish carrying
/// the next step's buffer can arrive before the previous step's commit,
/// making the new live block inherit the old open-time). Settled runs keep
/// their own per-run duration.
export function viewEntries(blocks: RenderBlock[], busy = false): ViewEntry[] {
  const entries: ViewEntry[] = [];
  let run: RenderBlock[] = [];
  let turnStart: string | undefined;
  const flush = () => {
    if (run.length) entries.push({ kind: "work", run, turnStart });
    run = [];
  };
  // Committed assistant blocks carry the server's Turn identity. User
  // messages only anchor buffers without one; a steer can share a Turn,
  // and a child result can start one without a user message.
  const turns: string[] = [];
  let turn = -1;
  let current = "input:-1";
  blocks.forEach((b) => {
    if (b.kind === "user" && !b.queued) current = `input:${++turn}`;
    if (b.turn !== undefined && !b.posted) current = `turn:${b.turn}`;
    turns.push(current);
  });
  // The last turn message with a body: the one a settled turn keeps in the
  // transcript. A posted message is never that message — it is not a step
  // of the turn.
  const finalText = new Map<string, number>();
  blocks.forEach((b, i) => {
    if (b.kind === "text" && !b.posted && hasBody(b)) finalText.set(turns[i]!, i);
  });
  const lastTurn = turns[turns.length - 1];
  blocks.forEach((b, i) => {
    const t = turns[i]!;
    if (b.kind === "user" && !b.queued) turnStart = b.ts;
    // A queued send is a chip above the composer, not a transcript entry:
    // it never opens a turn and never breaks the run it sits in.
    if (b.kind === "user" && b.queued) return;
    // While the active turn runs, fold all of its non-posted assistant text
    // into the active work run. Once settled, keep only its final message out
    // in the transcript and fold earlier intermediate messages into the run.
    const settled = t !== lastTurn || !busy;
    const isTurnText = b.kind === "text" && !b.posted;
    const folds = isTurnText && (!settled || finalText.get(t) !== i);
    if (isWorkBlock(b) || folds) {
      run.push(b);
      return;
    }
    flush();
    const isFinalText = isTurnText && finalText.get(t) === i;
    entries.push({
      kind: "plain",
      b,
      i,
      intermediate: isTurnText && !isFinalText,
      unsettled: isFinalText && !settled,
    });
  });
  flush();
  return entries;
}

/** A message that shows something: text, attachments, or both. */
function hasBody(b: RenderBlock): boolean {
  return b.text.trim() !== "" || (b.attachments?.length ?? 0) > 0;
}

/** The blocks that always belong to the agent's work row: its thinking, tool
 *  calls, and subagent lifecycle records. */
function isWorkBlock(b: RenderBlock): boolean {
  return (
    b.kind === "reasoning" ||
    b.kind === "tool" ||
    b.kind === "child_spawn" ||
    b.kind === "child_result" ||
    b.kind === "child_closed"
  );
}

/** The first wall-clock stamp in the run: a tool's issue time, or another
 *  record's own time. Blocks without a stamp are skipped, so a run that
 *  opens on an intermediate message still times from its first real step. */
function stampOf(run: RenderBlock[]): string | undefined {
  for (const b of run) {
    const ts = b.kind === "tool" ? b.tool?.ts : b.ts;
    if (ts) return ts;
  }
  return undefined;
}

/** The last wall-clock stamp in the run: a tool's result time when it has
 *  one, otherwise its issue time. */
function endStampOf(run: RenderBlock[]): string | undefined {
  for (let i = run.length - 1; i >= 0; i -= 1) {
    const b = run[i]!;
    const ts = b.kind === "tool" ? (b.tool?.endTs ?? b.tool?.ts) : b.ts;
    if (ts) return ts;
  }
  return undefined;
}

export function workRunLabel(
  run: RenderBlock[],
  active: boolean,
  stopping: boolean,
  nowMs: number,
  turnStart?: string,
  /** True when the loaded window cuts off the start of this run (older pages
   *  remain above it): the earliest loaded block is a page boundary, not the
   *  run's real start, so suppress the partial duration until it loads. */
  truncated = false,
): string {
  const ownStart = truncated ? undefined : stampOf(run);
  // Live counting anchors to the turn start (starts at 0, no per-step
  // resets); a settled run keeps its own open-to-end duration.
  const start = (active && turnStart) || ownStart;
  const end = endStampOf(run);
  const secs = (() => {
    if (!start) return null;
    const to = active ? nowMs : end ? Date.parse(end) : null;
    if (to === null || Number.isNaN(to)) return null;
    // Floor, not round: a 0.5s run must read as sub-second (hidden), never
    // round up to a fictional "1 seconds".
    return Math.max(0, Math.floor((to - Date.parse(start)) / 1000));
  })();
  if (stopping) return "Agent is stopping";
  if (active) return secs !== null ? `Agent is working ${formatDuration(secs)}` : "Agent is working";
  // A settled run always gets a label: its details stay reachable behind the
  // same row even when the duration is unknown or under a second.
  if (secs === null || secs < 1) return "Agent worked";
  return `Agent worked for ${formatDuration(secs)}`;
}

export type TranscriptGroup =
  | { kind: "agent_turn"; key: string; entries: ViewEntry[]; active: boolean }
  | { kind: "item"; key: string; entry: ViewEntry };

function isAgentTurnEntry(entry: ViewEntry): boolean {
  if (entry.kind === "work") return true;
  return entry.b.kind === "text" && !entry.b.posted;
}

function entryKey(entry: ViewEntry): string {
  return entry.kind === "work" ? `work-${entry.run[0]!.key}` : entry.b.key;
}

/// Groups contiguous agent-turn entries (worked-for runs + turn text messages)
/// into one TurnGroup container (`gap-3` inside, `gap-6` between groups).
/// Posted messages (e.g. routine deliveries) each start their own agent_turn
/// group so consecutive deliveries stay separated with a divider.
export function groupTranscriptEntries(entries: ViewEntry[], busy: boolean): TranscriptGroup[] {
  const groups: TranscriptGroup[] = [];
  let current: ViewEntry[] = [];
  const flush = (active: boolean) => {
    if (current.length === 0) return;
    groups.push({ kind: "agent_turn", key: `turn-${entryKey(current[0]!)}`, entries: current, active });
    current = [];
  };
  for (let i = 0; i < entries.length; i += 1) {
    const entry = entries[i]!;
    if (isAgentTurnEntry(entry)) {
      current.push(entry);
      continue;
    }
    flush(false);
    if (entry.kind === "plain" && entry.b.kind === "text" && entry.b.posted) {
      groups.push({ kind: "agent_turn", key: `posted-${entry.b.key}`, entries: [entry], active: false });
      continue;
    }
    groups.push({ kind: "item", key: entryKey(entry), entry });
  }
  flush(busy);
  return groups;
}

export const WorkedForBlock = memo(function WorkedForBlock({
  run,
  active,
  stopping,
  turnStart,
  truncated = false,
  forceOpen = false,
  children,
}: {
  run: RenderBlock[];
  active: boolean;
  stopping: boolean;
  turnStart?: string;
  truncated?: boolean;
  forceOpen?: boolean;
  children: React.ReactNode;
}) {
  const [nowMs, setNowMs] = useState(Date.now);
  useEffect(() => {
    if (!active || stopping) return;
    setNowMs(Date.now());
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [active, stopping]);
  const label = workRunLabel(run, active, stopping, nowMs, turnStart, truncated);
  // Outer spacing is owned strictly by the parent flex gap (`gap-3` inside
  // TurnGroup), never by `!important` margins on the frame itself.
  return (
    <Frame forceOpen={forceOpen} title={<span className={active ? "animate-pulse" : ""}>{label}</span>}>
      <div className="flex flex-col gap-1">{children}</div>
    </Frame>
  );
});

/** Threshold before an admitted Turn still in the "starting" phase shows the
 *  delayed start notice. Short starts stay quiet ("starting..." is never shown). */
export const START_WAIT_DELAY_MS = 5_000;

/** Runtime phase label shown when the Turn is active and no trailing work run
 *  (thinking/tools) owns the live indicator yet. Returns null when nothing
 *  should be shown (e.g. phase unreported, or starting within the first 5s). */
export function workPhaseLabel(
  phase: TurnPhase | null | undefined,
  stopping: boolean,
  nowMs: number,
  turnStart?: string,
  phaseStartedAt?: number | null,
): string | null {
  if (stopping) return "Agent is stopping";
  if (!phase) return null;
  const parsedTurnStart = turnStart ? Date.parse(turnStart) : Number.NaN;
  const startMs = !Number.isNaN(parsedTurnStart) ? parsedTurnStart : (phaseStartedAt ?? Number.NaN);
  if (phase === "starting") {
    if (Number.isNaN(startMs) || nowMs - startMs <= START_WAIT_DELAY_MS) return null;
    return "Waiting for the agent to start";
  }
  if (phase === "recalling_memory") return "Recalling memory";
  if (phase === "compacting") return "Compacting context";
  const secs = !Number.isNaN(startMs) ? Math.max(0, Math.floor((nowMs - startMs) / 1000)) : null;
  return secs !== null ? `Agent is working ${formatDuration(secs)}` : "Agent is working";
}

/** Non-collapsible live runtime phase row rendered at the bottom of an active
 *  Turn before the next work block arrives. Shares the exact `FRAME_ROW_CLASS`
 *  28px / text-sm geometry of `WorkedForBlock` so replacing it with a work
 *  frame produces 0px shift and 0px font-size change. */
export const LivePhaseRow = memo(function LivePhaseRow({
  phase,
  stopping,
  turnStart,
  phaseStartedAt,
}: {
  phase: TurnPhase | null | undefined;
  stopping: boolean;
  turnStart?: string;
  phaseStartedAt?: number | null;
}) {
  const [nowMs, setNowMs] = useState(Date.now);
  useEffect(() => {
    if ((!phase && !stopping) || stopping) return;
    setNowMs(Date.now());
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [phase, stopping]);
  const label = workPhaseLabel(phase, stopping, nowMs, turnStart, phaseStartedAt);
  if (label === null) return null;
  return (
    <div role="status" data-live-phase={phase ?? "stopping"} className="flex w-full flex-col text-sm">
      <div className={FRAME_ROW_CLASS}>
        <FadeText className="min-w-0 flex-1 text-muted-foreground animate-pulse">{label}</FadeText>
      </div>
    </div>
  );
});
