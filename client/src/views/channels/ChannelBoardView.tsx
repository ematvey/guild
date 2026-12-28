// Channel Kanban Task Board (`/channels/<id>/board`): 5 status columns,
// inline per-column quick-add, HTML5 drag-and-drop between columns, quick
// status menu, and click-to-open task detail drawer.

import { useCallback, useMemo, useState, type DragEvent, type FormEvent, type KeyboardEvent } from "react";
import {
  Add01Icon,
  Delete02Icon,
  Message01Icon,
  MoreHorizontalIcon,
  Robot01Icon,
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
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { toast } from "sonner";
import {
  createChannelTask,
  deleteChannelTask,
  updateChannelTask,
  type ChannelTask,
  type ChannelTaskStatus,
} from "../../lib/api/channel-tasks";
import { isImeEnter } from "../thread/route";
import { removeChannelTask, upsertChannelTask } from "./channel-tasks-store";

export interface TaskStatusMeta {
  status: ChannelTaskStatus;
  label: string;
  dotClass: string;
}

export const CHANNEL_TASK_COLUMNS: readonly TaskStatusMeta[] = [
  { status: "queued", label: "Queued", dotClass: "bg-muted-foreground/60" },
  { status: "in_progress", label: "In Progress", dotClass: "bg-blue-500" },
  { status: "blocked", label: "Blocked", dotClass: "bg-amber-500" },
  { status: "needs_review", label: "Needs Review", dotClass: "bg-violet-500" },
  { status: "done", label: "Done", dotClass: "bg-emerald-500" },
] as const;

export function ChannelBoardView({
  channelId,
  tasks,
  loaded,
  selectedTaskId = null,
  onSelectTask,
}: {
  channelId: string;
  tasks: ChannelTask[];
  loaded: boolean;
  selectedTaskId?: string | null;
  onSelectTask: (taskId: string) => void;
}) {
  const [addingStatus, setAddingStatus] = useState<ChannelTaskStatus | null>(null);
  const [quickTitle, setQuickTitle] = useState("");
  const [creating, setCreating] = useState(false);
  const [draggingTaskId, setDraggingTaskId] = useState<string | null>(null);
  const [dragOverStatus, setDragOverStatus] = useState<ChannelTaskStatus | null>(null);

  const tasksByStatus = useMemo(() => {
    const grouped: Record<ChannelTaskStatus, ChannelTask[]> = {
      queued: [],
      in_progress: [],
      blocked: [],
      needs_review: [],
      done: [],
    };
    for (const task of tasks) {
      if (grouped[task.status]) {
        grouped[task.status].push(task);
      } else {
        grouped.queued.push(task);
      }
    }
    return grouped;
  }, [tasks]);

  const tasksById = useMemo(() => {
    const map = new Map<string, ChannelTask>();
    for (const task of tasks) map.set(task.id, task);
    return map;
  }, [tasks]);

  const openQuickAdd = (status: ChannelTaskStatus) => {
    setAddingStatus(status);
    setQuickTitle("");
  };

  const cancelQuickAdd = () => {
    setAddingStatus(null);
    setQuickTitle("");
  };

  const handleQuickAddSubmit = async (status: ChannelTaskStatus, event?: FormEvent) => {
    event?.preventDefault();
    const trimmed = quickTitle.trim();
    if (!trimmed || creating) return;
    setCreating(true);
    try {
      const created = await createChannelTask(channelId, {
        title: trimmed,
        status,
      });
      upsertChannelTask(created);
      setQuickTitle("");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not create task.");
    } finally {
      setCreating(false);
    }
  };

  const handleQuickAddKeyDown = (status: ChannelTaskStatus, event: KeyboardEvent<HTMLInputElement>) => {
    if (event.key === "Escape") {
      event.preventDefault();
      cancelQuickAdd();
    } else if (event.key === "Enter" && !isImeEnter(event)) {
      event.preventDefault();
      void handleQuickAddSubmit(status);
    }
  };

  const handleMoveStatus = useCallback(
    async (task: ChannelTask, nextStatus: ChannelTaskStatus) => {
      if (task.status === nextStatus) return;
      const previous = task;
      upsertChannelTask({ ...task, status: nextStatus });
      try {
        const updated = await updateChannelTask(channelId, task.id, { status: nextStatus });
        upsertChannelTask(updated);
      } catch (err) {
        upsertChannelTask(previous);
        toast.error(err instanceof Error ? err.message : "Could not move task.");
      }
    },
    [channelId],
  );

  const handleDeleteTask = useCallback(
    async (task: ChannelTask) => {
      try {
        await deleteChannelTask(channelId, task.id);
        removeChannelTask(channelId, task.id);
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not delete task.");
      }
    },
    [channelId],
  );

  const handleCardDragStart = (event: DragEvent<HTMLDivElement>, taskId: string) => {
    event.dataTransfer.setData("text/plain", taskId);
    event.dataTransfer.effectAllowed = "move";
    setDraggingTaskId(taskId);
  };

  const handleCardDragEnd = () => {
    setDraggingTaskId(null);
    setDragOverStatus(null);
  };

  const handleColumnDragOver = (event: DragEvent<HTMLElement>, status: ChannelTaskStatus) => {
    event.preventDefault();
    event.dataTransfer.dropEffect = "move";
    if (dragOverStatus !== status) setDragOverStatus(status);
  };

  const handleColumnDragLeave = (event: DragEvent<HTMLElement>, status: ChannelTaskStatus) => {
    const related = event.relatedTarget as Node | null;
    if (related && event.currentTarget.contains(related)) return;
    if (dragOverStatus === status) setDragOverStatus(null);
  };

  const handleColumnDrop = (event: DragEvent<HTMLElement>, status: ChannelTaskStatus) => {
    event.preventDefault();
    const droppedId = event.dataTransfer.getData("text/plain") || draggingTaskId;
    setDraggingTaskId(null);
    setDragOverStatus(null);
    if (!droppedId) return;
    const task = tasksById.get(droppedId);
    if (!task || task.status === status) return;
    void handleMoveStatus(task, status);
  };

  if (!loaded && tasks.length === 0) {
    return (
      <div className="flex min-h-0 flex-1 items-center justify-center text-muted-foreground">
        <Spinner className="size-5" />
      </div>
    );
  }

  return (
    <div
      data-scrollable
      className="min-h-0 flex-1 overflow-x-auto overflow-y-hidden overscroll-none px-4 pb-4 pt-2"
    >
      <div className="flex h-full min-w-max gap-3">
        {CHANNEL_TASK_COLUMNS.map((col) => {
          const colTasks = tasksByStatus[col.status];
          const isDropTarget = dragOverStatus === col.status;
          const isAdding = addingStatus === col.status;

          return (
            <section
              key={col.status}
              aria-label={col.label}
              onDragOver={(e) => handleColumnDragOver(e, col.status)}
              onDragLeave={(e) => handleColumnDragLeave(e, col.status)}
              onDrop={(e) => handleColumnDrop(e, col.status)}
              className={`flex h-full w-72 shrink-0 flex-col rounded-lg border border-border/50 bg-muted/25 transition-colors ${
                isDropTarget ? "border-foreground/30 bg-accent/35" : ""
              }`}
            >
              {/* Column header */}
              <div className="flex shrink-0 items-center justify-between gap-2 px-3 py-2.5">
                <div className="flex min-w-0 items-center gap-2">
                  <span
                    aria-hidden="true"
                    className={`size-1.5 shrink-0 rounded-full ${col.dotClass}`}
                  />
                  <FadeText className="text-sm font-medium text-foreground">{col.label}</FadeText>
                  <span className="shrink-0 text-xs tabular-nums text-muted-foreground">
                    {colTasks.length}
                  </span>
                </div>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label={`Add task to ${col.label}`}
                  title={`Add task to ${col.label}`}
                  onClick={() => (isAdding ? cancelQuickAdd() : openQuickAdd(col.status))}
                  className="size-6 shrink-0 text-muted-foreground hover:text-foreground"
                >
                  <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                </Button>
              </div>

              {/* Column cards */}
              <div
                data-scrollable
                className="min-h-0 flex-1 space-y-2 overflow-y-auto overscroll-none px-2 pb-2"
              >
                {isAdding && (
                  <form
                    onSubmit={(e) => void handleQuickAddSubmit(col.status, e)}
                    className="rounded-lg border border-border/70 bg-background p-2.5"
                  >
                    <input
                      autoFocus
                      type="text"
                      value={quickTitle}
                      disabled={creating}
                      onChange={(e) => setQuickTitle(e.target.value)}
                      onKeyDown={(e) => handleQuickAddKeyDown(col.status, e)}
                      placeholder="Task title…"
                      aria-label={`New task in ${col.label}`}
                      className="w-full border-0 bg-transparent text-sm text-foreground placeholder:text-muted-foreground shadow-none outline-none"
                    />
                    <div className="mt-2 flex items-center justify-end gap-1.5">
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={creating}
                        onClick={cancelQuickAdd}
                        className="h-7 px-2 text-xs text-muted-foreground"
                      >
                        Cancel
                      </Button>
                      <Button
                        type="submit"
                        size="sm"
                        disabled={!quickTitle.trim() || creating}
                        className="h-7 px-2.5 text-xs"
                      >
                        {creating ? "Adding…" : "Add"}
                      </Button>
                    </div>
                  </form>
                )}

                {colTasks.length === 0 && !isAdding ? (
                  <div className="px-2 py-6 text-center text-xs text-muted-foreground/70">
                    No tasks
                  </div>
                ) : (
                  colTasks.map((task) => {
                    const isSelected = selectedTaskId === task.id;
                    const isDragging = draggingTaskId === task.id;
                    const hasAssignee = Boolean(task.assignee_id && task.assignee_label);
                    const hasBlocked = Boolean(task.blocked_by_task_id);
                    const hasThread = Boolean(task.chat_id);
                    const showMeta = hasAssignee || hasBlocked || hasThread;

                    return (
                      <div
                        key={task.id}
                        draggable
                        onDragStart={(e) => handleCardDragStart(e, task.id)}
                        onDragEnd={handleCardDragEnd}
                        onClick={() => onSelectTask(task.id)}
                        role="button"
                        tabIndex={0}
                        onKeyDown={(e) => {
                          if (e.key === "Enter" || e.key === " ") {
                            e.preventDefault();
                            onSelectTask(task.id);
                          }
                        }}
                        className={`group/card relative cursor-pointer rounded-lg border p-3 text-left transition-colors ${
                          isSelected
                            ? "border-foreground/30 bg-accent/40"
                            : "border-border/60 bg-background hover:border-border"
                        } ${isDragging ? "opacity-50" : ""}`}
                      >
                        <div className="flex items-start justify-between gap-2">
                          <FadeText className="min-w-0 flex-1 text-sm font-medium text-foreground">
                            {task.title}
                          </FadeText>
                          <div
                            onClick={(e) => e.stopPropagation()}
                            onKeyDown={(e) => e.stopPropagation()}
                            className="shrink-0 opacity-0 transition-opacity group-hover/card:opacity-100 focus-within:opacity-100"
                          >
                            <DropdownMenu>
                              <DropdownMenuTrigger asChild>
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="icon"
                                  aria-label={`Task actions for ${task.title}`}
                                  className="size-6 text-muted-foreground hover:text-foreground"
                                >
                                  <Icon icon={MoreHorizontalIcon} className="size-3.5" aria-hidden="true" />
                                </Button>
                              </DropdownMenuTrigger>
                              <DropdownMenuContent align="end" className="w-44">
                                {CHANNEL_TASK_COLUMNS.map((target) => (
                                  <DropdownMenuItem
                                    key={target.status}
                                    disabled={target.status === task.status}
                                    onSelect={() => void handleMoveStatus(task, target.status)}
                                  >
                                    <span
                                      aria-hidden="true"
                                      className={`size-1.5 shrink-0 rounded-full ${target.dotClass}`}
                                    />
                                    Move to {target.label}
                                  </DropdownMenuItem>
                                ))}
                                <DropdownMenuSeparator />
                                <DropdownMenuItem
                                  className="text-destructive focus:text-destructive"
                                  onSelect={() => void handleDeleteTask(task)}
                                >
                                  <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                                  Delete task
                                </DropdownMenuItem>
                              </DropdownMenuContent>
                            </DropdownMenu>
                          </div>
                        </div>

                        {showMeta && (
                          <div className="mt-2 flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
                            {hasAssignee && (
                              <span className="flex min-w-0 items-center gap-1">
                                {task.assignee_type === "profile" ? (
                                  <Icon
                                    icon={Robot01Icon}
                                    className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                                    aria-hidden="true"
                                  />
                                ) : (
                                  <Avatar
                                    name={task.assignee_label}
                                    className="size-4 shrink-0 rounded-sm text-3xs"
                                  />
                                )}
                                <FadeText className="min-w-0 max-w-[16ch]">{task.assignee_label}</FadeText>
                              </span>
                            )}
                            {hasAssignee && (hasBlocked || hasThread) && (
                              <span aria-hidden="true">·</span>
                            )}
                            {hasBlocked && (
                              <span className="shrink-0 font-medium text-amber-600 dark:text-amber-400">
                                Blocked
                              </span>
                            )}
                            {hasBlocked && hasThread && <span aria-hidden="true">·</span>}
                            {hasThread && (
                              <span className="inline-flex shrink-0 items-center gap-1 text-muted-foreground">
                                <Icon icon={Message01Icon} className="size-3" aria-hidden="true" />
                                <span>Thread</span>
                              </span>
                            )}
                          </div>
                        )}
                      </div>
                    );
                  })
                )}
              </div>
            </section>
          );
        })}
      </div>
    </div>
  );
}
