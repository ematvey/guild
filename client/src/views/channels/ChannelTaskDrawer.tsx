// Channel Task Detail Drawer (`/channels/<id>/board/<task_id>`): resizable
// right-hand drawer with editable title & description, status/assignee/dependency
// pickers, claim/run/thread/source-message actions, and delete confirmation.

import {
  useCallback,
  useEffect,
  useMemo,
  useState,
  type CSSProperties,
  type KeyboardEvent,
  type MouseEvent as ReactMouseEvent,
} from "react";
import {
  ArrowLeft02Icon,
  Cancel01Icon,
  CheckmarkCircle02Icon,
  Delete02Icon,
  LinkSquare01Icon,
  Message01Icon,
  PlayIcon,
  Robot01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@guild/ui/components/select";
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
import { listChannelMembers, type ChannelMember } from "../../lib/api/channels";
import {
  claimChannelTask,
  deleteChannelTask,
  runChannelTask,
  updateChannelTask,
  type ChannelTask,
  type ChannelTaskStatus,
} from "../../lib/api/channel-tasks";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { isImeEnter } from "../thread/route";
import { useWorkProfiles } from "../thread/work-profiles-store";
import { CHANNEL_TASK_COLUMNS } from "./ChannelBoardView";
import { removeChannelTask, upsertChannelTask } from "./channel-tasks-store";

const DRAWER_WIDTH_KEY = "guild.channel.taskDrawerWidth";
const UNASSIGNED_VALUE = "__unassigned__";
const NO_DEPENDENCY_VALUE = "__none__";

function formatShortDate(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  return (
    date.toLocaleDateString([], { month: "short", day: "numeric" }) +
    " " +
    date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })
  );
}

export function ChannelTaskDrawer({
  channelId,
  taskId,
  tasks,
  onClose,
  onOpenChat,
  onOpenSourceMessage,
}: {
  channelId: string;
  taskId: string;
  tasks: ChannelTask[];
  onClose: () => void;
  onOpenChat?: (chatId: string) => void;
  onOpenSourceMessage?: (messageId: string) => void;
}) {
  const task = useMemo(() => tasks.find((t) => t.id === taskId) ?? null, [tasks, taskId]);
  const otherTasks = useMemo(() => tasks.filter((t) => t.id !== taskId), [tasks, taskId]);
  const { profiles } = useWorkProfiles();

  const [members, setMembers] = useState<ChannelMember[]>([]);
  const [title, setTitle] = useState(task?.title ?? "");
  const [description, setDescription] = useState(task?.description ?? "");
  const [savingText, setSavingText] = useState(false);
  const [claiming, setClaiming] = useState(false);
  const [running, setRunning] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const [drawerWidth, setDrawerWidth] = useState<number>(() => {
    try {
      const saved = Number(localStorage.getItem(DRAWER_WIDTH_KEY));
      if (Number.isFinite(saved) && saved >= 280 && saved <= 720) return saved;
    } catch {
      /* ignore storage errors */
    }
    return 400;
  });

  const startResize = useCallback(
    (event: ReactMouseEvent<HTMLDivElement>) => {
      event.preventDefault();
      const startX = event.clientX;
      const startW = drawerWidth;
      const onMove = (e: MouseEvent) => {
        const next = Math.max(280, Math.min(720, startW + (startX - e.clientX)));
        setDrawerWidth(next);
      };
      const onUp = (e: MouseEvent) => {
        window.removeEventListener("mousemove", onMove);
        window.removeEventListener("mouseup", onUp);
        const finalW = Math.max(280, Math.min(720, startW + (startX - e.clientX)));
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

  // Sync local title/description drafts when switching tasks or receiving fresh server values.
  useEffect(() => {
    setTitle(task?.title ?? "");
    setDescription(task?.description ?? "");
    setDeleteOpen(false);
  }, [task?.id, task?.title, task?.description]);

  // Load channel members for the assignee picker.
  useEffect(() => {
    let cancelled = false;
    void listChannelMembers(channelId)
      .then((list) => {
        if (!cancelled) setMembers(list);
      })
      .catch(() => {
        /* ignore member fetch failure */
      });
    return () => {
      cancelled = true;
    };
  }, [channelId]);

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
      const updated = await updateChannelTask(channelId, task.id, {
        title: nextTitle,
        description,
      });
      upsertChannelTask(updated);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save task.");
    } finally {
      setSavingText(false);
    }
  }, [channelId, task, title, description, savingText]);

  const handleTitleKeyDown = (event: KeyboardEvent<HTMLInputElement>) => {
    if (event.key === "Enter" && !isImeEnter(event)) {
      event.preventDefault();
      event.currentTarget.blur();
    }
  };

  const handleStatusChange = async (value: string) => {
    if (!task) return;
    const nextStatus = value as ChannelTaskStatus;
    if (nextStatus === task.status) return;
    const prev = task;
    upsertChannelTask({ ...task, status: nextStatus });
    try {
      const updated = await updateChannelTask(channelId, task.id, { status: nextStatus });
      upsertChannelTask(updated);
    } catch (err) {
      upsertChannelTask(prev);
      toast.error(err instanceof Error ? err.message : "Could not update status.");
    }
  };

  const assigneeSelectValue = useMemo(() => {
    if (!task?.assignee_type || !task?.assignee_id) return UNASSIGNED_VALUE;
    return `${task.assignee_type}:${task.assignee_id}`;
  }, [task?.assignee_type, task?.assignee_id]);

  const handleAssigneeChange = async (value: string) => {
    if (!task) return;
    const prev = task;
    let assignee_type: "member" | "profile" | null = null;
    let assignee_id: string | null = null;
    if (value !== UNASSIGNED_VALUE) {
      const sep = value.indexOf(":");
      if (sep > 0) {
        const kind = value.slice(0, sep);
        const id = value.slice(sep + 1);
        if ((kind === "member" || kind === "profile") && id) {
          assignee_type = kind;
          assignee_id = id;
        }
      }
    }
    try {
      const updated = await updateChannelTask(channelId, task.id, {
        assignee_type,
        assignee_id,
      });
      upsertChannelTask(updated);
    } catch (err) {
      upsertChannelTask(prev);
      toast.error(err instanceof Error ? err.message : "Could not update assignee.");
    }
  };

  const dependencySelectValue = task?.blocked_by_task_id ?? NO_DEPENDENCY_VALUE;

  const handleDependencyChange = async (value: string) => {
    if (!task) return;
    const blocked_by_task_id = value === NO_DEPENDENCY_VALUE ? null : value;
    if (blocked_by_task_id === task.blocked_by_task_id) return;
    const prev = task;
    upsertChannelTask({ ...task, blocked_by_task_id });
    try {
      const updated = await updateChannelTask(channelId, task.id, { blocked_by_task_id });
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
      const updated = await claimChannelTask(channelId, task.id);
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
      const updated = await runChannelTask(channelId, task.id);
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
      await deleteChannelTask(channelId, task.id);
      removeChannelTask(channelId, task.id);
      setDeleteOpen(false);
      onClose();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete task.");
    } finally {
      setDeleting(false);
    }
  };

  return (
    <aside
      aria-label="Task details"
      style={{ "--task-drawer-w": `${drawerWidth}px` } as CSSProperties}
      className="relative flex min-h-0 w-full shrink-0 flex-col border-border/60 bg-background md:w-[var(--task-drawer-w)] md:border-l"
    >
      {/* Left-edge drag resize handle on desktop */}
      <div
        role="separator"
        aria-orientation="vertical"
        aria-label="Resize task drawer"
        onMouseDown={startResize}
        className="absolute inset-y-0 -left-1 z-20 hidden w-2 cursor-col-resize transition-colors hover:bg-ring/40 active:bg-ring/60 md:block"
      />

      {/* 44px task drawer header */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/60 px-3 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-1.5">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label="Back to board"
            title="Back to board"
            onClick={onClose}
            className="size-7 text-muted-foreground hover:text-foreground md:hidden"
          >
            <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
          </Button>
          <span className="text-sm font-semibold text-foreground">Task</span>
        </div>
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
      </header>

      {/* Body */}
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none px-4 py-4">
        {task === null ? (
          <div className="py-8 text-sm text-muted-foreground">Task not found.</div>
        ) : (
          <div className="space-y-5">
            {/* Editable title & description */}
            <div className="space-y-2">
              <input
                type="text"
                value={title}
                onChange={(e) => setTitle(e.target.value)}
                onBlur={() => void saveTextChanges()}
                onKeyDown={handleTitleKeyDown}
                placeholder="Task title"
                aria-label="Task title"
                className="w-full border-0 bg-transparent text-base font-semibold text-foreground placeholder:text-muted-foreground shadow-none outline-none"
              />
              <textarea
                rows={4}
                value={description}
                onChange={(e) => setDescription(e.target.value)}
                onBlur={() => void saveTextChanges()}
                placeholder="Add description…"
                aria-label="Task description"
                className="w-full resize-y rounded-md border border-border/60 bg-muted/20 px-3 py-2 text-sm leading-relaxed text-foreground placeholder:text-muted-foreground shadow-none outline-none"
              />
              {textDirty && (
                <div className="flex justify-end">
                  <Button
                    type="button"
                    size="sm"
                    disabled={savingText || !title.trim()}
                    onClick={() => void saveTextChanges()}
                  >
                    {savingText ? "Saving…" : "Save"}
                  </Button>
                </div>
              )}
            </div>

            {/* Metadata line */}
            <p className="text-xs text-muted-foreground">
              {task.created_by_label ? `Created by ${task.created_by_label}` : "Task"}
              {task.updated_at ? ` · Updated ${formatShortDate(task.updated_at)}` : ""}
              {task.claimed_by_label ? ` · Claimed by ${task.claimed_by_label}` : ""}
            </p>

            {/* Fields */}
            <div className="space-y-3.5">
              {/* Status */}
              <div className="space-y-1.5">
                <label className="text-xs font-medium text-muted-foreground">Status</label>
                <Select value={task.status} onValueChange={(v) => void handleStatusChange(v)}>
                  <SelectTrigger aria-label="Task status" className="h-9 text-sm">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {CHANNEL_TASK_COLUMNS.map((col) => (
                      <SelectItem key={col.status} value={col.status}>
                        <span className="flex items-center gap-2">
                          <span
                            aria-hidden="true"
                            className={`size-1.5 shrink-0 rounded-full ${col.dotClass}`}
                          />
                          <span>{col.label}</span>
                        </span>
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              {/* Assignee */}
              <div className="space-y-1.5">
                <label className="text-xs font-medium text-muted-foreground">Assignee</label>
                <Select value={assigneeSelectValue} onValueChange={(v) => void handleAssigneeChange(v)}>
                  <SelectTrigger aria-label="Task assignee" className="h-9 text-sm">
                    <SelectValue placeholder="Unassigned" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value={UNASSIGNED_VALUE}>Unassigned</SelectItem>
                    {profiles.map((profile) => (
                      <SelectItem key={`profile:${profile.id}`} value={`profile:${profile.id}`}>
                        <span className="flex items-center gap-1.5">
                          <Icon
                            icon={Robot01Icon}
                            className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                            aria-hidden="true"
                          />
                          <span>{profile.label}</span>
                        </span>
                      </SelectItem>
                    ))}
                    {members.map((member) => (
                      <SelectItem key={`member:${member.id}`} value={`member:${member.id}`}>
                        {member.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              {/* Dependency (Blocked by) */}
              <div className="space-y-1.5">
                <label className="text-xs font-medium text-muted-foreground">Blocked by</label>
                <Select value={dependencySelectValue} onValueChange={(v) => void handleDependencyChange(v)}>
                  <SelectTrigger aria-label="Blocked by task" className="h-9 text-sm">
                    <SelectValue placeholder="None" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value={NO_DEPENDENCY_VALUE}>None</SelectItem>
                    {otherTasks.map((candidate) => (
                      <SelectItem key={candidate.id} value={candidate.id}>
                        <FadeText className="max-w-[30ch]">{candidate.title}</FadeText>
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </div>

            {/* Action buttons */}
            <div className="space-y-2 border-t border-border/60 pt-4">
              <div className="flex flex-wrap gap-2">
                {task.status === "queued" && (
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    disabled={claiming}
                    onClick={() => void handleClaim()}
                  >
                    {claiming ? (
                      <Spinner className="size-3.5" />
                    ) : (
                      <Icon icon={CheckmarkCircle02Icon} className="size-4" aria-hidden="true" />
                    )}
                    Claim
                  </Button>
                )}

                {task.assignee_type === "profile" && task.assignee_id && (
                  <Button
                    type="button"
                    size="sm"
                    disabled={running}
                    onClick={() => void handleRunAgent()}
                  >
                    {running ? (
                      <Spinner className="size-3.5" />
                    ) : (
                      <Icon icon={PlayIcon} className="size-4" aria-hidden="true" />
                    )}
                    Run agent
                  </Button>
                )}

                {task.chat_id && onOpenChat && (
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => onOpenChat(task.chat_id!)}
                  >
                    <Icon icon={LinkSquare01Icon} className="size-4" aria-hidden="true" />
                    Open thread
                  </Button>
                )}

                {task.source_message_id && onOpenSourceMessage && (
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => onOpenSourceMessage(task.source_message_id!)}
                  >
                    <Icon icon={Message01Icon} className="size-4" aria-hidden="true" />
                    View source message
                  </Button>
                )}
              </div>

              <div className="pt-2">
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  className="text-destructive hover:bg-destructive/10 hover:text-destructive"
                  onClick={() => setDeleteOpen(true)}
                >
                  <Icon icon={Delete02Icon} className="size-4" aria-hidden="true" />
                  Delete task
                </Button>
              </div>
            </div>
          </div>
        )}
      </div>

      {/* Delete confirmation */}
      <AlertDialog open={deleteOpen} onOpenChange={(open) => !deleting && setDeleteOpen(open)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete task?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently removes "{task?.title ?? "this task"}" from the channel board.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              className="bg-destructive text-white"
              onClick={(e) => {
                e.preventDefault();
                void handleDelete();
              }}
            >
              {deleting ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </aside>
  );
}
