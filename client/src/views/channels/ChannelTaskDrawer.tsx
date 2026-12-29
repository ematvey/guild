// Channel Task Detail Drawer (`/channels/<id>/board/<task_id>`): Linear-style
// distraction-free title & description canvas, borderless key-value property
// rows with inline dropdown pickers, agent run callout, and `Esc` to close.

import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent,
  type MouseEvent as ReactMouseEvent,
} from "react";
import {
  ArrowLeft02Icon,
  ArrowUp02Icon,
  AtIcon,
  Cancel01Icon,
  CheckmarkCircle02Icon,
  Delete02Icon,
  Folder01Icon,
  HashtagIcon,
  LinkSquare01Icon,
  LockIcon,
  Message01Icon,
  MoreHorizontalIcon,
  PlayIcon,
  Robot01Icon,
  Tick02Icon,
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
import {
  claimTask,
  deleteTask,
  listTaskComments,
  postTaskComment,
  runTask,
  updateTask,
  type ChannelTask,
  type ChannelTaskStatus,
  type TaskComment,
} from "../../lib/api/channel-tasks";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { projectsStore } from "../thread/chat-stores";
import { isImeEnter } from "../thread/route";
import { useWorkProfiles } from "../thread/work-profiles-store";
import {
  CHANNEL_TASK_COLUMNS,
  TaskStatusIcon,
  getTaskStatusMeta,
} from "./ChannelBoardView";
import {
  ChannelAuthorTrigger,
  ChannelComposerBackdrop,
  ChannelMentionPopover,
  ChannelMessageBody,
  navigateInternalPath,
  useChannelMentions,
} from "./ChannelMentions";
import { useChannelList } from "./channels-store";
import { removeChannelTask, upsertChannelTask } from "./channel-tasks-store";

const DRAWER_WIDTH_KEY = "guild.channel.taskDrawerWidth";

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

export function ChannelTaskDrawer({
  channelId = null,
  taskId,
  tasks,
  onClose,
  onOpenChat,
  onOpenSourceMessage,
}: {
  channelId?: string | null;
  taskId: string;
  tasks: ChannelTask[];
  onClose: () => void;
  onOpenChat?: (chatId: string) => void;
  onOpenSourceMessage?: (messageId: string) => void;
}) {
  const task = useMemo(() => tasks.find((t) => t.id === taskId) ?? null, [tasks, taskId]);
  const otherTasks = useMemo(() => tasks.filter((t) => t.id !== taskId), [tasks, taskId]);
  const blockedByTask = useMemo(
    () => (task?.blocked_by_task_id ? tasks.find((t) => t.id === task.blocked_by_task_id) ?? null : null),
    [tasks, task?.blocked_by_task_id],
  );
  const { profiles } = useWorkProfiles();
  const projects = projectsStore.use() ?? [];
  const channels = useChannelList() ?? [];

  const selectedProject = useMemo(
    () => (task?.project_id ? projects.find((p) => p.id === task.project_id) ?? null : null),
    [projects, task?.project_id],
  );
  const selectedChannel = useMemo(
    () => (task?.channel_id ? channels.find((c) => c.id === task.channel_id) ?? null : null),
    [channels, task?.channel_id],
  );

  const [title, setTitle] = useState(task?.title ?? "");
  const [description, setDescription] = useState(task?.description ?? "");
  const [savingText, setSavingText] = useState(false);
  const [claiming, setClaiming] = useState(false);
  const [running, setRunning] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const [comments, setComments] = useState<TaskComment[]>([]);
  const [commentsLoaded, setCommentsLoaded] = useState(false);
  const [commentDraft, setCommentDraft] = useState("");
  const [commentCursorPos, setCommentCursorPos] = useState(0);
  const [sendingComment, setSendingComment] = useState(false);

  const descRef = useRef<HTMLTextAreaElement>(null);
  const bodyScrollerRef = useRef<HTMLDivElement>(null);
  const commentInputRef = useRef<HTMLTextAreaElement>(null);
  const commentBackdropRef = useRef<HTMLDivElement>(null);
  const commentStableKeysRef = useRef<Map<string, string>>(new Map());

  const effectiveChannelId = task?.channel_id ?? channelId ?? null;
  const mentions = useChannelMentions({
    channelId: effectiveChannelId,
    draft: commentDraft,
    cursorPos: commentCursorPos,
    setDraft: setCommentDraft,
    setCursorPos: setCommentCursorPos,
    textareaRef: commentInputRef,
    maxHeight: 140,
  });
  const members = mentions.people;

  const [drawerWidth, setDrawerWidth] = useState<number>(() => {
    try {
      const saved = Number(localStorage.getItem(DRAWER_WIDTH_KEY));
      if (Number.isFinite(saved) && saved >= 320 && saved <= 720) return saved;
    } catch {
      /* ignore storage errors */
    }
    return 420;
  });

  const startResize = useCallback(
    (event: ReactMouseEvent<HTMLDivElement>) => {
      event.preventDefault();
      const startX = event.clientX;
      const startW = drawerWidth;
      const onMove = (e: MouseEvent) => {
        const next = Math.max(320, Math.min(720, startW + (startX - e.clientX)));
        setDrawerWidth(next);
      };
      const onUp = (e: MouseEvent) => {
        window.removeEventListener("mousemove", onMove);
        window.removeEventListener("mouseup", onUp);
        const finalW = Math.max(320, Math.min(720, startW + (startX - e.clientX)));
        try {
          localStorage.setItem(DRAWER_WIDTH_KEY, String(Math.round(finalW)));
        } catch {
          /* ignore storage errors */
        }
      };
      window.addEventListener("mousemove", onMove);
      window.addEventListener("mouseup", onUp);
    },
    [drawerWidth],
  );

  // Sync local drafts when switching tasks or receiving server updates.
  useEffect(() => {
    setTitle(task?.title ?? "");
    setDescription(task?.description ?? "");
    setDeleteOpen(false);
  }, [task?.id, task?.title, task?.description]);

  // Auto-grow description textarea to fit content cleanly.
  useEffect(() => {
    const el = descRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.max(el.scrollHeight, 84)}px`;
  }, [description, task?.id]);

  // Escape closes the drawer when not editing a field.
  useEffect(() => {
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key !== "Escape" || deleteOpen || event.defaultPrevented) return;
      const target = event.target as HTMLElement | null;
      if (target && (target.tagName === "INPUT" || target.tagName === "TEXTAREA")) {
        target.blur();
        return;
      }
      onClose();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [onClose, deleteOpen]);

  // Reset activity state when switching tasks.
  useEffect(() => {
    setComments([]);
    setCommentsLoaded(false);
    setCommentDraft("");
    setCommentCursorPos(0);
    commentStableKeysRef.current.clear();
  }, [task?.id]);

  // Fetch activity events & comments on mount and whenever task updates arrive over WS.
  useEffect(() => {
    if (!task?.id) return;
    let cancelled = false;
    void listTaskComments(task.id)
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
  }, [task?.id, task?.updated_at]);

  const autoResizeCommentInput = useCallback(() => {
    const el = commentInputRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 140)}px`;
  }, []);

  const handleSendComment = useCallback(async () => {
    if (!task || sendingComment) return;
    const body = commentDraft.trim();
    if (!body) return;
    const tempId =
      typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
        ? `tmp-comment-${crypto.randomUUID()}`
        : `tmp-comment-${Date.now()}-${Math.random().toString(36).slice(2)}`;
    const optimistic: TaskComment = {
      id: tempId,
      task_id: task.id,
      kind: "comment",
      author_user_id: null,
      author_profile_id: null,
      author_label: "You",
      author_avatar_url: null,
      body,
      created_at: new Date().toISOString(),
    };
    setCommentDraft("");
    setCommentCursorPos(0);
    mentions.resetDismissed();
    requestAnimationFrame(() => {
      if (commentInputRef.current) commentInputRef.current.style.height = "auto";
      const scroller = bodyScrollerRef.current;
      if (scroller) scroller.scrollTop = scroller.scrollHeight;
    });
    setComments((prev) => [...prev, optimistic]);
    setSendingComment(true);
    try {
      const confirmed = await postTaskComment(task.id, body);
      commentStableKeysRef.current.set(confirmed.id, tempId);
      setComments((prev) => {
        const hasConfirmed = prev.some((c) => c.id === confirmed.id);
        if (hasConfirmed) {
          return prev.filter((c) => c.id !== tempId);
        }
        return prev.map((c) => (c.id === tempId ? confirmed : c));
      });
    } catch (err) {
      setComments((prev) => prev.filter((c) => c.id !== tempId));
      setCommentDraft(body);
      toast.error(err instanceof Error ? err.message : "Could not post comment.");
    } finally {
      setSendingComment(false);
    }
  }, [task, sendingComment, commentDraft, mentions]);

  const handleCommentKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (mentions.handleKeyDown(event)) return;
    if (event.key === "Enter" && !event.shiftKey && !isImeEnter(event)) {
      event.preventDefault();
      void handleSendComment();
    }
  };

  const textDirty =
    task !== null && (title.trim() !== task.title || description !== task.description);

  const saveTextChanges = useCallback(async () => {
    if (!task || savingText) return;
    const nextTitle = title.trim();
    if (!nextTitle) {
      setTitle(task.title);
      return;
    }
    if (nextTitle === task.title && description === task.description) return;
    setSavingText(true);
    try {
      const updated = await updateTask(task.id, {
        title: nextTitle,
        description,
      });
      upsertChannelTask(updated);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save task.");
    } finally {
      setSavingText(false);
    }
  }, [task, title, description, savingText]);

  const handleTitleKeyDown = (event: KeyboardEvent<HTMLInputElement>) => {
    if (event.key === "Enter" && !isImeEnter(event)) {
      event.preventDefault();
      event.currentTarget.blur();
    }
  };

  const handleDescKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if ((event.metaKey || event.ctrlKey) && event.key === "Enter") {
      event.preventDefault();
      void saveTextChanges();
      event.currentTarget.blur();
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
    assignee_type: "member" | "profile" | null,
    assignee_id: string | null,
    assignee_label: string,
  ) => {
    if (!task) return;
    if (task.assignee_type === assignee_type && task.assignee_id === assignee_id) return;
    const prev = task;
    upsertChannelTask({ ...task, assignee_type, assignee_id, assignee_label });
    try {
      const updated = await updateTask(task.id, { assignee_type, assignee_id });
      upsertChannelTask(updated);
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

  const handleRunAgent = async () => {
    if (!task || running) return;
    setRunning(true);
    try {
      const updated = await runTask(task.id);
      upsertChannelTask(updated);
      toast.success("Agent run started.");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not start agent run.");
    } finally {
      setRunning(false);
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

  const statusMeta = task ? getTaskStatusMeta(task.status) : null;
  const hasAssignee = Boolean(task?.assignee_id && task?.assignee_label);
  const isProfileAssignee = task?.assignee_type === "profile" && Boolean(task.assignee_id);

  return (
    <aside
      aria-label="Task details"
      style={{ "--task-drawer-w": `${drawerWidth}px` } as CSSProperties}
      className="relative flex min-h-0 w-full shrink-0 flex-col border-border/60 bg-background md:w-[var(--task-drawer-w)] md:border-l"
    >
      {/* Left-edge drag resize handle */}
      <div
        role="separator"
        aria-orientation="vertical"
        aria-label="Resize task drawer"
        onMouseDown={startResize}
        className="absolute inset-y-0 -left-1 z-20 hidden w-2 cursor-col-resize transition-colors hover:bg-ring/40 active:bg-ring/60 md:block"
      />

      {/* 44px minimal header */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-3.5 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-2">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label="Back to tasks"
            title="Back to tasks"
            onClick={onClose}
            className="size-7 text-muted-foreground hover:text-foreground md:hidden"
          >
            <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
          </Button>
          {task && statusMeta ? (
            <div className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
              <TaskStatusIcon status={task.status} className="size-3.5" />
              <span className="font-medium text-foreground">{statusMeta.label}</span>
            </div>
          ) : (
            <span className="text-sm font-semibold text-foreground">Task</span>
          )}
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
                {isProfileAssignee && (
                  <DropdownMenuItem disabled={running} onSelect={() => void handleRunAgent()}>
                    <Icon icon={PlayIcon} className="size-4" aria-hidden="true" />
                    Run {task.assignee_label}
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
        </div>
      </header>

      {/* Body */}
      <div
        ref={bodyScrollerRef}
        data-scrollable
        className="min-h-0 flex-1 overflow-y-auto overscroll-none px-5 py-5"
      >
        {task === null ? (
          <div className="py-8 text-sm text-muted-foreground">Task not found.</div>
        ) : (
          <div className="space-y-6">
            {/* Borderless document canvas */}
            <div className="space-y-2.5">
              <input
                type="text"
                value={title}
                onChange={(e) => setTitle(e.target.value)}
                onBlur={() => void saveTextChanges()}
                onKeyDown={handleTitleKeyDown}
                placeholder="Task title"
                aria-label="Task title"
                className="w-full border-0 bg-transparent text-lg font-semibold leading-snug text-foreground placeholder:text-muted-foreground/60 shadow-none outline-none"
              />
              <textarea
                ref={descRef}
                rows={3}
                value={description}
                onChange={(e) => setDescription(e.target.value)}
                onBlur={() => void saveTextChanges()}
                onKeyDown={handleDescKeyDown}
                placeholder="Add description…"
                aria-label="Task description"
                className="w-full resize-none border-0 bg-transparent p-0 text-sm leading-relaxed text-foreground/90 placeholder:text-muted-foreground/60 shadow-none outline-none"
              />
              {(textDirty || savingText) && (
                <div className="flex items-center justify-end gap-2">
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    disabled={savingText || !title.trim()}
                    onClick={() => void saveTextChanges()}
                    className="h-6 px-2 text-xs text-muted-foreground hover:text-foreground"
                  >
                    {savingText ? "Saving…" : "Save changes"}
                  </Button>
                </div>
              )}
            </div>

            {/* Agent run callout when assigned to a Profile */}
            {isProfileAssignee && (
              <div className="flex items-center justify-between gap-3 rounded-lg border border-border/50 bg-muted/20 px-3 py-2.5">
                <div className="flex min-w-0 items-center gap-2">
                  <Icon
                    icon={Robot01Icon}
                    className="size-4 shrink-0 text-blue-600 dark:text-blue-400"
                    aria-hidden="true"
                  />
                  <div className="min-w-0">
                    <FadeText className="text-sm font-medium text-foreground">
                      {task.assignee_label}
                    </FadeText>
                    <p className="text-xs text-muted-foreground">
                      {task.chat_id ? "Linked execution thread ready" : "Assigned agent"}
                    </p>
                  </div>
                </div>
                <Button
                  type="button"
                  size="sm"
                  disabled={running}
                  onClick={() => void handleRunAgent()}
                  className="h-7 shrink-0 gap-1.5 px-2.5 text-xs"
                >
                  {running ? (
                    <Spinner className="size-3.5" />
                  ) : (
                    <Icon icon={PlayIcon} className="size-3.5" aria-hidden="true" />
                  )}
                  <span>{running ? "Starting…" : "Run"}</span>
                </Button>
              </div>
            )}

            {/* Linear-style key-value property grid */}
            <div className="border-t border-border/50 pt-4">
              <div className="grid grid-cols-[96px_1fr] items-center gap-y-1.5 text-sm">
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
                      {CHANNEL_TASK_COLUMNS.map((col) => (
                        <DropdownMenuItem
                          key={col.status}
                          onSelect={() => void handleStatusChange(col.status)}
                        >
                          <TaskStatusIcon status={col.status} className="size-3.5" />
                          <span className="flex-1">{col.label}</span>
                          {col.status === task.status && (
                            <Icon
                              icon={Tick02Icon}
                              className="size-3.5 text-muted-foreground"
                              aria-hidden="true"
                            />
                          )}
                        </DropdownMenuItem>
                      ))}
                    </DropdownMenuContent>
                  </DropdownMenu>
                </div>

                {/* Assignee */}
                <span className="text-xs text-muted-foreground">Assignee</span>
                <div className="min-w-0">
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <button
                        type="button"
                        className="inline-flex h-7 max-w-full items-center gap-2 rounded-md px-2 -ml-2 text-sm transition-colors hover:bg-accent/50"
                      >
                        {hasAssignee ? (
                          <>
                            {task.assignee_type === "profile" ? (
                              <Icon
                                icon={Robot01Icon}
                                className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                                aria-hidden="true"
                              />
                            ) : (
                              <Avatar
                                name={task.assignee_label}
                                className="size-4 shrink-0 rounded-full text-3xs"
                              />
                            )}
                            <FadeText className="min-w-0 text-foreground">
                              {task.assignee_label}
                            </FadeText>
                          </>
                        ) : (
                          <span className="text-muted-foreground">Unassigned</span>
                        )}
                      </button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent align="start" className="max-h-72 w-56 overflow-y-auto">
                      <DropdownMenuItem
                        onSelect={() => void handleAssigneeChange(null, null, "")}
                      >
                        <span className="flex-1 text-muted-foreground">Unassigned</span>
                        {!hasAssignee && (
                          <Icon
                            icon={Tick02Icon}
                            className="size-3.5 text-muted-foreground"
                            aria-hidden="true"
                          />
                        )}
                      </DropdownMenuItem>
                      {profiles.length > 0 && (
                        <>
                          <DropdownMenuSeparator />
                          <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">
                            Agents
                          </DropdownMenuLabel>
                          {profiles.map((p) => {
                            const selected =
                              task.assignee_type === "profile" && task.assignee_id === p.id;
                            return (
                              <DropdownMenuItem
                                key={p.id}
                                onSelect={() =>
                                  void handleAssigneeChange("profile", p.id, p.label)
                                }
                              >
                                <Icon
                                  icon={Robot01Icon}
                                  className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                                  aria-hidden="true"
                                />
                                <FadeText className="min-w-0 flex-1">{p.label}</FadeText>
                                {selected && (
                                  <Icon
                                    icon={Tick02Icon}
                                    className="size-3.5 text-muted-foreground"
                                    aria-hidden="true"
                                  />
                                )}
                              </DropdownMenuItem>
                            );
                          })}
                        </>
                      )}
                      {members.length > 0 && (
                        <>
                          <DropdownMenuSeparator />
                          <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">
                            People
                          </DropdownMenuLabel>
                          {members.map((m) => {
                            const label = m.label || m.email || m.id;
                            const selected =
                              task.assignee_type === "member" && task.assignee_id === m.id;
                            return (
                              <DropdownMenuItem
                                key={m.id}
                                onSelect={() => void handleAssigneeChange("member", m.id, label)}
                              >
                                <Avatar
                                  src={m.avatar_url ?? undefined}
                                  name={label}
                                  className="size-4 shrink-0 rounded-full text-3xs"
                                />
                                <FadeText className="min-w-0 flex-1">{label}</FadeText>
                                {selected && (
                                  <Icon
                                    icon={Tick02Icon}
                                    className="size-3.5 text-muted-foreground"
                                    aria-hidden="true"
                                  />
                                )}
                              </DropdownMenuItem>
                            );
                          })}
                        </>
                      )}
                    </DropdownMenuContent>
                  </DropdownMenu>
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
                            <Icon
                              icon={Folder01Icon}
                              className="size-3.5 shrink-0 text-muted-foreground"
                              aria-hidden="true"
                            />
                            <FadeText className="min-w-0 text-foreground">
                              {selectedProject.name}
                            </FadeText>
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
                          <Icon
                            icon={Tick02Icon}
                            className="size-3.5 text-muted-foreground"
                            aria-hidden="true"
                          />
                        )}
                      </DropdownMenuItem>
                      {projects.length > 0 && <DropdownMenuSeparator />}
                      {projects.map((proj) => (
                        <DropdownMenuItem
                          key={proj.id}
                          onSelect={() => void handleProjectChange(proj.id)}
                        >
                          <Icon
                            icon={Folder01Icon}
                            className="size-3.5 shrink-0 text-muted-foreground"
                            aria-hidden="true"
                          />
                          <FadeText className="min-w-0 flex-1">{proj.name}</FadeText>
                          {task.project_id === proj.id && (
                            <Icon
                              icon={Tick02Icon}
                              className="size-3.5 text-muted-foreground"
                              aria-hidden="true"
                            />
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
                            <FadeText className="min-w-0 text-foreground">
                              {selectedChannel.name}
                            </FadeText>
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
                          <Icon
                            icon={Tick02Icon}
                            className="size-3.5 text-muted-foreground"
                            aria-hidden="true"
                          />
                        )}
                      </DropdownMenuItem>
                      {channels.length > 0 && <DropdownMenuSeparator />}
                      {channels.map((ch) => (
                        <DropdownMenuItem
                          key={ch.id}
                          onSelect={() => void handleChannelChange(ch.id)}
                        >
                          <Icon
                            icon={ch.visibility === "private" ? LockIcon : HashtagIcon}
                            className="size-3.5 shrink-0 text-muted-foreground"
                            aria-hidden="true"
                          />
                          <FadeText className="min-w-0 flex-1">{ch.name}</FadeText>
                          {task.channel_id === ch.id && (
                            <Icon
                              icon={Tick02Icon}
                              className="size-3.5 text-muted-foreground"
                              aria-hidden="true"
                            />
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
                            <FadeText className="min-w-0 text-foreground">
                              {blockedByTask.title}
                            </FadeText>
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
                          <Icon
                            icon={Tick02Icon}
                            className="size-3.5 text-muted-foreground"
                            aria-hidden="true"
                          />
                        )}
                      </DropdownMenuItem>
                      {otherTasks.length > 0 && <DropdownMenuSeparator />}
                      {otherTasks.map((other) => (
                        <DropdownMenuItem
                          key={other.id}
                          onSelect={() => void handleDependencyChange(other.id)}
                        >
                          <TaskStatusIcon status={other.status} className="size-3.5" />
                          <FadeText className="min-w-0 flex-1">{other.title}</FadeText>
                          {task.blocked_by_task_id === other.id && (
                            <Icon
                              icon={Tick02Icon}
                              className="size-3.5 text-muted-foreground"
                              aria-hidden="true"
                            />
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
                    {task.claimed_by_label || (
                      <span className="text-muted-foreground">Unclaimed</span>
                    )}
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

                {/* Linked execution thread */}
                {task.chat_id && onOpenChat && (
                  <>
                    <span className="text-xs text-muted-foreground">Thread</span>
                    <div>
                      <button
                        type="button"
                        onClick={() => onOpenChat(task.chat_id!)}
                        className="inline-flex h-7 items-center gap-1.5 rounded-md px-2 -ml-2 text-sm text-blue-600 transition-colors hover:bg-accent/50 dark:text-blue-400"
                      >
                        <Icon icon={Message01Icon} className="size-3.5" aria-hidden="true" />
                        <span>Open execution thread</span>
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
                        className="inline-flex h-7 items-center gap-1.5 rounded-md px-2 -ml-2 text-sm text-blue-600 transition-colors hover:bg-accent/50 dark:text-blue-400"
                      >
                        <Icon icon={LinkSquare01Icon} className="size-3.5" aria-hidden="true" />
                        <span>View channel message</span>
                      </button>
                    </div>
                  </>
                )}
              </div>
            </div>

            {/* Activity & Comments */}
            <section aria-label="Activity" className="border-t border-border/50 pt-4">
              <h3 className="text-xs font-medium text-muted-foreground">Activity</h3>
              {!commentsLoaded && comments.length === 0 ? (
                <div className="flex items-center justify-center py-6 text-muted-foreground">
                  <Spinner className="size-4" />
                </div>
              ) : comments.length === 0 ? (
                <p className="mt-2.5 text-xs text-muted-foreground/75">
                  {task.created_by_label ? `Created by ${task.created_by_label}` : "Task created"}
                  {task.created_at ? ` · ${formatRelativeTime(task.created_at)}` : ""}
                </p>
              ) : (
                <div className="mt-3 space-y-3">
                  {comments.map((item) => {
                    const itemKey = commentStableKeysRef.current.get(item.id) ?? item.id;
                    if (item.kind === "event") {
                      return (
                        <div
                          key={itemKey}
                          className="flex items-start gap-2 text-xs text-muted-foreground"
                        >
                          <span className="mt-0.5 flex size-4 shrink-0 items-center justify-center">
                            {item.author_profile_id ? (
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
                              <span
                                aria-hidden="true"
                                className="size-1.5 rounded-full bg-muted-foreground/50"
                              />
                            )}
                          </span>
                          <p className="min-w-0 flex-1 leading-relaxed">
                            {item.author_label && (
                              <strong className="font-medium text-foreground/80">
                                {item.author_label}
                              </strong>
                            )}{" "}
                            <span>{item.body}</span>
                            {item.created_at && (
                              <span className="text-muted-foreground/75">
                                {" · "}
                                <time
                                  dateTime={item.created_at}
                                  title={formatShortDate(item.created_at)}
                                >
                                  {formatRelativeTime(item.created_at)}
                                </time>
                              </span>
                            )}
                          </p>
                        </div>
                      );
                    }

                    return (
                      <article key={itemKey} className="flex gap-2.5">
                        <div className="pt-0.5">
                          {item.author_profile_id ? (
                            <span
                              aria-hidden="true"
                              className="flex size-6 shrink-0 items-center justify-center rounded-md bg-blue-500/10 text-blue-600 dark:bg-blue-400/15 dark:text-blue-400"
                            >
                              <Icon icon={Robot01Icon} className="size-3.5" aria-hidden="true" />
                            </span>
                          ) : (
                            <Avatar
                              src={item.author_avatar_url}
                              name={item.author_label}
                              className="size-6 rounded-md text-2xs"
                            />
                          )}
                        </div>
                        <div className="min-w-0 flex-1">
                          <div className="flex items-baseline gap-1.5">
                            <ChannelAuthorTrigger
                              authorLabel={item.author_label}
                              authorUserId={item.author_user_id}
                              authorProfileId={item.author_profile_id}
                              authorAvatarUrl={item.author_avatar_url}
                              members={members}
                              onMention={mentions.insertMentionHandle}
                            />
                            {item.author_profile_id ? (
                              <span className="text-xs text-muted-foreground">
                                Agent ·{" "}
                                <time
                                  dateTime={item.created_at}
                                  title={formatShortDate(item.created_at)}
                                >
                                  {formatRelativeTime(item.created_at)}
                                </time>
                              </span>
                            ) : (
                              <time
                                dateTime={item.created_at}
                                title={formatShortDate(item.created_at)}
                                className="text-xs text-muted-foreground"
                              >
                                {formatRelativeTime(item.created_at)}
                              </time>
                            )}
                          </div>
                          <ChannelMessageBody
                            body={item.body}
                            className="mt-0.5"
                            members={members}
                            onNavigatePath={navigateInternalPath}
                            onMention={mentions.insertMentionHandle}
                          />
                        </div>
                      </article>
                    );
                  })}
                </div>
              )}
            </section>
          </div>
        )}
      </div>

      {/* Sticky minimal Comment Composer */}
      {task !== null && (
        <div className="shrink-0 border-t border-border/50 px-4 py-3">
          <div className="relative">
            <ChannelMentionPopover
              open={mentions.isOpen}
              options={mentions.options}
              activeIndex={mentions.activeIndex}
              onHoverIndex={mentions.setActiveIndex}
              onSelect={mentions.selectOption}
            />
            <div className="rounded-2xl bg-[var(--chat-composer-background,var(--secondary))] p-2">
              <div className="relative">
                <ChannelComposerBackdrop
                  draft={commentDraft}
                  members={members}
                  backdropRef={commentBackdropRef}
                  className="px-2 pb-1 pt-1 font-sans text-sm leading-5"
                />
                <textarea
                  ref={commentInputRef}
                  rows={1}
                  value={commentDraft}
                  onChange={(e) => {
                    setCommentDraft(e.target.value);
                    setCommentCursorPos(e.target.selectionStart ?? e.target.value.length);
                    mentions.resetDismissed();
                    autoResizeCommentInput();
                    if (commentBackdropRef.current) {
                      commentBackdropRef.current.scrollTop = e.currentTarget.scrollTop;
                    }
                  }}
                  onScroll={(e) => {
                    if (commentBackdropRef.current) {
                      commentBackdropRef.current.scrollTop = e.currentTarget.scrollTop;
                    }
                  }}
                  onSelect={(e) => {
                    setCommentCursorPos(e.currentTarget.selectionStart ?? commentDraft.length);
                  }}
                  onKeyDown={handleCommentKeyDown}
                  placeholder="Comment or @mention an agent…"
                  aria-label="Add task comment"
                  className="relative z-10 min-h-7 max-h-36 w-full resize-none border-0 bg-transparent px-2 pb-1 pt-1 font-sans text-sm leading-5 text-foreground placeholder:text-muted-foreground shadow-none outline-none"
                />
              </div>
              <div className="flex items-center justify-between px-1 pt-1">
                <div className="flex items-center gap-0.5">
                  <Button
                    type="button"
                    size="icon"
                    variant="ghost"
                    aria-label="Mention person, agent, project, or space"
                    title="Mention"
                    onClick={() => mentions.triggerMention()}
                    className="size-7 shrink-0 rounded-full text-muted-foreground hover:bg-foreground/10 hover:text-foreground"
                  >
                    <Icon icon={AtIcon} className="size-3.5" aria-hidden="true" />
                  </Button>
                  <Button
                    type="button"
                    size="icon"
                    variant="ghost"
                    aria-label="Reference channel"
                    title="Reference channel"
                    onClick={() => mentions.triggerChannelReference()}
                    className="size-7 shrink-0 rounded-full text-muted-foreground hover:bg-foreground/10 hover:text-foreground"
                  >
                    <Icon icon={HashtagIcon} className="size-3.5" aria-hidden="true" />
                  </Button>
                </div>
                <Button
                  type="button"
                  size="icon"
                  disabled={!commentDraft.trim() || sendingComment}
                  aria-label="Post comment"
                  title="Post comment"
                  onClick={() => void handleSendComment()}
                  className="size-7 shrink-0 rounded-full bg-foreground text-background hover:bg-foreground/90 disabled:opacity-35"
                >
                  <Icon icon={ArrowUp02Icon} className="size-3.5" aria-hidden="true" />
                </Button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Delete confirmation */}
      <AlertDialog open={deleteOpen} onOpenChange={(open) => !deleting && setDeleteOpen(open)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete task?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently deletes "{task?.title}".
            </AlertDialogDescription>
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
