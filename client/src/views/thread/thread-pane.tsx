// The transcript pane: the scrolling message column of the open chat, its
// empty and loading states, the older-page button, the running subagents and
// the jump-to-bottom button.
import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type RefObject,
  type UIEvent,
} from "react";
import Markdown from "react-markdown";
import { ArrowDown02Icon, ArrowRight01Icon, CornerUpLeftIcon, FlashIcon, Folder01Icon, Layers01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { cn } from "@guild/ui/lib/utils";
import {
  CHAT_MD_PLUGINS,
  INLINE_ENTITY_ICON_CLASS,
  INLINE_ENTITY_LINK_CLASS,
  MESSAGE_BODY_CLASS,
  chatUrlTransform,
  mdComponents,
  navigateInternalGuildPath,
  WRAP_ANYWHERE,
} from "../markdown";
import { FRAME_ROW_CLASS, FrameToggleContext } from "../frame";
import { LivePhaseRow, WorkedForBlock, groupTranscriptEntries, viewEntries, type ViewEntry } from "../worked-for-block";
import { RunningSubagents } from "../agents/RunningSubagents";
import { SubagentClosedRecord, SubagentResultRecord, SubagentSpawnRecord } from "../agents/subagent-blocks";
import type { ChatSubagentNode, ThreadType } from "../../lib/api/chats";
import { archivedChatsStore, chatsStore } from "./chat-stores";
import type { TurnPhase } from "../../lib/thread-events";
import type { RenderBlock } from "../../lib/thread-reducer";
import {
  ThreadSkeleton,
  ThreadProgress,
  ReasoningFrame,
  CompactionCard,
  MessageStamp,
  prettyStamp,
  CHAT_COLUMN_CLASS,
} from "./blocks";
import { ToolFrame } from "./tool-blocks";
import { ApprovalCard } from "./approval-card";
import { QuestionCard } from "./question-card";
import { TurnRail, type TurnRailItem } from "./components/TurnRail";
import { GenuiPlacementContext, answersAfter } from "../genui/actions";
import { AttachmentImageThumb, AttachmentFileChip } from "./attachments";
import { findInlineSpaceMentions, useMentionableSpaces, type MentionableSpace } from "./hooks/use-composer";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";

const TRIGGER_SOURCE_LABELS: Record<string, string> = {
  channel_task: "Task dispatch",
  task_comment: "Task comment trigger",
  channel_mention: "Channel mention",
  channel_subscription: "Channel trigger",
  routine: "Routine trigger",
  subagent: "Subagent dispatch",
  async_subagent: "Subagent dispatch",
  headless_run: "Automated trigger",
  cron: "Scheduled trigger",
  board: "Board trigger",
  webhook: "Webhook trigger",
  system: "System trigger",
  trigger: "Automated trigger",
  automated: "Automated trigger",
};

/** Identifies user_message blocks injected automatically by triggers/dispatch
 *  (task dispatch, channel/board triggers, routines, cron) so they render as
 *  compact muted trigger blocks rather than human user chat bubbles. */
export function detectAutomatedTrigger(
  block: Pick<RenderBlock, "text" | "automated" | "triggerSource">,
  opts?: { threadType?: ThreadType },
): { label: string } | null {
  if (block.triggerSource) {
    const key = block.triggerSource.toLowerCase();
    if (key in TRIGGER_SOURCE_LABELS) {
      return { label: TRIGGER_SOURCE_LABELS[key]! };
    }
    if (block.automated) {
      return { label: `Automated trigger · ${block.triggerSource}` };
    }
  }
  if (block.automated) {
    return { label: "Automated trigger" };
  }
  const text = block.text.trimStart();
  if (text) {
    const convMatch = /^\[conv:\s*channel:[^\]]*?(?:·\s*(#[^\]]+))?\]/.exec(text);
    if (convMatch) {
      return { label: convMatch[1] ? `Channel trigger · ${convMatch[1].trim()}` : "Channel trigger" };
    }
    if (/^You have been assigned a task\b/.test(text)) {
      return { label: "Task dispatch" };
    }
    if (/^You were mentioned in channel #/.test(text)) {
      return { label: "Channel mention" };
    }
    if (/^You were mentioned in a comment on task\b/.test(text)) {
      return { label: "Task comment trigger" };
    }
    if (/^\[worker:[^\]]+\]/.test(text)) {
      return { label: "Worker trigger" };
    }
    if (/^\[(Routine|Scheduled)\b/i.test(text) || /^Scheduled routine:/i.test(text)) {
      return { label: "Routine trigger" };
    }
    if (/^\[(Automated|System|Board|Trigger)\b/i.test(text)) {
      return { label: "Automated trigger" };
    }
  }
  if (opts?.threadType === "routine") {
    return { label: "Routine trigger" };
  }
  if (opts?.threadType === "subagent") {
    return { label: "Subagent dispatch" };
  }
  return null;
}

/** Compact, full-width muted trigger block for automatically-injected prompts
 *  (task dispatches, channel/board triggers, routines) — visually distinct from
 *  human-authored chat bubbles. */
function AutomatedTriggerBlock({
  block,
  turnId,
  label,
  highlighted,
  mentionableSpaces,
  onNavigatePath,
}: {
  block: RenderBlock;
  turnId: string;
  label: string;
  highlighted: boolean;
  mentionableSpaces: readonly MentionableSpace[];
  onNavigatePath?: (path: string) => void;
}) {
  const lines = block.text.split("\n");
  const isLong = lines.length > 4 || block.text.length > 280;
  const [expanded, setExpanded] = useState(false);
  const stamp = block.ts ? prettyStamp(block.ts) : "";

  return (
    <div
      data-user-turn={turnId}
      data-automated-trigger="true"
      data-message-seq={block.seq}
      className={highlighted ? "group w-full guild-message-highlight p-1.5" : "group w-full"}
    >
      <div className="w-full rounded-r-lg border-l-2 border-border/80 bg-muted/25 px-3.5 py-2.5">
        <div className="flex items-center justify-between gap-2">
          <div className="flex min-w-0 items-center gap-1.5 text-xs font-medium text-muted-foreground">
            <Icon icon={FlashIcon} className="size-3.5 shrink-0 text-muted-foreground/80" aria-hidden="true" />
            <FadeText className="min-w-0">{label}</FadeText>
            {stamp && (
              <span className="shrink-0 text-2xs font-normal text-muted-foreground/65">
                · {stamp}
              </span>
            )}
          </div>
          {isLong && (
            <button
              type="button"
              onClick={() => setExpanded((v) => !v)}
              aria-expanded={expanded}
              className="inline-flex shrink-0 items-center gap-1 text-2xs text-muted-foreground/80 transition-colors hover:text-foreground"
            >
              <Icon
                icon={ArrowRight01Icon}
                className={`size-3 transition-transform ${expanded ? "rotate-90" : ""}`}
                aria-hidden="true"
              />
              <span>{expanded ? "Collapse" : "Show full"}</span>
            </button>
          )}
        </div>
        {block.text && (
          <div
            className={`mt-1.5 text-xs leading-relaxed text-muted-foreground ${WRAP_ANYWHERE} ${
              isLong && !expanded ? "line-clamp-3" : ""
            }`}
          >
            <UserMessageText text={block.text} items={mentionableSpaces} onNavigatePath={onNavigatePath} />
          </div>
        )}
        {block.attachments && block.attachments.length > 0 && (
          <div className="mt-2 flex max-w-full flex-wrap items-start gap-2">
            {block.attachments
              .filter((a) => a.modality === "image")
              .map((a) => (
                <AttachmentImageThumb key={a.id} att={a} />
              ))}
            {block.attachments
              .filter((a) => a.modality !== "image")
              .map((a) => (
                <AttachmentFileChip key={a.id} att={a} />
              ))}
          </div>
        )}
      </div>
      <MessageStamp ts={block.ts} copyText={block.text} />
    </div>
  );
}

/** Renders user message text with inline `@Space` / `@Project` mentions styled
 *  as plain inline links with an icon (no pill background or border). */
function UserMessageText({
  text,
  items,
  onNavigatePath,
}: {
  text: string;
  items: readonly MentionableSpace[];
  onNavigatePath?: (path: string) => void;
}) {
  const matches = useMemo(() => findInlineSpaceMentions(text, items), [text, items]);
  if (matches.length === 0) {
    return <div className="whitespace-pre-wrap">{text}</div>;
  }
  const nodes: React.ReactNode[] = [];
  let cursor = 0;
  for (const m of matches) {
    if (m.start > cursor) {
      nodes.push(<span key={`t-${cursor}`}>{text.slice(cursor, m.start)}</span>);
    }
    const isProject = m.item.kind === "project";
    const href =
      isProject && m.item.projectId
        ? `/project/${encodeURIComponent(m.item.projectId)}`
        : `/spaces/${encodeURIComponent(m.item.id)}`;
    nodes.push(
      <a
        key={`m-${m.start}`}
        href={href}
        title={isProject ? `Open project: ${m.item.name}` : `Open space: ${m.item.name}`}
        onClick={(e) => {
          if (e.button === 0 && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey) {
            e.preventDefault();
            if (onNavigatePath) {
              onNavigatePath(href);
            } else {
              navigateInternalGuildPath(href);
            }
          }
        }}
        className={INLINE_ENTITY_LINK_CLASS}
      >
        {isProject ? (
          <Icon icon={Folder01Icon} className={INLINE_ENTITY_ICON_CLASS} aria-hidden="true" />
        ) : (
          <Icon icon={Layers01Icon} className={INLINE_ENTITY_ICON_CLASS} aria-hidden="true" />
        )}
        {m.item.name}
      </a>,
    );
    cursor = m.end;
  }
  if (cursor < text.length) {
    nodes.push(<span key={`t-${cursor}`}>{text.slice(cursor)}</span>);
  }
  return <div className="whitespace-pre-wrap">{nodes}</div>;
}

/** A settled or live agent text block. Markdown parsing dominates a long
 *  transcript, and the reducer keeps earlier block objects identical across
 *  live deltas and state publishes, so this memo hits for every settled block. */
const TextBlock = memo(function TextBlock({
  b,
  live,
  answer,
  showInterrupted,
  intermediate = false,
  inWorkRun = false,
  showStamp = true,
  highlighted = false,
  reveal = false,
  origin,
  onOpenOrigin,
}: {
  b: RenderBlock;
  /** The turn is still writing this block: its Generated UI stays inert. */
  live: boolean;
  /** The first user message after this block: its Generated UI is
   *  answered and settles. */
  answer: string | null;
  showInterrupted: boolean;
  /** A step message of its turn, not the turn's final message: dimmed to
   *  muted color with no timestamp or copy button. While in the open turn
   *  (`inWorkRun = false`), typography and padding stay identical to final
   *  prose so transitioning to historical produces 0px reflow. */
  intermediate?: boolean;
  /** True when folded inside an expanded `WorkedForBlock` run: compact
   *  commentary with vertical breathing room between tool frames. */
  inWorkRun?: boolean;
  /** Show the timestamp and copy button. False on the still-running turn's
   *  last message until the turn settles and confirms it as final. */
  showStamp?: boolean;
  /** Temporary highlight when jumped to from search. */
  highlighted?: boolean;
  /** Smooth top-to-bottom phase-in when a settled final message first appears. */
  reveal?: boolean;
  /** The run this message was delivered from. Rendered in the body so the
   *  timestamp stays under the link. */
  origin?: { chat_id: string; title: string } | null;
  onOpenOrigin?: (chatId: string) => void;
}) {
  const placement = useMemo(() => ({ streaming: live, answer }), [live, answer]);
  const rootRef = useRef<HTMLDivElement>(null);
  const [revealDone, setRevealDone] = useState(false);
  const revealing = reveal && !revealDone;

  // Height-adaptive feathered top-to-bottom curtain reveal driven from frame 0
  // before first paint. Measuring the element's actual visible height keeps
  // short 1-line replies and full-page responses equally smooth, and clears
  // inline mask styles cleanly on completion so overflowing replies stay crisp.
  useLayoutEffect(() => {
    if (!reveal) {
      setRevealDone(false);
      return;
    }
    const el = rootRef.current;
    if (!el) return;
    const reduced = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches ?? false;
    const viewH = Math.round((window.innerHeight || 800) * 0.85);
    const targetH = Math.max(60, Math.min(el.offsetHeight || 160, viewH));
    const feather = Math.min(200, Math.max(80, Math.round(targetH * 0.45)));
    const duration = reduced ? 160 : Math.round(Math.min(1150, Math.max(720, 560 + targetH * 0.75)));

    const applyMask = (mask: string) => {
      el.style.maskImage = mask;
      el.style.webkitMaskImage = mask;
    };
    const clearStyles = () => {
      el.style.opacity = "";
      applyMask("");
    };

    // Hide synchronously before first paint (frame 0).
    el.style.opacity = "0";
    if (!reduced) {
      applyMask(`linear-gradient(to bottom, #000 0px, #000 ${-feather * 2}px, transparent 0px, transparent 100%)`);
    }

    let raf = 0;
    const start = performance.now();
    const tick = (now: number) => {
      const t = Math.min(1, (now - start) / duration);
      if (reduced) {
        el.style.opacity = String(t);
      } else {
        const eased = 1 - (1 - t) ** 1.85;
        const y = -feather + eased * (targetH + feather * 2);
        const op = Math.min(1, t / 0.35);
        el.style.opacity = String(op);
        applyMask(
          `linear-gradient(to bottom, #000 0px, #000 ${Math.round(y - feather)}px, transparent ${Math.round(y + feather)}px, transparent 100%)`,
        );
      }
      if (t < 1) {
        raf = requestAnimationFrame(tick);
      } else {
        clearStyles();
        setRevealDone(true);
      }
    };
    raf = requestAnimationFrame(tick);
    return () => {
      if (raf) cancelAnimationFrame(raf);
      clearStyles();
    };
  }, [reveal]);

  return (
    <div
      ref={rootRef}
      data-agent-message
      data-message-seq={b.seq}
      data-agent-intermediate={intermediate ? "" : undefined}
      data-agent-reveal={revealing ? "true" : undefined}
      className={
        highlighted
          ? `${inWorkRun ? "group py-1.5" : "group"} guild-message-highlight -mx-2.5 px-2.5 py-2`
          : inWorkRun
            ? "group py-1.5"
            : "group"
      }
    >
      <div
        className={
          inWorkRun
            ? cn(MESSAGE_BODY_CLASS, "space-y-2.5 text-muted-foreground")
            : cn(MESSAGE_BODY_CLASS, "transition-colors duration-200", intermediate && "text-muted-foreground")
        }
      >
        <GenuiPlacementContext.Provider value={placement}>
          <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents} urlTransform={chatUrlTransform}>
            {b.text}
          </Markdown>
        </GenuiPlacementContext.Provider>
        {b.attachments && b.attachments.length > 0 && (
          <div className="flex max-w-full flex-wrap items-start gap-2">
            {b.attachments
              .filter((a) => a.modality === "image")
              .map((a) => (
                <AttachmentImageThumb key={a.id} att={a} />
              ))}
            {b.attachments
              .filter((a) => a.modality !== "image")
              .map((a) => (
                <AttachmentFileChip key={a.id} att={a} />
              ))}
          </div>
        )}
        {origin != null && (
          <button
            type="button"
            onClick={() => onOpenOrigin?.(origin.chat_id)}
            className="flex w-fit items-center gap-1.5 rounded-lg border border-border px-2.5 py-1 text-sm text-muted-foreground hover:bg-muted hover:text-foreground"
          >
            <Icon icon={CornerUpLeftIcon} className="size-3.5 shrink-0" aria-hidden="true" />
            <FadeText>Opened by the agent run</FadeText>
            <FadeText className="max-w-56 text-foreground">{origin.title}</FadeText>
          </button>
        )}
        {b.interrupted && showInterrupted && <div className="text-sm text-muted-foreground">stopped</div>}
      </div>
      {showStamp && !intermediate ? (
        <div className="guild-message-stamp">
          <MessageStamp ts={b.ts} copyText={b.text} />
        </div>
      ) : null}
    </div>
  );
});

/** Stable identifier for a non-queued user turn: `eventId` is identical across
 *  optimistic send and durable server echo, so DOM containers and scroll
 *  anchors never reset mid-turn. */
function userTurnId(b: RenderBlock): string {
  return b.eventId ?? b.key;
}

/** A single agent turn container: uniform 12px gap between its work rows,
 *  prose blocks, and live phase slot, with a subtle divider between
 *  consecutive agent turns (e.g. routine deliveries). */
const AGENT_TURN_CLASS =
  "flex flex-col gap-3 [&+[data-agent-turn]]:border-t [&+[data-agent-turn]]:border-foreground/20 [&+[data-agent-turn]]:pt-6";

/** View entries: each contiguous thinking/tool run becomes one
 *  WorkedForBlock; everything else (user, the turn's final text, errors,
 *  compaction cards, queued-send chips, approvals) stays 1:1. A settled
 *  turn's earlier messages fold into its run. Only the final message of a
 *  settled turn carries the timestamp and copy button. */
function useDisplayEntries(blocks: RenderBlock[], busy: boolean) {
  return useMemo(() => viewEntries(blocks, busy), [blocks, busy]);
}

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

export function ThreadPane({
  blocks,
  loading,
  viewChatId,
  threadType,
  navigating,
  hasMore,
  loadingEarlier,
  onLoadEarlier,
  compacting,
  busy,
  phase = null,
  phaseStartedAt = null,
  blocked = false,
  stopping,
  subagentNodes,
  originLink,
  originAsThreadLink = false,
  onOpenChat,
  onOpenChildChat,
  onNavigatePath,
  scroll,
  readOnly = false,
  highlightedSeq = null,
  expandSeq = null,
}: {
  blocks: RenderBlock[];
  loading: boolean;
  viewChatId: string | null;
  /** Thread kind (`"user"`, `"routine"`, `"subagent"`), used to render
   *  historical routine/subagent trigger prompts distinctly from human bubbles. */
  threadType?: ThreadType;
  /** No model is configured: the scratch view says so. */
  navigating: boolean;
  hasMore: boolean;
  loadingEarlier: boolean;
  onLoadEarlier: () => void;
  compacting: boolean;
  busy: boolean;
  phase?: TurnPhase | null;
  phaseStartedAt?: number | null;
  blocked?: boolean;
  stopping: Record<string, true>;
  subagentNodes: ChatSubagentNode[];
  /** The run thread a delivered message came from. */
  originLink: { chat_id: string; title: string } | null;
  /** Render a routine delivery Thread's origin as a thread-level latest-run link. */
  originAsThreadLink?: boolean;
  onOpenChat: (chatId: string) => void;
  onOpenChildChat: (chatId: string) => void;
  onNavigatePath?: (path: string) => void;
  scroll: ThreadPaneScroll;
  readOnly?: boolean;
  /** Message sequence currently highlighted after jumping from search. */
  highlightedSeq?: number | null;
  /** Message sequence that should auto-expand a collapsed worked-for run. */
  expandSeq?: number | null;
}) {
  const storeThreadType = chatsStore.use((list) =>
    viewChatId ? list?.find((c) => c.id === viewChatId)?.type : undefined,
  );
  const archivedThreadType = archivedChatsStore.use((list) =>
    viewChatId ? list?.find((c) => c.id === viewChatId)?.type : undefined,
  );
  const effectiveThreadType = threadType ?? storeThreadType ?? archivedThreadType;

  const displayEntries = useDisplayEntries(blocks, busy);
  const isStopping = !!(viewChatId && stopping[viewChatId]);
  const working = busy && !blocked;
  const turnActive = working || isStopping;
  const hasActiveWorkTail =
    working && displayEntries.length > 0 && displayEntries[displayEntries.length - 1]?.kind === "work";
  const showTrailingLivePhase = turnActive && !hasActiveWorkTail;
  const transcriptGroups = useMemo(
    () => groupTranscriptEntries(displayEntries, turnActive),
    [displayEntries, turnActive],
  );
  const trailingGroupIsActiveTurn =
    transcriptGroups.length > 0 &&
    transcriptGroups[transcriptGroups.length - 1]?.kind === "agent_turn" &&
    (transcriptGroups[transcriptGroups.length - 1] as { kind: "agent_turn"; active: boolean }).active;
  const activeTurnStart = useMemo(() => {
    for (let i = blocks.length - 1; i >= 0; i -= 1) {
      const b = blocks[i]!;
      if (b.kind === "user" && !b.queued) return b.ts;
    }
    return undefined;
  }, [blocks]);

  // Arm the phase-in reveal while a turn is live so that on frame 0 when
  // `busy` flips false, `.guild-message-reveal` is already attached before the
  // browser paints (zero 1-frame opacity pop). Never fires on historical opens.
  const [armedReveal, setArmedReveal] = useState<{ chatId: string | null; active: boolean }>({
    chatId: viewChatId,
    active: busy,
  });
  useLayoutEffect(() => {
    if (busy) {
      setArmedReveal((prev) =>
        prev.chatId === viewChatId && prev.active ? prev : { chatId: viewChatId, active: true },
      );
      return;
    }
    if (armedReveal.chatId !== viewChatId) {
      setArmedReveal({ chatId: viewChatId, active: false });
    }
  }, [viewChatId, busy, armedReveal.chatId]);

  const revealKey = useMemo(() => {
    if (busy || !armedReveal.active || armedReveal.chatId !== viewChatId) return null;
    for (let i = displayEntries.length - 1; i >= 0; i -= 1) {
      const entry = displayEntries[i]!;
      if (entry.kind === "plain" && entry.b.kind === "user" && !entry.b.queued) return null;
      if (entry.kind === "plain" && entry.b.kind === "text" && !entry.b.posted && !entry.intermediate) {
        return entry.b.key;
      }
    }
    return null;
  }, [busy, armedReveal, viewChatId, displayEntries]);

  // Ordered user turns for the left-side message-to-message rail.
  const turnItems = useMemo<TurnRailItem[]>(() => {
    const out: TurnRailItem[] = [];
    for (const b of blocks) {
      if (b.kind !== "user" || b.queued) continue;
      const singleLine = b.text.replace(/\s+/g, " ").trim();
      const preview =
        singleLine || (b.attachments && b.attachments.length > 0 ? `${b.attachments.length} attachment(s)` : "Message");
      out.push({ key: userTurnId(b), index: out.length + 1, preview, working: false, ts: b.ts });
    }
    if (busy && out.length > 0) {
      out[out.length - 1]!.working = true;
    }
    return out;
  }, [blocks, busy]);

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

  // The transcript is the expensive subtree: every keystroke in the
  // composer re-renders the view, and a long thread holds thousands of
  // markdown blocks. Memoizing the element list keeps those elements
  // identical across prompt edits, so React bails out of the transcript.
  const lastBlockIndex = blocks.length - 1;
  const answers = useMemo(() => {
    const after = answersAfter(blocks);
    return new Map(blocks.map((b, i) => [b.key, after[i] ?? null]));
  }, [blocks]);
  const firstTextKey = useMemo(() => {
    const found = displayEntries.find((e) => e.kind === "plain" && e.b.kind === "text");
    return found?.kind === "plain" ? found.b.key : null;
  }, [displayEntries]);
  const lastEntry = displayEntries.length > 0 ? displayEntries[displayEntries.length - 1] : undefined;
  const firstEntry = displayEntries.length > 0 ? displayEntries[0] : undefined;

  // Partition transcript groups into stable per-turn sections (each starting
  // at a non-queued user message) so every turn keeps its own DOM container
  // across submits and server echoes — earlier turns never unmount/remount
  // when a new turn stages.
  const turnSections = useMemo(() => {
    const sections: { key: string; userTurnId: string | null; groups: typeof transcriptGroups }[] = [];
    let current: { key: string; userTurnId: string | null; groups: typeof transcriptGroups } | null = null;
    for (const g of transcriptGroups) {
      if (g.kind === "item" && g.entry.kind === "plain" && g.entry.b.kind === "user") {
        const id = userTurnId(g.entry.b);
        current = { key: `turn-section-${id}`, userTurnId: id, groups: [g] };
        sections.push(current);
      } else {
        if (!current) {
          current = { key: "turn-section-leading", userTurnId: null, groups: [] };
          sections.push(current);
        }
        current.groups.push(g);
      }
    }
    return sections;
  }, [transcriptGroups]);

  const mentionableSpaces = useMentionableSpaces();
  const sectionElements = useMemo(() => {
    const trailingElements = (
      <>
        {showTrailingLivePhase && !trailingGroupIsActiveTurn && (
          <div data-agent-turn className={AGENT_TURN_CLASS}>
            <div className="min-h-7">
              <LivePhaseRow
                phase={phase}
                stopping={isStopping}
                turnStart={activeTurnStart}
                phaseStartedAt={phaseStartedAt}
              />
            </div>
          </div>
        )}
        {/* The running part of the chat's thread subtree; the nodes
            arrive on the member socket. */}
        <RunningSubagents nodes={subagentNodes} onOpen={onOpenChildChat} />
        {/* in-progress /compact line: replaced by the durable
            "Context compacted" card when the event lands. Uses the
            exact FRAME_ROW_CLASS 28px chrome geometry as CompactionCard. */}
        {compacting && (
          <div className={`${FRAME_ROW_CLASS} text-muted-foreground`}>
            <Spinner className="size-3.5 shrink-0" />
            <span>Compacting thread…</span>
          </div>
        )}
      </>
    );

    const renderEntry = (e: ViewEntry) => {
      if (e.kind === "work") {
        const containsExpandTarget = expandSeq !== null && e.run.some((b) => b.seq === expandSeq);
        return (
          <WorkedForBlock
            key={`work-${e.run[0]!.key}`}
            run={e.run}
            active={working && e === lastEntry}
            stopping={isStopping}
            turnStart={e.turnStart}
            truncated={hasMore && e === firstEntry}
            forceOpen={containsExpandTarget}
          >
            {e.run.map((b) =>
              b.kind === "reasoning" ? (
                <ReasoningFrame
                  key={b.key}
                  text={b.reasoningText ?? ""}
                  live={working && b.key === blocks[lastBlockIndex]?.key}
                />
              ) : b.kind === "text" ? (
                // An intermediate or in-flight message tucked behind the
                // worked-for row, in arrival order.
                <TextBlock
                  key={b.key}
                  b={b}
                  live={working && b.key === blocks[lastBlockIndex]?.key}
                  answer={answers.get(b.key) ?? null}
                  showInterrupted={!busy}
                  intermediate
                  inWorkRun
                  showStamp={false}
                  highlighted={highlightedSeq !== null && b.seq === highlightedSeq}
                  origin={null}
                  onOpenOrigin={onOpenChat}
                />
              ) : b.kind === "tool" && b.tool ? (
                <ToolFrame key={b.key} t={b.tool} />
              ) : b.kind === "child_spawn" && b.childSpawn ? (
                <SubagentSpawnRecord key={b.key} block={b.childSpawn} onOpen={onOpenChildChat} />
              ) : b.kind === "child_result" && b.childResult ? (
                <SubagentResultRecord key={b.key} block={b.childResult} onOpen={onOpenChildChat} />
              ) : b.kind === "child_closed" && b.childClosed ? (
                <SubagentClosedRecord key={b.key} block={b.childClosed} onOpen={onOpenChildChat} />
              ) : null,
            )}
          </WorkedForBlock>
        );
      }
      if (e.b.kind === "user") {
        const isHighlighted = highlightedSeq !== null && e.b.seq === highlightedSeq;
        const turnId = userTurnId(e.b);
        const automated = detectAutomatedTrigger(e.b, { threadType: effectiveThreadType });
        if (automated) {
          return (
            <AutomatedTriggerBlock
              key={turnId}
              block={e.b}
              turnId={turnId}
              label={automated.label}
              highlighted={isHighlighted}
              mentionableSpaces={mentionableSpaces}
              onNavigatePath={onNavigatePath}
            />
          );
        }
        return (
          <div
            key={turnId}
            data-user-turn={turnId}
            data-message-seq={e.b.seq}
            className={
              isHighlighted
                ? "group ml-auto w-fit max-w-[80%] guild-message-highlight p-1.5"
                : "group ml-auto w-fit max-w-[80%]"
            }
          >
            <div
              className={`rounded-2xl bg-[var(--chat-user-message,var(--secondary))] px-4 py-2.5 text-base leading-[1.85] ${WRAP_ANYWHERE}`}
            >
              {e.b.text && <UserMessageText text={e.b.text} items={mentionableSpaces} onNavigatePath={onNavigatePath} />}
              {e.b.attachments && e.b.attachments.length > 0 && (
                <div className="mt-1 flex max-w-full flex-wrap items-start justify-end gap-2">
                  {e.b.attachments
                    .filter((a) => a.modality === "image")
                    .map((a) => (
                      <AttachmentImageThumb key={a.id} att={a} />
                    ))}
                  {e.b.attachments
                    .filter((a) => a.modality !== "image")
                    .map((a) => (
                      <AttachmentFileChip key={a.id} att={a} />
                    ))}
                </div>
              )}
            </div>
            <MessageStamp ts={e.b.ts} copyText={e.b.text} />
          </div>
        );
      }
      if (e.b.kind === "question" && e.b.question) {
        return (
          (e.b.question.answers || readOnly || !busy) && (
            <QuestionCard key={e.b.key} question={e.b.question} chatId={null} />
          )
        );
      }
      if (e.b.kind === "approval" && e.b.approval) {
        return <ApprovalCard key={e.b.key} a={e.b.approval} chatId={readOnly ? null : viewChatId} />;
      }
      if (e.b.kind === "compaction" && e.b.compaction) {
        return <CompactionCard key={e.b.key} c={e.b.compaction} />;
      }
      if (e.b.kind === "error") {
        // A failed turn reads as a quiet line, not an alarm card: the text
        // is a plain sentence, and the turn is over.
        return (
          <div key={e.b.key} className="w-fit text-sm text-muted-foreground">
            {e.b.text}
          </div>
        );
      }
      return (
        <TextBlock
          key={e.b.key}
          b={e.b}
          live={busy && e === lastEntry}
          answer={answers.get(e.b.key) ?? null}
          showInterrupted={!busy}
          intermediate={e.intermediate}
          showStamp={!e.unsettled}
          highlighted={highlightedSeq !== null && e.b.seq === highlightedSeq}
          reveal={revealKey !== null && e.b.key === revealKey}
          origin={!originAsThreadLink && e.b.key === firstTextKey ? originLink : null}
          onOpenOrigin={onOpenChat}
        />
      );
    };

    const renderGroup = (group: (typeof transcriptGroups)[number]) => {
      if (group.kind === "item") return renderEntry(group.entry);
      const showLiveRowInGroup = showTrailingLivePhase && group.active;
      return (
        <div key={group.key} data-agent-turn className={AGENT_TURN_CLASS}>
          {group.entries.map(renderEntry)}
          {showLiveRowInGroup && (
            <div className="min-h-7">
              <LivePhaseRow
                phase={phase}
                stopping={isStopping}
                turnStart={activeTurnStart}
                phaseStartedAt={phaseStartedAt}
              />
            </div>
          )}
        </div>
      );
    };

    const lastIdx = turnSections.length - 1;
    return turnSections.map((section, idx) => {
      const isLast = idx === lastIdx;
      return (
        <div key={section.key} data-turn-section={section.userTurnId ?? undefined} className="flex flex-col gap-6">
          {section.groups.map(renderGroup)}
          {isLast ? trailingElements : null}
        </div>
      );
    });
  }, [
    turnSections,
    trailingGroupIsActiveTurn,
    subagentNodes,
    compacting,
    hasMore,
    busy,
    working,
    viewChatId,
    readOnly,
    isStopping,
    showTrailingLivePhase,
    phase,
    activeTurnStart,
    phaseStartedAt,
    lastBlockIndex,
    blocks,
    onOpenChildChat,
    onOpenChat,
    onNavigatePath,
    originLink,
    originAsThreadLink,
    firstTextKey,
    firstEntry,
    lastEntry,
    answers,
    highlightedSeq,
    expandSeq,
    revealKey,
    mentionableSpaces,
    effectiveThreadType,
  ]);

  if (blocks.length === 0) {
    if (loading) return <ThreadSkeleton />;
    if (!viewChatId) return <div className="flex-1" />;
    return (
      <div className="flex flex-1 flex-col items-center justify-center px-4 pb-32 py-8">
        <p className="text-muted-foreground">No messages in this thread yet.</p>
      </div>
    );
  }

  return (
    <div className="relative flex min-h-0 flex-1 flex-col">
      {navigating && <ThreadProgress />}
      <TurnRail
        items={turnItems}
        activeKey={effectiveActiveTurnKey}
        onSelect={handleRailSelect}
        onScrub={scroll.scrubToTurn ? handleRailScrub : undefined}
      />
      <FrameToggleContext.Provider value={scroll.onFrameToggle}>
        <div
          ref={scroll.pane}
          data-scrollable
          className="min-h-0 flex-1 overflow-x-clip overflow-y-auto overscroll-none [overflow-anchor:none] [scrollbar-gutter:stable] md:pl-7 md:pr-2 lg:px-8"
          onScroll={handlePaneScroll}
        >
          <div
            ref={scroll.setContentEl}
            className={`${CHAT_COLUMN_CLASS} flex flex-col gap-6 px-4 pt-[calc(var(--spacing)*20+env(safe-area-inset-top))] text-sm text-[var(--chat-foreground)] [&_strong]:text-foreground [&_b]:text-foreground`}
            style={{ paddingBottom: scroll.composerH + 8 }}
          >
            {originLink && originAsThreadLink && (
              <div className="flex justify-start">
                <button
                  type="button"
                  onClick={() => onOpenChat(originLink.chat_id)}
                  className="flex w-fit items-center gap-1.5 rounded-lg border border-border px-2.5 py-1 text-sm text-muted-foreground hover:bg-muted hover:text-foreground"
                >
                  <Icon icon={CornerUpLeftIcon} className="size-3.5 shrink-0" aria-hidden="true" />
                  <FadeText>Latest routine run</FadeText>
                  <FadeText className="max-w-56 text-foreground">{originLink.title}</FadeText>
                </button>
              </div>
            )}
            {hasMore && (
              <div data-earlier-loader className="flex justify-center">
                <Button
                  variant="ghost"
                  size="sm"
                  className="text-muted-foreground"
                  disabled={loadingEarlier}
                  onClick={onLoadEarlier}
                >
                  {loadingEarlier ? "Loading earlier messages…" : "Load earlier messages"}
                </Button>
              </div>
            )}
            {sectionElements}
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
