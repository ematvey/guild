// Channel Task Detail Drawer (`/channels/<id>/board/<task_id>`): Linear-style
// distraction-free title & description canvas, borderless key-value property
// rows with inline dropdown pickers, agent run callout, and `Esc` to close.

import { TaskSharedWork } from "./TaskSharedWork";
import { TaskSwarmOptionsDialog, swarmAssignment, type SwarmChoice } from "./TaskSwarmOptions";
import { useCallback, useEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent } from "react";
import {
  Add01Icon,
  AlertCircleIcon,
  ArrowDown01Icon,
  ArrowRight01Icon,
  ArrowRight02Icon,
  Cancel01Icon,
  CheckmarkCircle02Icon,
  Delete02Icon,
  FlashIcon,
  Folder01Icon,
  HashtagIcon,
  LinkSquare01Icon,
  LockIcon,
  Message01Icon,
  MoreHorizontalIcon,
  PencilEdit02Icon,
  Robot01Icon,
  Tick02Icon,
  UserGroupIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@guild/ui/components/alert-dialog";
import { toast } from "sonner";
import { getBoard, listBoardStatusesByBoard, type Board } from "../../lib/api/boards";
import {
  claimTask,
  deleteTask,
  getTaskSwarm,
  listBoardStatuses,
  listTaskComments,
  postTaskComment,
  updateTask,
  type BoardStatus,
  type ChannelTask,
  type ChannelTaskAssigneeType,
  type ChannelTaskStatus,
  type TaskComment,
  type TaskSwarmState,
} from "../../lib/api/channel-tasks";
import { TaskResponsibility } from "./TaskResponsibility";
import type { ChannelMember } from "../../lib/api/channels";
import { listSwarms, type AgentSwarm } from "../../lib/api/swarms";
import { ResizeHandle, useResizableWidth } from "../../components/ResizeHandle";
import { RememberAnswer } from "./RememberAnswer";
import { strategies } from "../../lib/api/coordination";
import { ApiError } from "../../lib/api/request";
import { TaskReviewBar, TaskSwarmRoster } from "./TaskSwarmPanel";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import {
  setSyncedBoardStatuses,
  setSyncedSwarms,
  useSyncedBoardStatuses,
  useSyncedBoards,
  useSyncedSwarms,
  useSyncedTaskDetail,
  useTaskDetailReconnectEpoch,
} from "../../lib/workspace-sync-store";
import { chatStatusStore, chatsStore, projectsStore } from "../thread/chat-stores";
import { isImeEnter } from "../thread/route";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import { useWorkProfiles } from "../thread/work-profiles-store";
import { CHANNEL_TASK_COLUMNS, TaskStatusIcon, formatTaskIdentifier, getTaskStatusMeta } from "./ChannelBoardView";
import { isInlineImageType } from "./ChannelAttachments";
import { ChannelAuthorTrigger, ChannelMessageBody, navigateInternalPath } from "./ChannelMentions";
import type { DeepLinkHashTarget } from "./ChannelThreadDrawer";
import {
  EntityComposer,
  type EntityComposerHandle,
  type EntityComposerSendPayload,
  type ExtraMentionCandidate,
} from "./EntityComposer";
import { useChannelList } from "./channels-store";
import { channelTasksStore, removeChannelTask, upsertChannelTask } from "./channel-tasks-store";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";

const PROPERTIES_RAIL_WIDTH_KEY = "guild.channel.taskPropertiesWidth";

function formatSwarmSummary(swarm: AgentSwarm): string {
  const parts: string[] = [];
  if (swarm.lead_profile?.label) {
    parts.push(swarm.lead_profile.label);
  }
  const participantCount = swarm.participants?.length || swarm.participant_profile_ids?.length || 0;
  if (participantCount > 0) {
    parts.push(`${participantCount} ${participantCount === 1 ? "participant" : "participants"}`);
  }
  if (parts.length > 0) return parts.join(" · ");
  return swarm.slug ? `@${swarm.slug}` : "";
}

function formatShortDate(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  return (
    date.toLocaleDateString([], { month: "short", day: "numeric" }) +
    " " +
    date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })
  );
}

function formatRelativeTime(iso: string): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "";
  const diffSec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (diffSec < 60) return "now";
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin}m`;
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return `${diffHr}h`;
  const diffDay = Math.floor(diffHr / 24);
  if (diffDay < 14) return `${diffDay}d`;
  return new Date(ts).toLocaleDateString([], { month: "short", day: "numeric" });
}

function classifyAgentRunEvent(item: TaskComment): "started" | "finished" | "failed" | null {
  const lower = item.body.trim().toLowerCase();
  if (!lower) return null;
  if (
    lower.includes("failed") ||
    lower.includes("could not be completed") ||
    lower.includes("run cancelled") ||
    lower.includes("run canceled")
  ) {
    return item.author_profile_id || lower.includes("run") ? "failed" : null;
  }
  if (
    lower.startsWith("started run") ||
    lower.includes("started a run") ||
    (item.author_profile_id && lower === "claimed this task")
  ) {
    return "started";
  }
  if (
    lower.startsWith("finished run") ||
    lower.includes("finished a run") ||
    lower.startsWith("completed task") ||
    lower.startsWith("completed run")
  ) {
    return "finished";
  }
  return null;
}

interface TaskCommentMetadata {
  chat_id?: string | null;
  message_seq?: number | string | null;
  origin_chat_id?: string | null;
  origin_message_seq?: number | string | null;
  event_type?: "task_created" | "task_updated" | string;
  changed_fields?: string[];
  title?: string;
  description?: string;
  previous_title?: string;
  previous_description?: string;
  author_kind?: "user" | "agent" | string;
  author_id?: string;
  author_label?: string;
}

function getCommentMetadata(item: TaskComment): TaskCommentMetadata | null {
  const raw = (item as TaskComment & { metadata?: TaskCommentMetadata | null }).metadata;
  if (!raw || typeof raw !== "object") return null;
  return raw;
}

function parsePositiveSeq(raw: unknown): number | null {
  if (typeof raw === "number" && Number.isSafeInteger(raw) && raw >= 1) return raw;
  if (typeof raw === "string" && /^\d+$/.test(raw.trim())) {
    const n = Number(raw.trim());
    if (Number.isSafeInteger(n) && n >= 1) return n;
  }
  return null;
}

function commentChatId(item: TaskComment): string | null {
  const raw = item as TaskComment & { chat_id?: string | null; run_chat_id?: string | null };
  const meta = getCommentMetadata(item);
  const metaChatId = typeof meta?.chat_id === "string" && meta.chat_id.trim() ? meta.chat_id.trim() : null;
  return metaChatId || raw.chat_id || raw.run_chat_id || null;
}

function commentMessageSeq(item: TaskComment): number | null {
  const meta = getCommentMetadata(item);
  return parsePositiveSeq(meta?.message_seq);
}

function commentOriginLink(item: TaskComment): { chatId: string; messageSeq: number } | null {
  const meta = getCommentMetadata(item);
  const chatId = typeof meta?.origin_chat_id === "string" ? meta.origin_chat_id.trim() : "";
  const messageSeq = parsePositiveSeq(meta?.origin_message_seq);
  if (!chatId || messageSeq === null) return null;
  return { chatId, messageSeq };
}

type TaskAuditEventMetadata = TaskCommentMetadata;

function getTaskAuditMetadata(item: TaskComment): TaskAuditEventMetadata | null {
  const raw = getCommentMetadata(item);
  if (!raw) return null;
  if (raw.event_type !== "task_created" && raw.event_type !== "task_updated") return null;
  return raw;
}

function formatAuditEventAction(meta: TaskAuditEventMetadata): string {
  if (meta.event_type === "task_created") {
    return "created task";
  }
  const fields = Array.isArray(meta.changed_fields) ? meta.changed_fields : [];
  const hasTitle = fields.includes("title");
  const hasDesc = fields.includes("description");
  if (hasTitle && hasDesc) {
    return meta.description?.trim() ? "updated title and description" : "updated title and cleared description";
  }
  if (hasTitle) return "updated title";
  if (hasDesc) return meta.description?.trim() ? "updated description" : "cleared description";
  return "updated task";
}

function TaskAuditEventRow({
  item,
  meta,
  members,
  highlighted = false,
  onMention,
  onOpenTask,
  onOpenChat,
  onJumpToEvent,
}: {
  item: TaskComment;
  meta: TaskAuditEventMetadata;
  members: ChannelMember[];
  highlighted?: boolean;
  onMention: (handle: string) => void;
  onOpenTask?: (taskId: string) => void;
  onOpenChat?: (chatId: string, messageSeq?: number | null) => void;
  onJumpToEvent: (eventId: string) => void;
}) {
  const isCreated = meta.event_type === "task_created";
  const fields = Array.isArray(meta.changed_fields) ? meta.changed_fields : [];
  const showTitle = isCreated ? Boolean(meta.title?.trim()) : fields.includes("title") && Boolean(meta.title?.trim());
  const showDesc = isCreated ? Boolean(meta.description?.trim()) : fields.includes("description");
  const hasSnapshot = showTitle || showDesc;
  const [expanded, setExpanded] = useState(true);
  const authorLabel = item.author_label || meta.author_label || "";
  const originLink = commentOriginLink(item);

  return (
    <div
      id={`event-${item.id}`}
      data-item-id={item.id}
      className={`space-y-1.5 rounded-md text-xs text-muted-foreground transition-colors ${
        highlighted ? "bg-blue-500/10 ring-1 ring-blue-500/30 p-1.5 -m-1.5" : ""
      }`}
    >
      <div className="flex items-start gap-2">
        <span className="mt-0.5 flex size-4 shrink-0 items-center justify-center text-muted-foreground/80">
          <Icon icon={isCreated ? Add01Icon : PencilEdit02Icon} className="size-3.5" aria-hidden="true" />
        </span>
        <div className="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-1 leading-relaxed">
          {authorLabel && <strong className="font-medium text-foreground/80">{authorLabel}</strong>}
          <span>{formatAuditEventAction(meta)}</span>
          {item.created_at && (
            <span className="text-muted-foreground/75">
              {"· "}
              <a
                href={`#event-${encodeURIComponent(item.id)}`}
                onClick={(e) => {
                  e.preventDefault();
                  onJumpToEvent(item.id);
                }}
                title={`Permalink · ${formatShortDate(item.created_at)}`}
                className="transition-colors hover:text-foreground hover:underline"
              >
                <time dateTime={item.created_at}>{formatRelativeTime(item.created_at)}</time>
              </a>
            </span>
          )}
          {hasSnapshot && (
            <>
              <span className="text-muted-foreground/75">·</span>
              <button
                type="button"
                onClick={() => setExpanded((v) => !v)}
                className="inline-flex items-center gap-0.5 text-muted-foreground transition-colors hover:text-foreground"
                aria-expanded={expanded}
              >
                <Icon
                  icon={expanded ? ArrowDown01Icon : ArrowRight01Icon}
                  className="size-3 shrink-0"
                  aria-hidden="true"
                />
                <span>{expanded ? "Hide" : "Details"}</span>
              </button>
            </>
          )}
          {originLink && onOpenChat && (
            <>
              <span className="text-muted-foreground/75">·</span>
              <button
                type="button"
                onClick={() => onOpenChat(originLink.chatId, originLink.messageSeq)}
                className="inline-flex items-center gap-0.5 align-baseline font-medium text-blue-600 transition-colors hover:underline dark:text-blue-400"
              >
                <span>Open thread</span>
                <Icon icon={ArrowRight02Icon} className="size-3 shrink-0" aria-hidden="true" />
              </button>
            </>
          )}
        </div>
      </div>
      {hasSnapshot && expanded && (
        <div className="ml-6 space-y-1.5 border-l-2 border-border/60 pl-3 py-0.5 text-xs text-muted-foreground">
          {showTitle && (
            <div className="leading-snug">
              {!isCreated && meta.previous_title && meta.previous_title !== meta.title && (
                <span className="mr-1.5 line-through text-muted-foreground/60">{meta.previous_title}</span>
              )}
              <span className="font-medium text-foreground/85">{meta.title}</span>
            </div>
          )}
          {showDesc &&
            (meta.description?.trim() ? (
              <ChannelMessageBody
                body={meta.description}
                className="text-xs leading-relaxed text-muted-foreground [&_p]:text-xs [&_p]:leading-relaxed [&_li]:text-xs [&_li]:leading-relaxed [&_td]:text-xs [&_th]:text-xs [&_code]:text-2xs [&_h1]:text-xs [&_h2]:text-xs [&_h3]:text-xs"
                members={members}
                onNavigatePath={navigateInternalPath}
                onMention={onMention}
                onOpenTask={onOpenTask}
              />
            ) : (
              <p className="italic text-muted-foreground/70">Description cleared</p>
            ))}
        </div>
      )}
    </div>
  );
}

type ReplyTarget = TaskComment & { decisionAssignmentId?: string };

export function ChannelTaskDrawer({
  channelId = null,
  board = null,
  onOpenBoard,
  taskId,
  tasks,
  loaded = true,
  hashTarget = null,
  swarms: swarmsProp,
  embedded = false,
  onClose,
  onOpenTask,
  onOpenChat,
  onOpenSourceMessage,
  onDecisionDraftChange,
}: {
  channelId?: string | null;
  board?: Board | null;
  onOpenBoard?: (boardId: string) => void;
  taskId: string;
  tasks: ChannelTask[];
  loaded?: boolean;
  hashTarget?: DeepLinkHashTarget | null;
  swarms?: AgentSwarm[];
  embedded?: boolean;
  onClose: () => void;
  onOpenTask?: (taskId: string) => void;
  onOpenChat?: (chatId: string, messageSeq?: number | null) => void;
  onOpenSourceMessage?: (messageId: string) => void;
  onDecisionDraftChange?: (active: boolean) => void;
}) {
  const task = useMemo(() => tasks.find((t) => t.id === taskId) ?? null, [tasks, taskId]);
  const otherTasks = useMemo(() => tasks.filter((t) => t.id !== taskId), [tasks, taskId]);
  const blockedByTask = useMemo(
    () => (task?.blocked_by_task_id ? (tasks.find((t) => t.id === task.blocked_by_task_id) ?? null) : null),
    [tasks, task?.blocked_by_task_id],
  );
  const { profiles } = useWorkProfiles();
  const chats = chatsStore.use();
  const chatStatus = chatStatusStore.use();
  const linkedChat = useMemo(
    () => (task?.chat_id ? ((chats ?? []).find((c) => c.id === task.chat_id) ?? null) : null),
    [chats, task?.chat_id],
  );
  const linkedChatStatus = task?.chat_id ? chatStatus[task.chat_id] : undefined;
  const agentInstanceLabel = task?.chat_title?.trim() || linkedChat?.title?.trim() || task?.assignee_label || "";
  const [highlightedCommentId, setHighlightedCommentId] = useState<string | null>(null);
  const highlightTimerRef = useRef<number | null>(null);
  const lastScrolledHashRef = useRef<string | null>(null);
  const scrollAndHighlightItem = useCallback(
    (itemId: string, kind: "comment" | "event" = "comment", updateHash = false) => {
      const container = bodyScrollerRef.current ?? document;
      const el =
        document.getElementById(`${kind}-${itemId}`) ??
        document.getElementById(`comment-${itemId}`) ??
        document.getElementById(`event-${itemId}`) ??
        container.querySelector<HTMLElement>(`[data-item-id="${CSS.escape(itemId)}"]`);
      if (!el) return false;
      if (updateHash && typeof window !== "undefined") {
        const nextHash = `#${kind}-${encodeURIComponent(itemId)}`;
        if (window.location.hash !== nextHash) {
          window.history.replaceState(null, "", `${window.location.pathname}${window.location.search}${nextHash}`);
          const evt =
            typeof HashChangeEvent === "function" ? new HashChangeEvent("hashchange") : new Event("hashchange");
          window.dispatchEvent(evt);
        }
      }
      const available = bodyScrollerRef.current?.clientHeight || window.innerHeight;
      el.scrollIntoView({ behavior: "smooth", block: el.offsetHeight > available ? "start" : "center" });
      setHighlightedCommentId(itemId);
      if (highlightTimerRef.current !== null) {
        window.clearTimeout(highlightTimerRef.current);
      }
      highlightTimerRef.current = window.setTimeout(() => {
        highlightTimerRef.current = null;
        setHighlightedCommentId((cur) => (cur === itemId ? null : cur));
      }, 1800);
      return true;
    },
    [],
  );
  // Rich messages above a deep link can grow as Markdown finishes rendering.
  // Keep the highlighted target in view until the reader takes over scrolling.
  useEffect(() => {
    const scroller = bodyScrollerRef.current;
    const content = scroller?.firstElementChild;
    if (!highlightedCommentId || !scroller || !content || typeof ResizeObserver === "undefined") return;
    const target =
      document.getElementById(`comment-${highlightedCommentId}`) ??
      document.getElementById(`event-${highlightedCommentId}`);
    if (!target || !content.contains(target)) return;
    const observer = new ResizeObserver(() => {
      const top = target.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
      if (top < 0 || top + Math.min(target.offsetHeight, scroller.clientHeight) > scroller.clientHeight) {
        target.scrollIntoView({
          behavior: "instant",
          block: target.offsetHeight > scroller.clientHeight ? "start" : "center",
        });
      }
    });
    observer.observe(content);
    const stop = () => observer.disconnect();
    const events = ["wheel", "touchstart", "pointerdown", "keydown"];
    for (const event of events) scroller.addEventListener(event, stop);
    return () => {
      stop();
      for (const event of events) scroller.removeEventListener(event, stop);
    };
  }, [highlightedCommentId]);
  const jumpToComment = useCallback(
    (commentId: string) => {
      scrollAndHighlightItem(commentId, "comment", true);
    },
    [scrollAndHighlightItem],
  );
  const jumpToEvent = useCallback(
    (eventId: string) => {
      scrollAndHighlightItem(eventId, "event", true);
    },
    [scrollAndHighlightItem],
  );
  useEffect(
    () => () => {
      if (highlightTimerRef.current !== null) {
        window.clearTimeout(highlightTimerRef.current);
      }
    },
    [],
  );
  const projects = projectsStore.use() ?? [];
  const channels = useChannelList() ?? [];

  const selectedProject = useMemo(
    () => (task?.project_id ? (projects.find((p) => p.id === task.project_id) ?? null) : null),
    [projects, task?.project_id],
  );
  const selectedChannel = useMemo(
    () => (task?.channel_id ? (channels.find((c) => c.id === task.channel_id) ?? null) : null),
    [channels, task?.channel_id],
  );

  const [title, setTitle] = useState(task?.title ?? "");
  const [description, setDescription] = useState(task?.description ?? "");
  const [savingText, setSavingText] = useState(false);
  const [claiming, setClaiming] = useState(false);
  const [choosing, setChoosing] = useState<{ taskId: string; swarm: AgentSwarm } | null>(null);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const [allComments, setComments] = useState<TaskComment[]>([]);
  const [commentsLoaded, setCommentsLoaded] = useState(false);
  const [boardStatuses, setBoardStatuses] = useState<BoardStatus[]>([]);
  const [fetchedSwarms, setFetchedSwarms] = useState<AgentSwarm[]>([]);
  const [members, setMembers] = useState<ChannelMember[]>([]);
  const [swarm, setSwarm] = useState<TaskSwarmState | null>(null);
  const [swarmReloadTick, setSwarmReloadTick] = useState(0);
  const syncedTaskDetail = useSyncedTaskDetail(task?.id);
  const [showDMs, setShowDMs] = useState(false);
  const comments = useMemo(
    () => (showDMs ? allComments : allComments.filter((item) => !item.recipient_member_id && !item.recipient_handle)),
    [allComments, showDMs],
  );
  const [replyingTo, setReplyingTo] = useState<ReplyTarget | null>(null);

  const hasWorkingSwarmMember = Boolean(
    swarm?.members?.some(
      (m) =>
        m.status === "working" ||
        (m.chat_id != null && Boolean(chatStatus[m.chat_id]?.generating || chatStatus[m.chat_id]?.working)),
    ),
  );
  const isAgentWorking = Boolean(
    (task?.swarm_working ?? 0) > 0 ||
      hasWorkingSwarmMember ||
      linkedChatStatus?.generating ||
      linkedChatStatus?.working,
  );

  const titleRef = useRef<HTMLTextAreaElement>(null);
  const bodyScrollerRef = useRef<HTMLDivElement>(null);
  const commentComposerRef = useRef<EntityComposerHandle>(null);
  const commentStableKeysRef = useRef<Map<string, string>>(new Map());
  const activeTaskIdRef = useRef<string | undefined>(task?.id);
  activeTaskIdRef.current = task?.id;
  const failedReplyingToRef = useRef<ReplyTarget | null>(null);

  const {
    width: propertiesWidth,
    isResizing: isPropertiesResizing,
    startResize: startPropertiesResize,
    resetWidth: resetPropertiesWidth,
  } = useResizableWidth({
    storageKey: PROPERTIES_RAIL_WIDTH_KEY,
    defaultWidth: 288,
    min: 240,
    max: 440,
    edge: "left",
  });

  const effectiveChannelId = task?.channel_id ?? channelId ?? null;
  const taskBoardId = (task as (ChannelTask & { board_id?: string | null }) | null)?.board_id ?? null;
  const syncedBoards = useSyncedBoards();
  const syncedSwarms = useSyncedSwarms();
  const [fetchedBoard, setFetchedBoard] = useState<Board | null>(null);
  const resolvedBoard = useMemo(() => {
    if (!taskBoardId) return null;
    if (board && board.id === taskBoardId) return board;
    const fromSync = syncedBoards?.find((b) => b.id === taskBoardId) ?? null;
    if (fromSync) return fromSync;
    if (fetchedBoard && fetchedBoard.id === taskBoardId) return fetchedBoard;
    return null;
  }, [taskBoardId, board, syncedBoards, fetchedBoard]);
  const swarms = swarmsProp ?? syncedSwarms ?? fetchedSwarms;

  useEffect(() => {
    if (!taskBoardId || (board && board.id === taskBoardId) || syncedBoards?.some((b) => b.id === taskBoardId)) {
      setFetchedBoard(null);
      return;
    }
    let cancelled = false;
    void getBoard(taskBoardId)
      .then((b) => {
        if (!cancelled) setFetchedBoard(b);
      })
      .catch(() => {
        if (!cancelled) setFetchedBoard(null);
      });
    return () => {
      cancelled = true;
    };
  }, [taskBoardId, board, syncedBoards]);

  useEffect(() => {
    if (swarmsProp !== undefined || syncedSwarms !== null) return;
    let cancelled = false;
    void listSwarms()
      .then((rows) => {
        if (!cancelled) {
          const list = Array.isArray(rows) ? rows : [];
          setSyncedSwarms(list);
          setFetchedSwarms(list);
        }
      })
      .catch(() => {
        if (!cancelled) setFetchedSwarms([]);
      });
    return () => {
      cancelled = true;
    };
  }, [swarmsProp, syncedSwarms]);

  // Hash deep-linking for `#comment-<id>` and `#event-<id>`: scroll into view
  // and highlight on initial comments load, prop change, `hashchange`, or `popstate`.
  useEffect(() => {
    if (!commentsLoaded || typeof window === "undefined") return;
    const parseHashTarget = (): { kind: "comment" | "event"; id: string } | null => {
      if (hashTarget && (hashTarget.kind === "comment" || hashTarget.kind === "event") && hashTarget.value) {
        return { kind: hashTarget.kind, id: hashTarget.value };
      }
      const m = /^#(comment|event)-(.+)$/.exec(window.location.hash);
      if (!m?.[1] || !m?.[2]) return null;
      const kind = m[1] as "comment" | "event";
      try {
        return { kind, id: decodeURIComponent(m[2]) };
      } catch {
        return { kind, id: m[2] };
      }
    };
    const applyHash = (force: boolean) => {
      const target = parseHashTarget();
      if (!target) {
        lastScrolledHashRef.current = null;
        return;
      }
      const cacheKey = `${taskId}:${target.kind}:${target.id}`;
      if (!force && lastScrolledHashRef.current === cacheKey) return;
      if (
        !showDMs &&
        allComments.some((item) => item.id === target.id && (item.recipient_member_id || item.recipient_handle))
      ) {
        setShowDMs(true);
        return;
      }
      if (scrollAndHighlightItem(target.id, target.kind, false)) {
        lastScrolledHashRef.current = cacheKey;
      }
    };
    applyHash(false);
    const onNav = () => applyHash(true);
    window.addEventListener("hashchange", onNav);
    window.addEventListener("popstate", onNav);
    return () => {
      window.removeEventListener("hashchange", onNav);
      window.removeEventListener("popstate", onNav);
    };
  }, [taskId, commentsLoaded, allComments, hashTarget, scrollAndHighlightItem, showDMs]);

  const boardStatusScopeKey = taskBoardId
    ? `board:${taskBoardId}`
    : effectiveChannelId
      ? `channel:${effectiveChannelId}`
      : null;
  const syncedBoardStatuses = useSyncedBoardStatuses(boardStatusScopeKey);

  // Seed board or channel custom statuses once per scope; live updates arrive
  // over WebSocket via `workspace_sync(board_statuses)`.
  useEffect(() => {
    if (!boardStatusScopeKey) {
      setBoardStatuses([]);
      return;
    }
    if (syncedBoardStatuses !== null) {
      setBoardStatuses(syncedBoardStatuses);
      return;
    }
    let cancelled = false;
    const fetcher = taskBoardId ? listBoardStatusesByBoard(taskBoardId) : listBoardStatuses(effectiveChannelId!);
    void fetcher
      .then((list) => {
        setSyncedBoardStatuses(boardStatusScopeKey, list);
        if (!cancelled) setBoardStatuses(list);
      })
      .catch(() => {
        if (!cancelled) setBoardStatuses([]);
      });
    return () => {
      cancelled = true;
    };
  }, [taskBoardId, effectiveChannelId, boardStatusScopeKey, syncedBoardStatuses]);

  const statusOptions = useMemo(() => {
    if (boardStatuses.length > 0) {
      return boardStatuses.map((bs) => {
        const base = getTaskStatusMeta(bs.slug);
        return {
          ...base,
          status: bs.slug,
          label: bs.label || base.label,
        };
      });
    }
    return CHANNEL_TASK_COLUMNS;
  }, [boardStatuses]);

  const openLinkedThread = useCallback(
    (targetChatId: string, messageSeq?: number | null) => {
      const seq =
        typeof messageSeq === "number" && Number.isSafeInteger(messageSeq) && messageSeq >= 1 ? messageSeq : null;
      if (onOpenChat) {
        onOpenChat(targetChatId, seq);
        if (seq !== null && typeof window !== "undefined") {
          const nextHash = `#msg-${seq}`;
          if (window.location.hash !== nextHash) {
            window.history.replaceState(null, "", `${window.location.pathname}${window.location.search}${nextHash}`);
            const evt =
              typeof HashChangeEvent === "function" ? new HashChangeEvent("hashchange") : new Event("hashchange");
            window.dispatchEvent(evt);
          }
        }
      } else {
        const hash = seq !== null ? `#msg-${seq}` : "";
        navigateInternalPath(`/thread/${encodeURIComponent(targetChatId)}${hash}`);
      }
    },
    [onOpenChat],
  );
  const handleOpenBoard = useCallback(
    (bId: string) => {
      if (onOpenBoard) {
        onOpenBoard(bId);
      } else {
        navigateInternalPath(`/boards/${encodeURIComponent(bId)}`);
      }
    },
    [onOpenBoard],
  );
  const handleOpenTaskRef = useCallback(
    (targetTaskId: string) => {
      if (onOpenTask) {
        onOpenTask(targetTaskId);
        return;
      }
      const targetTask = (tasks.find((t) => t.id === targetTaskId) ?? channelTasksStore.get().byId[targetTaskId]) as
        | (ChannelTask & { board_id?: string | null })
        | undefined;
      const targetBoardId = targetTask?.board_id ?? taskBoardId;
      if (targetBoardId) {
        navigateInternalPath(`/boards/${encodeURIComponent(targetBoardId)}/tasks/${encodeURIComponent(targetTaskId)}`);
      } else if (targetTask?.channel_id ?? effectiveChannelId) {
        navigateInternalPath(
          `/channels/${encodeURIComponent((targetTask?.channel_id ?? effectiveChannelId)!)}/board/${encodeURIComponent(targetTaskId)}`,
        );
      } else {
        navigateInternalPath(`/tasks/${encodeURIComponent(targetTaskId)}`);
      }
    },
    [onOpenTask, tasks, taskBoardId, effectiveChannelId],
  );

  const handleMentionHandle = useCallback((handle: string) => {
    commentComposerRef.current?.insertMentionHandle(handle);
  }, []);

  const lastSyncedTaskIdRef = useRef<string | undefined>(task?.id);
  const lastSyncedTitleRef = useRef<string>(task?.title ?? "");
  const lastSyncedDescriptionRef = useRef<string>(task?.description ?? "");

  // Sync local drafts when switching tasks or receiving server updates,
  // without clobbering unsaved local edits while textDirty is true.
  useEffect(() => {
    const taskChanged = lastSyncedTaskIdRef.current !== task?.id;
    lastSyncedTaskIdRef.current = task?.id;
    if (taskChanged) {
      const nextTitle = task?.title ?? "";
      const nextDescription = task?.description ?? "";
      lastSyncedTitleRef.current = nextTitle;
      lastSyncedDescriptionRef.current = nextDescription;
      setTitle(nextTitle);
      setDescription(nextDescription);
      setDeleteOpen(false);
      return;
    }
    const wasDirty = title.trim() !== lastSyncedTitleRef.current || description !== lastSyncedDescriptionRef.current;
    if (!wasDirty) {
      const nextTitle = task?.title ?? "";
      const nextDescription = task?.description ?? "";
      lastSyncedTitleRef.current = nextTitle;
      lastSyncedDescriptionRef.current = nextDescription;
      setTitle(nextTitle);
      setDescription(nextDescription);
    }
  }, [task?.id, task?.title, task?.description]);

  // Auto-grow title textarea so long titles wrap cleanly across lines.
  useEffect(() => {
    const el = titleRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${el.scrollHeight}px`;
  }, [title, task?.id, embedded]);

  // Escape closes the drawer when not editing a field (disabled when embedded in Inbox).
  useEffect(() => {
    if (embedded) return;
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key !== "Escape" || deleteOpen || choosing || event.defaultPrevented) return;
      const target = event.target as HTMLElement | null;
      if (target && (target.tagName === "INPUT" || target.tagName === "TEXTAREA" || target.isContentEditable)) {
        target.blur();
        return;
      }
      onClose();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [onClose, deleteOpen, embedded, choosing]);

  // Reset activity state when switching tasks.
  useEffect(() => {
    setChoosing(null);
    setComments([]);
    setCommentsLoaded(false);
    setSwarm(null);
    setShowDMs(false);
    setReplyingTo(null);
    failedReplyingToRef.current = null;
    lastScrolledHashRef.current = null;
    setHighlightedCommentId(null);
    commentStableKeysRef.current.clear();
  }, [task?.id]);

  const taskDetailReconnectEpoch = useTaskDetailReconnectEpoch();

  // Apply live task_detail snapshots (swarm roster + comments) pushed over WS directly.
  useEffect(() => {
    if (!task?.id || !syncedTaskDetail) return;
    if (syncedTaskDetail.swarm !== undefined) {
      setSwarm(syncedTaskDetail.swarm);
    }
    const nextComments = syncedTaskDetail.comments_with_dms ?? syncedTaskDetail.comments;
    if (Array.isArray(nextComments)) {
      setComments(nextComments);
      setCommentsLoaded(true);
    }
  }, [task?.id, syncedTaskDetail]);

  // Seed Design A Swarm Roster once on initial mount (or manual reload / socket reconnect) if not yet pushed.
  useEffect(() => {
    if (!task?.id) return;
    if (syncedTaskDetail) return;
    let cancelled = false;
    void getTaskSwarm(task.id)
      .then((state) => {
        if (!cancelled) setSwarm(state);
      })
      .catch(() => {
        /* ignore swarm fetch error on older servers */
      });
    return () => {
      cancelled = true;
    };
  }, [task?.id, swarmReloadTick, taskDetailReconnectEpoch, syncedTaskDetail]);

  // Seed activity events & comments once on initial mount (or manual reload / socket reconnect) if not yet pushed.
  useEffect(() => {
    if (!task?.id) return;
    if (syncedTaskDetail) return;
    let cancelled = false;
    void listTaskComments(task.id, true)
      .then((list) => {
        if (cancelled) return;
        setComments(list);
        setCommentsLoaded(true);
      })
      .catch(() => {
        if (!cancelled) setCommentsLoaded(true);
      });
    return () => {
      cancelled = true;
    };
  }, [task?.id, swarmReloadTick, taskDetailReconnectEpoch, syncedTaskDetail]);

  const handleSendComment = useCallback(
    async ({ body, attachments: uploaded }: EntityComposerSendPayload) => {
      if (!task) return;
      const targetTaskId = task.id;
      const savedReplyingTo = replyingTo;
      const attachmentLines = uploaded.map((att) =>
        isInlineImageType(att.content_type) ? `![${att.filename}](${att.url})` : `[${att.filename}](${att.url})`,
      );
      const finalBody = [body, ...attachmentLines].filter(Boolean).join("\n\n");
      if (!finalBody) return;
      const tempId =
        typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
          ? `tmp-comment-${crypto.randomUUID()}`
          : `tmp-comment-${Date.now()}-${Math.random().toString(36).slice(2)}`;
      const parentId = savedReplyingTo?.id ?? null;
      const optimistic: TaskComment = {
        id: tempId,
        task_id: targetTaskId,
        kind: "comment",
        author_user_id: null,
        author_profile_id: null,
        author_label: "You",
        author_avatar_url: null,
        parent_comment_id: parentId,
        body: finalBody,
        created_at: new Date().toISOString(),
      };
      setReplyingTo(null);
      setComments((prev) => [...prev, optimistic]);
      requestAnimationFrame(() => {
        const scroller = bodyScrollerRef.current;
        if (scroller) scroller.scrollTop = scroller.scrollHeight;
      });
      try {
        const confirmed = await postTaskComment(
          targetTaskId,
          finalBody,
          parentId,
          savedReplyingTo?.decisionAssignmentId,
        );
        if (savedReplyingTo?.decisionAssignmentId) onDecisionDraftChange?.(false);
        if (activeTaskIdRef.current !== targetTaskId) return;
        commentStableKeysRef.current.set(confirmed.id, tempId);
        setComments((prev) => {
          const hasConfirmed = prev.some((c) => c.id === confirmed.id);
          if (hasConfirmed) {
            return prev.filter((c) => c.id !== tempId);
          }
          return prev.map((c) => (c.id === tempId ? confirmed : c));
        });
      } catch (err) {
        if (activeTaskIdRef.current === targetTaskId) {
          setComments((prev) => prev.filter((c) => c.id !== tempId));
          failedReplyingToRef.current = savedReplyingTo;
        }
        toast.error(
          savedReplyingTo?.decisionAssignmentId && err instanceof ApiError && err.status === 409
            ? "This question is no longer open. Your answer is still in the composer."
            : err instanceof Error
              ? err.message
              : "Could not post comment.",
        );
        throw err;
      }
    },
    [task, replyingTo, onDecisionDraftChange],
  );

  const handleSendCommentError = useCallback(() => {
    if (failedReplyingToRef.current) {
      setReplyingTo(failedReplyingToRef.current);
      failedReplyingToRef.current = null;
    }
  }, []);

  const textDirty = task !== null && (title.trim() !== task.title || description !== task.description);

  const saveTextChanges = useCallback(
    async (overrideDescription?: string) => {
      if (!task || savingText) return;
      const nextTitle = title.trim();
      const nextDescription = overrideDescription ?? description;
      if (!nextTitle) {
        setTitle(task.title);
        return;
      }
      if (nextTitle === task.title && nextDescription === task.description) return;
      setSavingText(true);
      try {
        const updated = await updateTask(task.id, {
          title: nextTitle,
          description: nextDescription,
        });
        lastSyncedTitleRef.current = updated.title;
        lastSyncedDescriptionRef.current = updated.description;
        setTitle(updated.title);
        setDescription(updated.description);
        upsertChannelTask(updated);
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not save task.");
      } finally {
        setSavingText(false);
      }
    },
    [task, title, description, savingText],
  );

  const revertTextChanges = useCallback(() => {
    if (!task || savingText) return;
    lastSyncedTitleRef.current = task.title;
    lastSyncedDescriptionRef.current = task.description;
    setTitle(task.title);
    setDescription(task.description);
  }, [task, savingText]);

  // Drawer-level Cmd/Ctrl+S saves dirty title/description edits from anywhere in the drawer.
  useEffect(() => {
    if (!task || !textDirty) return;
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.defaultPrevented) return;
      if ((event.metaKey || event.ctrlKey) && event.code === "KeyS") {
        event.preventDefault();
        void saveTextChanges();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [task, textDirty, saveTextChanges]);

  const handleTitleKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "s") {
      event.preventDefault();
      void saveTextChanges();
      return;
    }
    if (event.key === "Enter" && !isImeEnter(event)) {
      event.preventDefault();
    }
  };

  const handleStatusChange = async (nextStatus: ChannelTaskStatus) => {
    if (!task || nextStatus === task.status) return;
    const prev = task;
    upsertChannelTask({ ...task, status: nextStatus });
    try {
      const updated = await updateTask(task.id, { status: nextStatus });
      upsertChannelTask(updated);
    } catch (err) {
      upsertChannelTask(prev);
      toast.error(err instanceof Error ? err.message : "Could not update status.");
    }
  };

  const handleAssigneeChange = async (
    assignee_type: ChannelTaskAssigneeType,
    assignee_id: string | null,
    assignee_label: string,
    choice?: SwarmChoice,
  ) => {
    if (!task) return;
    if (task.assignee_type === assignee_type && task.assignee_id === assignee_id) return;
    const prev = task;
    upsertChannelTask({
      ...task,
      assignee_type,
      assignee_id,
      assignee_label,
      swarm_instance_slug: assignee_type === "swarm" ? task.swarm_instance_slug : undefined,
    });
    try {
      const updated = await updateTask(task.id, { assignee_type, assignee_id, ...swarmAssignment(choice ?? null) });
      upsertChannelTask(updated);
      if (assignee_type === "swarm") {
        setSwarmReloadTick((n) => n + 1);
      }
    } catch (err) {
      upsertChannelTask(prev);
      toast.error(err instanceof Error ? err.message : "Could not update assignee.");
    }
  };

  const handleProjectChange = async (project_id: string | null) => {
    if (!task || (task.project_id ?? null) === project_id) return;
    const prev = task;
    upsertChannelTask({ ...task, project_id });
    try {
      const updated = await updateTask(task.id, { project_id });
      upsertChannelTask(updated);
    } catch (err) {
      upsertChannelTask(prev);
      toast.error(err instanceof Error ? err.message : "Could not update project.");
    }
  };

  const handleChannelChange = async (nextChannelId: string | null) => {
    if (!task || (task.channel_id ?? null) === nextChannelId) return;
    const prev = task;
    upsertChannelTask({ ...task, channel_id: nextChannelId });
    try {
      const updated = await updateTask(task.id, { channel_id: nextChannelId });
      upsertChannelTask(updated);
    } catch (err) {
      upsertChannelTask(prev);
      toast.error(err instanceof Error ? err.message : "Could not update channel.");
    }
  };

  const handleDependencyChange = async (blocked_by_task_id: string | null) => {
    if (!task || blocked_by_task_id === task.blocked_by_task_id) return;
    const prev = task;
    upsertChannelTask({ ...task, blocked_by_task_id });
    try {
      const updated = await updateTask(task.id, { blocked_by_task_id });
      upsertChannelTask(updated);
    } catch (err) {
      upsertChannelTask(prev);
      toast.error(err instanceof Error ? err.message : "Could not update dependency.");
    }
  };

  const handleClaim = async () => {
    if (!task || claiming) return;
    setClaiming(true);
    try {
      const updated = await claimTask(task.id, task.claim_version);
      upsertChannelTask(updated);
      toast.success("Task claimed.");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not claim task.");
    } finally {
      setClaiming(false);
    }
  };

  const handleDelete = async () => {
    if (!task || deleting) return;
    setDeleting(true);
    try {
      await deleteTask(task.id);
      removeChannelTask(task.id);
      setDeleteOpen(false);
      onClose();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete task.");
    } finally {
      setDeleting(false);
    }
  };

  const statusMeta = useMemo(() => {
    if (!task) return null;
    const match = statusOptions.find((col) => col.status === task.status);
    return match ?? getTaskStatusMeta(task.status);
  }, [task, statusOptions]);
  const isSwarmAssignee = task?.assignee_type === "swarm" && Boolean(task.assignee_id);
  const isProfileAssignee = task?.assignee_type === "profile" && Boolean(task.assignee_id);
  const displayAssigneeLabel = isSwarmAssignee
    ? task?.swarm_instance_slug || task?.assignee_label || ""
    : task?.assignee_label || "";
  const hasAssignee = Boolean(task?.assignee_id && displayAssigneeLabel);
  const isSwarmRunning = Boolean(
    task &&
      ((task.swarm_working ?? 0) > 0 || hasWorkingSwarmMember || (task.assignee_type === "swarm" && isAgentWorking)),
  );
  const leadSwarmMember = useMemo(() => swarm?.members.find((m) => m.role === "lead") ?? null, [swarm?.members]);
  const swarmMentionCandidates = useMemo<ExtraMentionCandidate[]>(() => {
    if (!swarm?.members?.length) return [];
    return swarm.members
      .filter((m) => Boolean(m.handle?.trim()))
      .map((m) => ({
        id: m.id,
        handle: m.handle,
        label: `@${m.handle}`,
        secondary: [m.profile_label, m.role].filter(Boolean).join(" · "),
      }));
  }, [swarm?.members]);
  const parentTask = useMemo(
    () => (task?.parent_task_id ? (tasks.find((t) => t.id === task.parent_task_id) ?? null) : null),
    [tasks, task?.parent_task_id],
  );

  const titleAndDescription = task && (
    <div className="space-y-2.5">
      <textarea
        ref={titleRef}
        rows={1}
        value={title}
        onChange={(e) => setTitle(e.target.value.replace(/\r?\n/g, " "))}
        onKeyDown={handleTitleKeyDown}
        placeholder="Task title"
        aria-label="Task title"
        className="w-full resize-none overflow-hidden border-0 bg-transparent p-0 text-xl font-semibold leading-snug text-foreground placeholder:text-muted-foreground/60 shadow-none outline-none"
      />
      <CompactMarkdownEditor
        docKey={`task:${task.id}`}
        value={description}
        onChange={setDescription}
        onSaveImmediate={(md) => void saveTextChanges(md)}
        placeholder="Add description… (type '/' for formatting)"
        ariaLabel="Task description"
        minHeightClassName="min-h-[5rem]"
      />
      {(textDirty || savingText) && (
        <div className="flex items-center justify-end gap-1.5">
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={savingText}
            onClick={revertTextChanges}
            className="h-7 px-2.5 text-xs text-muted-foreground hover:text-foreground"
          >
            Revert
          </Button>
          <Button
            type="button"
            size="sm"
            disabled={savingText || !title.trim()}
            onClick={() => void saveTextChanges()}
            className="h-7 px-2.5 text-xs"
          >
            {savingText ? "Saving…" : "Save"}
          </Button>
        </div>
      )}
    </div>
  );

  const agentCallout = task && (isProfileAssignee || isSwarmAssignee) && (
    <div className="space-y-1.5 rounded-lg border border-border/50 bg-muted/20 px-3 py-2.5">
      <div className="flex min-w-0 items-center gap-2">
        <span className="relative flex shrink-0 items-center justify-center">
          <Icon
            icon={isSwarmAssignee ? UserGroupIcon : Robot01Icon}
            className={`size-4 shrink-0 ${
              isSwarmAssignee ? "text-violet-600 dark:text-violet-400" : "text-blue-600 dark:text-blue-400"
            }`}
            aria-hidden="true"
          />
          {isAgentWorking && (
            <span
              aria-hidden="true"
              className="absolute -right-0.5 -top-0.5 size-2 animate-pulse rounded-full bg-blue-500 ring-2 ring-background"
            />
          )}
        </span>
        <FadeText className="min-w-0 flex-1 text-sm font-medium text-foreground">
          {isSwarmAssignee ? displayAssigneeLabel : agentInstanceLabel}
        </FadeText>
        <span
          className={`inline-flex shrink-0 items-center gap-1 text-xs font-medium whitespace-nowrap ${
            isAgentWorking
              ? "text-blue-600 dark:text-blue-400"
              : swarm?.paused
                ? "text-amber-600 dark:text-amber-400"
                : "text-muted-foreground/75"
          }`}
        >
          <span
            className={`size-1.5 rounded-full ${
              isAgentWorking ? "animate-pulse bg-blue-500" : swarm?.paused ? "bg-amber-500" : "bg-muted-foreground/45"
            }`}
          />
          {isAgentWorking ? "Working…" : swarm?.paused ? "Paused" : "Idle"}
        </span>
      </div>
      <p className="text-xs leading-snug text-muted-foreground">
        {isSwarmAssignee
          ? task.swarm_instance_slug && task.assignee_label && task.swarm_instance_slug !== task.assignee_label
            ? `${task.assignee_label} · swarm instance`
            : "Assigned swarm"
          : agentInstanceLabel !== task.assignee_label && task.assignee_label
            ? `${task.assignee_label} · execution thread linked`
            : task.chat_id
              ? "Assigned agent · execution thread linked"
              : "Assigned agent"}
      </p>
      {(() => {
        const calloutChatId = isSwarmAssignee ? (leadSwarmMember?.chat_id ?? task.chat_id) : task.chat_id;
        if (!calloutChatId || !onOpenChat) return null;
        return (
          <div className="pt-0.5">
            <button
              type="button"
              onClick={() => openLinkedThread(calloutChatId)}
              title={
                isSwarmAssignee && leadSwarmMember?.handle ? `Open lead thread (@${leadSwarmMember.handle})` : undefined
              }
              className="inline-flex h-6 items-center gap-1.5 -ml-1.5 rounded-md px-1.5 text-left text-xs font-medium text-blue-600 whitespace-nowrap transition-colors hover:bg-accent/50 dark:text-blue-400"
            >
              <Icon icon={Message01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
              <span>{isSwarmAssignee ? "Open lead thread" : "Open thread"}</span>
            </button>
          </div>
        );
      })()}
    </div>
  );

  const propertyGrid = task && (
    <div className="grid grid-cols-[96px_minmax(0,1fr)] items-center gap-y-1.5 text-sm">
      {/* Status */}
      <span className="text-xs text-muted-foreground">Status</span>
      <div>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              className="inline-flex h-7 max-w-full items-center gap-2 rounded-md px-2 -ml-2 text-sm text-foreground transition-colors hover:bg-accent/50"
            >
              <TaskStatusIcon status={task.status} className="size-3.5" />
              <span>{statusMeta?.label}</span>
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" className="w-48">
            {statusOptions.map((col) => (
              <DropdownMenuItem key={col.status} onSelect={() => void handleStatusChange(col.status)}>
                <TaskStatusIcon status={col.status} className="size-3.5" />
                <span className="flex-1">{col.label}</span>
                {col.status === task.status && (
                  <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                )}
              </DropdownMenuItem>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      <TaskResponsibility task={task} members={members} orgChannel={selectedChannel?.visibility === "org"} />
      <span className="text-xs text-muted-foreground">Executor</span>
      <div className="min-w-0">
        {isSwarmRunning ? (
          <button
            type="button"
            disabled
            title="Cannot reassign while swarm is running"
            className="inline-flex h-7 max-w-full cursor-not-allowed items-center gap-2 overflow-hidden rounded-md px-2 -ml-2 text-sm opacity-75"
          >
            {hasAssignee ? (
              <>
                {isSwarmAssignee ? (
                  <Icon
                    icon={UserGroupIcon}
                    className="size-3.5 shrink-0 text-violet-600 dark:text-violet-400"
                    aria-hidden="true"
                  />
                ) : task.assignee_type === "profile" ? (
                  <Icon
                    icon={Robot01Icon}
                    className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                    aria-hidden="true"
                  />
                ) : (
                  <Avatar name={task.assignee_label} className="size-4 shrink-0 rounded-full text-3xs" />
                )}
                <FadeText className="min-w-0 text-foreground">{displayAssigneeLabel}</FadeText>
              </>
            ) : (
              <span className="text-muted-foreground">Unassigned</span>
            )}
          </button>
        ) : (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                className="inline-flex h-7 max-w-full items-center gap-2 overflow-hidden rounded-md px-2 -ml-2 text-sm transition-colors hover:bg-accent/50"
              >
                {hasAssignee ? (
                  <>
                    {isSwarmAssignee ? (
                      <Icon
                        icon={UserGroupIcon}
                        className="size-3.5 shrink-0 text-violet-600 dark:text-violet-400"
                        aria-hidden="true"
                      />
                    ) : task.assignee_type === "profile" ? (
                      <Icon
                        icon={Robot01Icon}
                        className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                        aria-hidden="true"
                      />
                    ) : (
                      <Avatar name={task.assignee_label} className="size-4 shrink-0 rounded-full text-3xs" />
                    )}
                    <FadeText className="min-w-0 text-foreground">{displayAssigneeLabel}</FadeText>
                  </>
                ) : (
                  <span className="text-muted-foreground">Unassigned</span>
                )}
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="max-h-72 w-60 overflow-y-auto">
              <DropdownMenuItem onSelect={() => void handleAssigneeChange(null, null, "")}>
                <span className="flex-1 text-muted-foreground">Unassigned</span>
                {!hasAssignee && (
                  <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                )}
              </DropdownMenuItem>
              {swarms.length > 0 && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">Swarms</DropdownMenuLabel>
                  {swarms.map((s) => {
                    const selected = task.assignee_type === "swarm" && task.assignee_id === s.id;
                    const summary = formatSwarmSummary(s);
                    return (
                      <DropdownMenuItem
                        key={s.id}
                        onSelect={() => {
                          if (!selected) setChoosing({ taskId: task.id, swarm: s });
                        }}
                        className="items-start py-1.5"
                      >
                        <Icon
                          icon={UserGroupIcon}
                          className="mt-0.5 size-3.5 shrink-0 text-violet-600 dark:text-violet-400"
                          aria-hidden="true"
                        />
                        <div className="flex min-w-0 flex-1 flex-col">
                          <FadeText className="min-w-0 text-xs font-medium text-foreground">{s.label}</FadeText>
                          {summary && <FadeText className="min-w-0 text-2xs text-muted-foreground">{summary}</FadeText>}
                        </div>
                        {selected && (
                          <Icon
                            icon={Tick02Icon}
                            className="mt-0.5 size-3.5 shrink-0 text-muted-foreground"
                            aria-hidden="true"
                          />
                        )}
                      </DropdownMenuItem>
                    );
                  })}
                </>
              )}
              {profiles.length > 0 && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">Agents</DropdownMenuLabel>
                  {profiles.map((p) => {
                    const selected = task.assignee_type === "profile" && task.assignee_id === p.id;
                    return (
                      <DropdownMenuItem key={p.id} onSelect={() => void handleAssigneeChange("profile", p.id, p.label)}>
                        <Icon
                          icon={Robot01Icon}
                          className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                          aria-hidden="true"
                        />
                        <FadeText className="min-w-0 flex-1">{p.label}</FadeText>
                        {selected && (
                          <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                        )}
                      </DropdownMenuItem>
                    );
                  })}
                </>
              )}
              {members.length > 0 && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">People</DropdownMenuLabel>
                  {members.map((m) => {
                    const label = m.label || m.email || m.id;
                    const selected = task.assignee_type === "member" && task.assignee_id === m.id;
                    return (
                      <DropdownMenuItem key={m.id} onSelect={() => void handleAssigneeChange("member", m.id, label)}>
                        <Avatar
                          src={m.avatar_url ?? undefined}
                          name={label}
                          className="size-4 shrink-0 rounded-full text-3xs"
                        />
                        <FadeText className="min-w-0 flex-1">{label}</FadeText>
                        {selected && (
                          <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                        )}
                      </DropdownMenuItem>
                    );
                  })}
                </>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        )}
      </div>

      {/* Project */}
      <span className="text-xs text-muted-foreground">Project</span>
      <div className="min-w-0">
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              className="inline-flex h-7 max-w-full items-center gap-2 rounded-md px-2 -ml-2 text-sm transition-colors hover:bg-accent/50"
            >
              {selectedProject ? (
                <>
                  <Icon icon={Folder01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                  <FadeText className="min-w-0 text-foreground">{selectedProject.name}</FadeText>
                </>
              ) : (
                <span className="text-muted-foreground">None</span>
              )}
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" className="max-h-64 w-60 overflow-y-auto">
            <DropdownMenuItem onSelect={() => void handleProjectChange(null)}>
              <span className="flex-1 text-muted-foreground">None</span>
              {!task.project_id && (
                <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
              )}
            </DropdownMenuItem>
            {projects.length > 0 && <DropdownMenuSeparator />}
            {projects.map((proj) => (
              <DropdownMenuItem key={proj.id} onSelect={() => void handleProjectChange(proj.id)}>
                <Icon icon={Folder01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                <FadeText className="min-w-0 flex-1">{proj.name}</FadeText>
                {task.project_id === proj.id && (
                  <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                )}
              </DropdownMenuItem>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      {/* Channel */}
      <span className="text-xs text-muted-foreground">Channel</span>
      <div className="min-w-0">
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              className="inline-flex h-7 max-w-full items-center gap-2 rounded-md px-2 -ml-2 text-sm transition-colors hover:bg-accent/50"
            >
              {selectedChannel ? (
                <>
                  <Icon
                    icon={selectedChannel.visibility === "private" ? LockIcon : HashtagIcon}
                    className="size-3.5 shrink-0 text-muted-foreground"
                    aria-hidden="true"
                  />
                  <FadeText className="min-w-0 text-foreground">{selectedChannel.name}</FadeText>
                </>
              ) : (
                <span className="text-muted-foreground">None</span>
              )}
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" className="max-h-64 w-60 overflow-y-auto">
            <DropdownMenuItem onSelect={() => void handleChannelChange(null)}>
              <span className="flex-1 text-muted-foreground">None</span>
              {!task.channel_id && (
                <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
              )}
            </DropdownMenuItem>
            {channels.length > 0 && <DropdownMenuSeparator />}
            {channels.map((ch) => (
              <DropdownMenuItem key={ch.id} onSelect={() => void handleChannelChange(ch.id)}>
                <Icon
                  icon={ch.visibility === "private" ? LockIcon : HashtagIcon}
                  className="size-3.5 shrink-0 text-muted-foreground"
                  aria-hidden="true"
                />
                <FadeText className="min-w-0 flex-1">{ch.name}</FadeText>
                {task.channel_id === ch.id && (
                  <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                )}
              </DropdownMenuItem>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      {/* Blocked by */}
      <span className="text-xs text-muted-foreground">Blocked by</span>
      <div className="min-w-0">
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              className="inline-flex h-7 max-w-full items-center gap-2 rounded-md px-2 -ml-2 text-sm transition-colors hover:bg-accent/50"
            >
              {blockedByTask ? (
                <>
                  <TaskStatusIcon status={blockedByTask.status} className="size-3.5" />
                  <FadeText className="min-w-0 text-foreground">{blockedByTask.title}</FadeText>
                </>
              ) : (
                <span className="text-muted-foreground">None</span>
              )}
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" className="max-h-64 w-60 overflow-y-auto">
            <DropdownMenuItem onSelect={() => void handleDependencyChange(null)}>
              <span className="flex-1 text-muted-foreground">None</span>
              {!task.blocked_by_task_id && (
                <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
              )}
            </DropdownMenuItem>
            {otherTasks.length > 0 && <DropdownMenuSeparator />}
            {otherTasks.map((other) => (
              <DropdownMenuItem key={other.id} onSelect={() => void handleDependencyChange(other.id)}>
                <TaskStatusIcon status={other.status} className="size-3.5" />
                <FadeText className="min-w-0 flex-1">{other.title}</FadeText>
                {task.blocked_by_task_id === other.id && (
                  <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                )}
              </DropdownMenuItem>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      {/* Claimed / Claim */}
      <span className="text-xs text-muted-foreground">Claimed</span>
      <div className="flex min-w-0 items-center gap-2">
        <span className="text-sm text-foreground">
          {task.claimed_by_label || <span className="text-muted-foreground">Unclaimed</span>}
        </span>
        {task.status === "queued" && (
          <button
            type="button"
            disabled={claiming}
            onClick={() => void handleClaim()}
            className="text-xs font-medium text-blue-600 transition-opacity hover:underline disabled:opacity-50 dark:text-blue-400"
          >
            {claiming ? "Claiming…" : "Claim"}
          </button>
        )}
      </div>

      {/* Swarm */}
      <span className="text-xs text-muted-foreground">Swarm</span>
      <div className="flex min-w-0 items-center gap-1.5 overflow-hidden text-sm">
        {swarm && swarm.members.length > 0 ? (
          (() => {
            const count = swarm.members.length;
            const workingCount = swarm.members.filter((m) => m.status === "working").length;
            const activeCount = swarm.members.filter((m) => m.status === "working" || m.status === "idle").length;
            const dotClass = swarm.paused
              ? "bg-amber-500"
              : workingCount > 0
                ? "animate-pulse bg-blue-500"
                : "bg-muted-foreground/45";
            const statusText = swarm.paused
              ? "Paused"
              : workingCount > 0
                ? `${workingCount} working`
                : activeCount > 0
                  ? `${activeCount} active`
                  : "Idle";
            const swarmTag = task.swarm_instance_slug || (isSwarmAssignee ? task.assignee_label : "");
            return (
              <>
                <span aria-hidden="true" className={`size-1.5 shrink-0 rounded-full ${dotClass}`} />
                <FadeText className="min-w-0 flex-1 text-foreground">
                  {`${swarmTag ? `${swarmTag} · ` : ""}${count} ${count === 1 ? "agent" : "agents"} · ${statusText}`}
                </FadeText>
              </>
            );
          })()
        ) : isSwarmAssignee ? (
          <>
            <span
              aria-hidden="true"
              className={`size-1.5 shrink-0 rounded-full ${
                isAgentWorking ? "animate-pulse bg-blue-500" : "bg-muted-foreground/45"
              }`}
            />
            <FadeText className="min-w-0 flex-1 text-foreground">
              {`${displayAssigneeLabel} · ${isAgentWorking ? "Working…" : "Idle"}`}
            </FadeText>
          </>
        ) : isProfileAssignee || task.chat_id ? (
          <>
            <span
              aria-hidden="true"
              className={`size-1.5 shrink-0 rounded-full ${
                isAgentWorking ? "animate-pulse bg-blue-500" : "bg-muted-foreground/45"
              }`}
            />
            <FadeText className="min-w-0 flex-1 text-foreground">
              {`1 agent · ${isAgentWorking ? "Working…" : "Idle"}`}
            </FadeText>
          </>
        ) : (
          <span className="text-muted-foreground">None</span>
        )}
      </div>

      {/* Linked execution thread */}
      {task.chat_id && onOpenChat && (
        <>
          <span className="text-xs text-muted-foreground">Execution thread</span>
          <div>
            <button
              type="button"
              onClick={() => onOpenChat(task.chat_id!)}
              className="inline-flex h-7 items-center gap-1.5 rounded-md px-2 -ml-2 text-left text-sm text-blue-600 whitespace-nowrap transition-colors hover:bg-accent/50 dark:text-blue-400"
            >
              <Icon icon={Message01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
              <span>Open</span>
            </button>
          </div>
        </>
      )}

      {/* Source message */}
      {task.source_message_id && onOpenSourceMessage && (
        <>
          <span className="text-xs text-muted-foreground">Source</span>
          <div>
            <button
              type="button"
              onClick={() => onOpenSourceMessage(task.source_message_id!)}
              className="inline-flex h-7 items-center gap-1.5 rounded-md px-2 -ml-2 text-left text-sm text-blue-600 whitespace-nowrap transition-colors hover:bg-accent/50 dark:text-blue-400"
            >
              <Icon icon={LinkSquare01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
              <span>View message</span>
            </button>
          </div>
        </>
      )}
    </div>
  );

  const hasInlineThreadLink = useMemo(
    () =>
      Boolean(
        task?.chat_id &&
          comments.some(
            (item) =>
              Boolean(commentChatId(item)) || Boolean(item.author_profile_id) || classifyAgentRunEvent(item) !== null,
          ),
      ),
    [task?.chat_id, comments],
  );

  const handleSteerSwarmHandle = useCallback((handle: string) => {
    commentComposerRef.current?.prependToken(`@${handle} `);
  }, []);

  const swarmSection = task && (
    <>
      {swarm && (
        <TaskSharedWork
          swarm={swarm}
          comments={comments}
          onJump={(item) => (item.kind === "event" ? jumpToEvent(item.id) : jumpToComment(item.id))}
        />
      )}
      <TaskReviewBar key={task.id} task={task} swarm={swarm} />
      {swarm?.coordination_policy && (
        <section aria-label="Coordination strategy" className="space-y-1 py-2 text-xs">
          <div className="font-medium">
            {swarm.coordination_plan ? strategies[swarm.coordination_plan][0] : "Waiting for the Lead’s plan"}
            {swarm.coordination_policy === "adaptive" && swarm.coordination_plan && (
              <span className="text-muted-foreground"> · Chosen by Lead</span>
            )}
          </div>
          <p className="whitespace-pre-wrap break-words text-muted-foreground">
            {swarm.coordination_reason || strategies[swarm.coordination_policy][1]}
          </p>
        </section>
      )}
      <TaskSwarmRoster
        openDecisions={task.open_decisions}
        taskId={task.id}
        swarm={swarm}
        swarmInstanceSlug={task.swarm_instance_slug ?? null}
        profiles={profiles}
        assignedAgentLabel={
          isProfileAssignee
            ? agentInstanceLabel || task.assignee_label
            : task.chat_id
              ? task.chat_title?.trim() || linkedChat?.title?.trim() || undefined
              : undefined
        }
        assignedChatId={isProfileAssignee || task.chat_id ? task.chat_id : null}
        isAssignedWorking={isAgentWorking}
        onReload={() => setSwarmReloadTick((n) => n + 1)}
        onOpenChat={openLinkedThread}
        onSteerHandle={handleSteerSwarmHandle}
      />
    </>
  );

  const activitySection = task && (
    <section aria-label="Activity" className="border-t border-border/50 pt-4">
      <div className="flex items-center justify-between gap-2">
        <h3 className="text-xs font-medium text-muted-foreground">
          {swarm && swarm.members.length > 0 ? "Message Board" : "Activity"}
        </h3>
        {swarm && swarm.dm_count > 0 && (
          <button
            type="button"
            onClick={() => setShowDMs((v) => !v)}
            className="text-xs text-muted-foreground transition-colors hover:text-foreground"
          >
            {showDMs ? `Hide DMs (${swarm.dm_count})` : `Show DMs (${swarm.dm_count})`}
          </button>
        )}
      </div>
      {!commentsLoaded && comments.length === 0 ? (
        <div className="flex items-center justify-center py-6 text-muted-foreground">
          <Spinner className="size-4" />
        </div>
      ) : comments.length === 0 && !task.chat_id ? (
        <p className="mt-2.5 text-xs text-muted-foreground/75">
          {task.created_by_label ? `Created by ${task.created_by_label}` : "Task created"}
          {task.created_at ? ` · ${formatRelativeTime(task.created_at)}` : ""}
        </p>
      ) : (
        <div className="mt-3 space-y-3">
          {comments.map((item) => {
            const itemKey = commentStableKeysRef.current.get(item.id) ?? item.id;
            const itemThreadId = commentChatId(item);
            const itemMessageSeq = commentMessageSeq(item);
            const originLink = commentOriginLink(item);
            if (item.kind === "event") {
              const auditMeta = getTaskAuditMetadata(item);
              if (auditMeta) {
                return (
                  <TaskAuditEventRow
                    key={itemKey}
                    item={item}
                    meta={auditMeta}
                    members={members}
                    highlighted={highlightedCommentId === item.id}
                    onMention={handleMentionHandle}
                    onOpenTask={handleOpenTaskRef}
                    onOpenChat={openLinkedThread}
                    onJumpToEvent={jumpToEvent}
                  />
                );
              }
              const runKind = classifyAgentRunEvent(item);
              const matchedEventMember = swarm?.members.find(
                (m) =>
                  (item.sender_handle && m.handle === item.sender_handle) ||
                  (item.sender_member_id && m.id === item.sender_member_id) ||
                  (!item.sender_handle &&
                    !item.sender_member_id &&
                    item.author_profile_id &&
                    m.profile_id === item.author_profile_id),
              );
              const linkedThreadId = itemThreadId ?? matchedEventMember?.chat_id ?? (runKind ? task.chat_id : null);
              const linkedSeq = itemThreadId ? itemMessageSeq : null;
              const showOriginLink = Boolean(
                originLink && (originLink.chatId !== linkedThreadId || originLink.messageSeq !== linkedSeq),
              );
              const isEventHighlighted = highlightedCommentId === item.id;
              return (
                <div
                  key={itemKey}
                  id={`event-${item.id}`}
                  data-item-id={item.id}
                  className={`flex items-start gap-2 rounded-md text-xs text-muted-foreground transition-colors ${
                    isEventHighlighted ? "bg-blue-500/10 ring-1 ring-blue-500/30 p-1.5 -m-1.5" : ""
                  }`}
                >
                  <span className="mt-0.5 flex size-4 shrink-0 items-center justify-center">
                    {runKind === "started" ? (
                      <Icon icon={FlashIcon} className="size-3.5 text-blue-600 dark:text-blue-400" aria-hidden="true" />
                    ) : runKind === "finished" ? (
                      <Icon
                        icon={CheckmarkCircle02Icon}
                        className="size-3.5 text-emerald-600 dark:text-emerald-400"
                        aria-hidden="true"
                      />
                    ) : runKind === "failed" ? (
                      <Icon icon={AlertCircleIcon} className="size-3.5 text-destructive" aria-hidden="true" />
                    ) : item.author_profile_id ? (
                      <Icon
                        icon={Robot01Icon}
                        className="size-3.5 text-blue-600 dark:text-blue-400"
                        aria-hidden="true"
                      />
                    ) : item.author_avatar_url || item.author_label ? (
                      <Avatar
                        src={item.author_avatar_url}
                        name={item.author_label}
                        className="size-4 rounded-full text-3xs"
                      />
                    ) : (
                      <span aria-hidden="true" className="size-1.5 rounded-full bg-muted-foreground/50" />
                    )}
                  </span>
                  <p className="min-w-0 flex-1 leading-relaxed">
                    {item.author_label && (
                      <strong className="font-medium text-foreground/80">{item.author_label}</strong>
                    )}{" "}
                    {item.body.startsWith("moved to ") ? (
                      <>
                        <span>moved to </span>
                        {(() => {
                          const statusLabel = item.body.slice("moved to ".length).trim();
                          const statusSlug = statusLabel.toLowerCase().replace(/\s+/g, "_");
                          return (
                            <span className="font-medium text-foreground/90">
                              <TaskStatusIcon
                                status={statusSlug}
                                className="mr-1 inline-block size-3 -translate-y-[1px] align-middle"
                              />
                              {statusLabel}
                            </span>
                          );
                        })()}
                      </>
                    ) : (
                      <span className={runKind === "failed" ? "text-destructive/90" : undefined}>{item.body}</span>
                    )}
                    {item.created_at && (
                      <span className="text-muted-foreground/75">
                        {" · "}
                        <a
                          href={`#event-${encodeURIComponent(item.id)}`}
                          onClick={(e) => {
                            e.preventDefault();
                            jumpToEvent(item.id);
                          }}
                          title={`Permalink · ${formatShortDate(item.created_at)}`}
                          className="transition-colors hover:text-foreground hover:underline"
                        >
                          <time dateTime={item.created_at}>{formatRelativeTime(item.created_at)}</time>
                        </a>
                      </span>
                    )}
                    {linkedThreadId && (
                      <>
                        <span className="text-muted-foreground/75">{" · "}</span>
                        <button
                          type="button"
                          onClick={() => openLinkedThread(linkedThreadId, linkedSeq)}
                          className="inline-flex items-center gap-0.5 align-baseline font-medium text-blue-600 transition-colors hover:underline dark:text-blue-400"
                        >
                          <span>Open thread</span>
                          <Icon icon={ArrowRight02Icon} className="size-3 shrink-0" aria-hidden="true" />
                        </button>
                      </>
                    )}
                    {showOriginLink && originLink && (
                      <>
                        <span className="text-muted-foreground/75">{" · "}</span>
                        <button
                          type="button"
                          onClick={() => openLinkedThread(originLink.chatId, originLink.messageSeq)}
                          className="inline-flex items-center gap-0.5 align-baseline font-medium text-blue-600 transition-colors hover:underline dark:text-blue-400"
                        >
                          <span>Open thread</span>
                          <Icon icon={ArrowRight02Icon} className="size-3 shrink-0" aria-hidden="true" />
                        </button>
                      </>
                    )}
                  </p>
                </div>
              );
            }

            const matchedCommentMember = swarm?.members.find(
              (m) =>
                (item.sender_handle && m.handle === item.sender_handle) ||
                (item.sender_member_id && m.id === item.sender_member_id) ||
                (!item.sender_handle &&
                  !item.sender_member_id &&
                  item.author_profile_id &&
                  m.profile_id === item.author_profile_id),
            );
            const commentLinkedThreadId =
              itemThreadId ?? matchedCommentMember?.chat_id ?? (item.author_profile_id ? task.chat_id : null);
            const decision = task.open_decisions?.find((question) => question.comment_id === item.id);
            const isReply = Boolean(item.parent_comment_id);
            const parentComment = item.parent_comment_id
              ? (comments.find((c) => c.id === item.parent_comment_id) ?? null)
              : null;
            const answeredWorker =
              item.author_user_id && parentComment?.sender_member_id && !parentComment.recipient_handle
                ? swarm?.members.find((m) => m.id === parentComment.sender_member_id)
                : null;
            const parentSnippet = parentComment ? parentComment.body.replace(/\s+/g, " ").trim().slice(0, 48) : "";
            const isDM = Boolean(item.recipient_handle);
            const isHighlighted = highlightedCommentId === item.id;
            return (
              <article
                key={itemKey}
                id={`comment-${item.id}`}
                data-item-id={item.id}
                className={`space-y-1.5 rounded-md transition-colors ${isReply ? "ml-6 border-l border-border/50 pl-3" : ""} ${isHighlighted ? "bg-blue-500/10 ring-1 ring-blue-500/30 p-1.5 -m-1.5" : ""}`}
              >
                <div className="flex items-start gap-2 text-xs text-muted-foreground">
                  <span className="mt-0.5 flex size-4 shrink-0 items-center justify-center">
                    {item.author_profile_id ? (
                      <Icon
                        icon={Robot01Icon}
                        className="size-3.5 text-blue-500 dark:text-blue-400"
                        aria-hidden="true"
                      />
                    ) : (
                      <Avatar
                        src={item.author_avatar_url}
                        name={item.author_label}
                        className="size-4 rounded-full text-3xs"
                      />
                    )}
                  </span>
                  <p className="min-w-0 flex-1 leading-relaxed">
                    {item.sender_handle ? (
                      <button
                        type="button"
                        onClick={() => handleSteerSwarmHandle(item.sender_handle!)}
                        className="text-xs font-medium text-foreground/85 hover:underline"
                      >
                        @{item.sender_handle}
                      </button>
                    ) : (
                      <ChannelAuthorTrigger
                        authorLabel={item.author_label}
                        authorUserId={item.author_user_id}
                        authorProfileId={item.author_profile_id}
                        authorAvatarUrl={item.author_avatar_url}
                        members={members}
                        onMention={handleMentionHandle}
                        className="text-xs font-medium text-foreground/80"
                      />
                    )}{" "}
                    <span>
                      {isDM
                        ? `DM → @${item.recipient_handle}`
                        : isReply
                          ? "replied to "
                          : item.author_profile_id
                            ? "posted"
                            : "commented"}
                    </span>
                    {isReply && item.parent_comment_id && (
                      <button
                        type="button"
                        onClick={() => jumpToComment(item.parent_comment_id!)}
                        title="Jump to original message"
                        className="inline font-medium text-blue-600 transition-colors hover:underline dark:text-blue-400"
                      >
                        {parentComment
                          ? `${parentComment.author_label}${parentSnippet ? `: “${parentSnippet}${parentComment.body.trim().length > 48 ? "…" : ""}”` : ""}`
                          : "original message"}
                      </button>
                    )}
                    {item.created_at && (
                      <span className="text-muted-foreground/75">
                        {" · "}
                        <a
                          href={`#comment-${encodeURIComponent(item.id)}`}
                          onClick={(e) => {
                            e.preventDefault();
                            jumpToComment(item.id);
                          }}
                          title={`Permalink · ${formatShortDate(item.created_at)}`}
                          className="transition-colors hover:text-foreground hover:underline"
                        >
                          <time dateTime={item.created_at}>{formatRelativeTime(item.created_at)}</time>
                        </a>
                      </span>
                    )}
                    {!isDM && (
                      <>
                        <span className="text-muted-foreground/75">{" · "}</span>
                        <button
                          type="button"
                          onClick={() => {
                            setReplyingTo({ ...item, decisionAssignmentId: decision?.assignment_id });
                            onDecisionDraftChange?.(Boolean(decision));
                            requestAnimationFrame(() => commentComposerRef.current?.focus());
                          }}
                          className={
                            decision
                              ? "text-xs font-medium text-blue-600 hover:underline dark:text-blue-400"
                              : "text-xs text-muted-foreground transition-colors hover:text-foreground"
                          }
                        >
                          {decision ? "Answer question" : "Reply"}
                        </button>
                      </>
                    )}
                    {!isDM && answeredWorker && !item.id.startsWith("temp-") && (
                      <RememberAnswer worker={answeredWorker} answer={item.body} />
                    )}
                    {commentLinkedThreadId && (
                      <>
                        <span className="text-muted-foreground/75">{" · "}</span>
                        <button
                          type="button"
                          onClick={() => openLinkedThread(commentLinkedThreadId, itemThreadId ? itemMessageSeq : null)}
                          className="inline-flex items-center gap-0.5 align-baseline font-medium text-blue-600 transition-colors hover:underline dark:text-blue-400"
                        >
                          <span>Open thread</span>
                          <Icon icon={ArrowRight02Icon} className="size-3 shrink-0" aria-hidden="true" />
                        </button>
                      </>
                    )}
                    {originLink &&
                      (originLink.chatId !== commentLinkedThreadId ||
                        originLink.messageSeq !== (itemThreadId ? itemMessageSeq : null)) && (
                        <>
                          <span className="text-muted-foreground/75">{" · "}</span>
                          <button
                            type="button"
                            onClick={() => openLinkedThread(originLink.chatId, originLink.messageSeq)}
                            className="inline-flex items-center gap-0.5 align-baseline font-medium text-blue-600 transition-colors hover:underline dark:text-blue-400"
                          >
                            <span>Open thread</span>
                            <Icon icon={ArrowRight02Icon} className="size-3 shrink-0" aria-hidden="true" />
                          </button>
                        </>
                      )}
                  </p>
                </div>
                <div className="ml-6 border-l-2 border-border/60 pl-3 py-0.5">
                  <ChannelMessageBody
                    body={item.body}
                    className="text-xs leading-relaxed [&_p]:text-xs [&_p]:leading-relaxed [&_li]:text-xs [&_li]:leading-relaxed [&_td]:text-xs [&_th]:text-xs [&_code]:text-2xs [&_h1]:text-sm [&_h2]:text-xs [&_h3]:text-xs"
                    members={members}
                    onNavigatePath={navigateInternalPath}
                    onMention={handleMentionHandle}
                    onOpenTask={handleOpenTaskRef}
                  />
                </div>
              </article>
            );
          })}
          {task.chat_id && !hasInlineThreadLink && (
            <div className="flex items-start gap-2 text-xs text-muted-foreground">
              <span className="mt-0.5 flex size-4 shrink-0 items-center justify-center">
                <Icon
                  icon={
                    task.status === "blocked"
                      ? AlertCircleIcon
                      : task.status === "in_progress"
                        ? FlashIcon
                        : CheckmarkCircle02Icon
                  }
                  className={`size-3.5 ${
                    task.status === "blocked"
                      ? "text-destructive"
                      : task.status === "in_progress"
                        ? "text-blue-600 dark:text-blue-400"
                        : "text-emerald-600 dark:text-emerald-400"
                  }`}
                  aria-hidden="true"
                />
              </span>
              <p className="min-w-0 flex-1 leading-relaxed">
                <strong className="font-medium text-foreground/80">{task.assignee_label || "Agent"}</strong>{" "}
                <span>
                  {task.status === "in_progress"
                    ? "started run"
                    : task.status === "blocked"
                      ? "run failed"
                      : "finished run"}
                </span>
                {task.updated_at && (
                  <span className="text-muted-foreground/75">
                    {" · "}
                    <time dateTime={task.updated_at} title={formatShortDate(task.updated_at)}>
                      {formatRelativeTime(task.updated_at)}
                    </time>
                  </span>
                )}
                <span className="text-muted-foreground/75">{" · "}</span>
                <button
                  type="button"
                  onClick={() => openLinkedThread(task.chat_id!)}
                  className="inline-flex items-center gap-0.5 align-baseline font-medium text-blue-600 transition-colors hover:underline dark:text-blue-400"
                >
                  <span>Open thread</span>
                  <Icon icon={ArrowRight02Icon} className="size-3 shrink-0" aria-hidden="true" />
                </button>
              </p>
            </div>
          )}
        </div>
      )}
    </section>
  );

  const commentComposer = task && (
    <EntityComposer
      scopeKey={`task:${task.id}`}
      channelId={effectiveChannelId}
      enableAttachments={Boolean(effectiveChannelId)}
      extraMentionCandidates={swarmMentionCandidates}
      variant="inline"
      placeholder="Comment or @mention an agent…"
      ariaLabel="Add task comment"
      sendAriaLabel="Post comment"
      maxHeight={140}
      headerSlot={
        replyingTo ? (
          <div className="mb-1.5 flex items-center justify-between gap-2 px-1 text-xs text-muted-foreground">
            <FadeText className="min-w-0 flex-1">
              {replyingTo.decisionAssignmentId ? "Answering" : "Replying to"}{" "}
              {replyingTo.sender_handle ? `@${replyingTo.sender_handle}` : replyingTo.author_label}
            </FadeText>
            <button
              type="button"
              onClick={() => {
                setReplyingTo(null);
                onDecisionDraftChange?.(false);
              }}
              aria-label="Cancel reply"
              className="text-muted-foreground hover:text-foreground"
            >
              <Icon icon={Cancel01Icon} className="size-3" aria-hidden="true" />
            </button>
          </div>
        ) : null
      }
      onSend={handleSendComment}
      onSendError={handleSendCommentError}
      onMembersChange={setMembers}
      composerRef={commentComposerRef}
    />
  );

  return (
    <aside aria-label="Task details" className="relative flex min-h-0 min-w-0 w-full flex-1 flex-col bg-background">
      {/* 44px minimal header with provenance hierarchy breadcrumb */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-3.5 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 flex-1 items-center gap-1.5 overflow-hidden text-xs text-muted-foreground">
          <MobileShellHeaderLeading />
          <nav aria-label="Task provenance" className="flex min-w-0 flex-1 items-center gap-1.5 overflow-hidden">
            {resolvedBoard ? (
              <button
                type="button"
                onClick={() => handleOpenBoard(resolvedBoard.id)}
                className="inline-flex min-w-0 items-center gap-1.5 overflow-hidden font-medium text-muted-foreground transition-colors hover:text-foreground"
              >
                {resolvedBoard.board_key && (
                  <span className="shrink-0 font-mono text-xs uppercase tracking-wider text-muted-foreground/85">
                    {resolvedBoard.board_key}
                  </span>
                )}
                <FadeText className="min-w-0 max-w-[20ch]">{resolvedBoard.name}</FadeText>
              </button>
            ) : selectedChannel ? (
              <button
                type="button"
                onClick={onClose}
                className="min-w-0 max-w-[16ch] overflow-hidden font-medium text-muted-foreground transition-colors hover:text-foreground"
              >
                <FadeText className="min-w-0">#{selectedChannel.name}</FadeText>
              </button>
            ) : selectedProject ? (
              <button
                type="button"
                onClick={onClose}
                className="min-w-0 max-w-[16ch] overflow-hidden font-medium text-muted-foreground transition-colors hover:text-foreground"
              >
                <FadeText className="min-w-0">{selectedProject.name}</FadeText>
              </button>
            ) : (
              <button
                type="button"
                onClick={onClose}
                className="shrink-0 font-medium text-muted-foreground transition-colors hover:text-foreground"
              >
                Tasks
              </button>
            )}
            {parentTask && (
              <>
                <span className="shrink-0 text-muted-foreground/45">/</span>
                <button
                  type="button"
                  onClick={() => handleOpenTaskRef(parentTask.id)}
                  title={`Open ${parentTask.title}`}
                  className="min-w-0 max-w-[18ch] overflow-hidden text-muted-foreground transition-colors hover:text-foreground"
                >
                  <FadeText className="min-w-0">{parentTask.title}</FadeText>
                </button>
              </>
            )}
            {task && formatTaskIdentifier(task) && (
              <>
                <span className="shrink-0 text-muted-foreground/45">/</span>
                <button
                  type="button"
                  onClick={() => handleOpenTaskRef(task.id)}
                  title={`Open ${formatTaskIdentifier(task)}`}
                  className="shrink-0 font-mono text-xs tabular-nums text-muted-foreground transition-colors hover:text-foreground"
                >
                  {formatTaskIdentifier(task)}
                </button>
              </>
            )}
            {task && statusMeta && (
              <>
                <span className="shrink-0 text-muted-foreground/45">/</span>
                <span className="inline-flex min-w-0 items-center gap-1.5 overflow-hidden font-medium text-foreground">
                  <TaskStatusIcon status={task.status} className="size-3.5" />
                  <FadeText className="min-w-0 max-w-[14ch]">{statusMeta.label}</FadeText>
                </span>
              </>
            )}
          </nav>
        </div>

        <div className="flex shrink-0 items-center gap-1">
          {task && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label="Task actions"
                  title="Task actions"
                  className="size-7 text-muted-foreground hover:text-foreground"
                >
                  <Icon icon={MoreHorizontalIcon} className="size-4" aria-hidden="true" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="w-48">
                {task.status === "queued" && (
                  <DropdownMenuItem disabled={claiming} onSelect={() => void handleClaim()}>
                    <Icon icon={CheckmarkCircle02Icon} className="size-4" aria-hidden="true" />
                    Claim task
                  </DropdownMenuItem>
                )}
                {task.chat_id && onOpenChat && (
                  <DropdownMenuItem onSelect={() => onOpenChat(task.chat_id!)}>
                    <Icon icon={Message01Icon} className="size-4" aria-hidden="true" />
                    Open thread
                  </DropdownMenuItem>
                )}
                {task.source_message_id && onOpenSourceMessage && (
                  <DropdownMenuItem onSelect={() => onOpenSourceMessage(task.source_message_id!)}>
                    <Icon icon={LinkSquare01Icon} className="size-4" aria-hidden="true" />
                    View source message
                  </DropdownMenuItem>
                )}
                <DropdownMenuSeparator />
                <DropdownMenuItem
                  className="text-destructive focus:text-destructive"
                  onSelect={() => setDeleteOpen(true)}
                >
                  <Icon icon={Delete02Icon} className="size-4" aria-hidden="true" />
                  Delete task
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          )}
          {!embedded && (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              aria-label="Close task"
              title="Close task"
              onClick={onClose}
              className="size-7 text-muted-foreground hover:text-foreground"
            >
              <Icon icon={Cancel01Icon} className="size-4" aria-hidden="true" />
            </Button>
          )}
        </div>
      </header>

      {/* Body */}
      {task === null ? (
        !loaded ? (
          <div
            ref={bodyScrollerRef}
            data-scrollable
            className="flex min-h-0 flex-1 items-center justify-center text-muted-foreground"
          >
            <Spinner className="size-5" />
          </div>
        ) : (
          <div
            ref={bodyScrollerRef}
            data-scrollable
            className="min-h-0 flex-1 overflow-y-auto overscroll-none px-5 py-8 text-sm text-muted-foreground"
          >
            Task not found.
          </div>
        )
      ) : (
        <div className="flex min-h-0 flex-1 flex-col lg:flex-row">
          {/* Left main column: Title, Description, (mobile Properties), Activity & Sticky Comment Composer */}
          <div className="flex min-h-0 min-w-0 flex-1 flex-col">
            <div ref={bodyScrollerRef} data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
              <div className="mx-auto w-full max-w-3xl space-y-6 px-5 py-5 sm:px-6 sm:py-6">
                {titleAndDescription}
                <div className="space-y-4 border-t border-border/50 pt-4 lg:hidden">
                  {agentCallout}
                  {propertyGrid}
                  <div className="space-y-1 border-t border-border/50 pt-3 text-xs text-muted-foreground">
                    {task.created_at && (
                      <p>
                        Created {formatShortDate(task.created_at)}
                        {task.created_by_label ? ` by ${task.created_by_label}` : ""}
                      </p>
                    )}
                    {task.updated_at && <p>Updated {formatRelativeTime(task.updated_at)}</p>}
                  </div>
                </div>
                {swarmSection}
                {activitySection}
              </div>
            </div>
            {commentComposer}
          </div>

          {/* Right properties rail (desktop only, resizable 240px–440px, persisted in localStorage) */}
          <div
            style={{ "--task-props-w": `${propertiesWidth}px` } as CSSProperties}
            className="relative hidden shrink-0 border-l border-border/50 lg:flex lg:w-[var(--task-props-w)]"
          >
            <ResizeHandle
              onMouseDown={startPropertiesResize}
              onDoubleClick={resetPropertiesWidth}
              isResizing={isPropertiesResizing}
              ariaLabel="Resize properties rail"
              className="hidden lg:block"
            />
            <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none px-5 py-5">
              <div className="space-y-5">
                {agentCallout}
                {propertyGrid}
                <div className="space-y-1 border-t border-border/50 pt-4 text-xs text-muted-foreground">
                  {task.created_at && (
                    <p>
                      Created {formatShortDate(task.created_at)}
                      {task.created_by_label ? ` by ${task.created_by_label}` : ""}
                    </p>
                  )}
                  {task.updated_at && <p>Updated {formatRelativeTime(task.updated_at)}</p>}
                </div>
              </div>
            </div>
          </div>
        </div>
      )}

      {choosing && choosing.taskId === task?.id && (
        <TaskSwarmOptionsDialog
          swarms={[choosing.swarm]}
          onCancel={() => setChoosing(null)}
          onConfirm={(choice) => {
            setChoosing(null);
            void handleAssigneeChange("swarm", choice.swarm.id, choice.swarm.label, choice);
          }}
        />
      )}
      {/* Delete confirmation */}
      <AlertDialog open={deleteOpen} onOpenChange={(open) => !deleting && setDeleteOpen(open)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete task?</AlertDialogTitle>
            <AlertDialogDescription>This permanently deletes "{task?.title}".</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void handleDelete();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deleting ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </aside>
  );
}
