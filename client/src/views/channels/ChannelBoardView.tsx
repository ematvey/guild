// Channel Tasks surface (`/channels/<id>/board`): Linear-inspired sleek List
// (default) and borderless Board views with geometric semantic status icons,
// inline status & assignee pickers, instant search/filter bar, keyboard `c`
// quick-create, and drag-and-drop between columns.

import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type DragEvent,
  type FormEvent,
  type KeyboardEvent,
} from "react";
import {
  Add01Icon,
  AlertCircleIcon,
  ArrowDown01Icon,
  ArrowRight01Icon,
  Cancel01Icon,
  CheckmarkCircle02Icon,
  DashedLineCircleIcon,
  Delete02Icon,
  KanbanIcon,
  LeftToRightListBulletIcon,
  Message01Icon,
  MoreHorizontalIcon,
  Progress02Icon,
  Progress03Icon,
  Robot01Icon,
  Search01Icon,
  Task01Icon,
  Tick02Icon,
  UserAdd01Icon,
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
import { toast } from "sonner";
import {
  createTask,
  deleteBoardStatus,
  deleteTask,
  listBoardStatuses,
  updateTask,
  upsertBoardStatus,
  type BoardStatus,
  type ChannelTask,
  type ChannelTaskStatus,
} from "../../lib/api/channel-tasks";
import { projectsStore } from "../thread/chat-stores";
import { isImeEnter } from "../thread/route";
import { useWorkProfiles } from "../thread/work-profiles-store";
import { chatsStore } from "../thread/chat-stores";
import { useChannelList } from "./channels-store";
import { removeChannelTask, upsertChannelTask } from "./channel-tasks-store";

export interface TaskAssigneePerson {
  id: string;
  label: string;
  email?: string;
  avatar_url?: string | null;
}

export interface TaskStatusMeta {
  status: ChannelTaskStatus;
  label: string;
  dotClass: string;
  iconClass: string;
  icon: typeof DashedLineCircleIcon;
}

export const CHANNEL_TASK_COLUMNS: readonly TaskStatusMeta[] = [
  {
    status: "queued",
    label: "Queued",
    dotClass: "bg-muted-foreground/60",
    iconClass: "text-muted-foreground/80",
    icon: DashedLineCircleIcon,
  },
  {
    status: "in_progress",
    label: "In Progress",
    dotClass: "bg-blue-500",
    iconClass: "text-blue-500 dark:text-blue-400",
    icon: Progress02Icon,
  },
  {
    status: "blocked",
    label: "Blocked",
    dotClass: "bg-amber-500",
    iconClass: "text-amber-500 dark:text-amber-400",
    icon: AlertCircleIcon,
  },
  {
    status: "needs_review",
    label: "Needs Review",
    dotClass: "bg-violet-500",
    iconClass: "text-violet-500 dark:text-violet-400",
    icon: Progress03Icon,
  },
  {
    status: "done",
    label: "Done",
    dotClass: "bg-emerald-500",
    iconClass: "text-emerald-500 dark:text-emerald-400",
    icon: CheckmarkCircle02Icon,
  },
] as const;

const STATUS_META_MAP: Record<ChannelTaskStatus, TaskStatusMeta> = Object.fromEntries(
  CHANNEL_TASK_COLUMNS.map((c) => [c.status, c]),
) as Record<ChannelTaskStatus, TaskStatusMeta>;

export function getTaskStatusMeta(status: ChannelTaskStatus): TaskStatusMeta {
  if (STATUS_META_MAP[status]) return STATUS_META_MAP[status];
  const label = status
    .split(/[_-]+/)
    .filter(Boolean)
    .map((w) => w.charAt(0).toUpperCase() + w.slice(1))
    .join(" ");
  return {
    status,
    label: label || status,
    dotClass: "bg-blue-500",
    iconClass: "text-blue-500 dark:text-blue-400",
    icon: Progress02Icon,
  };
}

export function TaskStatusIcon({
  status,
  className = "size-3.5",
}: {
  status: ChannelTaskStatus;
  className?: string;
}) {
  const meta = getTaskStatusMeta(status);
  return <Icon icon={meta.icon} className={`shrink-0 ${meta.iconClass} ${className}`} aria-hidden="true" />;
}

type LayoutMode = "list" | "board";
type QuickFilter = "all" | "active" | "needs_review" | "agents" | "unassigned";

const LAYOUT_STORAGE_KEY = "guild.channel.tasksLayout";

function formatCompactRelative(iso: string): string {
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

function isEditableElement(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName;
  return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || target.isContentEditable;
}

export function ChannelBoardView({
  channelId = null,
  projectId = null,
  tasks,
  loaded,
  members = [],
  selectedTaskId = null,
  onSelectTask,
}: {
  channelId?: string | null;
  projectId?: string | null;
  tasks: ChannelTask[];
  loaded: boolean;
  members?: TaskAssigneePerson[];
  selectedTaskId?: string | null;
  onSelectTask: (taskId: string) => void;
}) {
  const { profiles } = useWorkProfiles();
  const chats = chatsStore.use();
  const activeWorkingChatIds = useMemo(() => {
    const set = new Set<string>();
    for (const c of chats ?? []) {
      if (c.generating || c.working) set.add(c.id);
    }
    return set;
  }, [chats]);
  const channels = useChannelList();
  const projects = projectsStore.use();
  const isGlobalMode = !channelId && !projectId;

  const channelNamesById = useMemo(() => {
    const map = new Map<string, string>();
    for (const ch of channels ?? []) map.set(ch.id, ch.name);
    return map;
  }, [channels]);

  const projectNamesById = useMemo(() => {
    const map = new Map<string, string>();
    for (const proj of projects ?? []) map.set(proj.id, proj.name);
    return map;
  }, [projects]);

  const getContextLabel = useCallback(
    (task: ChannelTask): string | null => {
      if (!isGlobalMode) return null;
      const parts: string[] = [];
      if (task.channel_id) {
        const chName = channelNamesById.get(task.channel_id);
        if (chName) parts.push(`#${chName}`);
      }
      if (task.project_id) {
        const projName = projectNamesById.get(task.project_id);
        if (projName) parts.push(projName);
      }
      return parts.length > 0 ? parts.join(" · ") : null;
    },
    [isGlobalMode, channelNamesById, projectNamesById],
  );

  const [layout, setLayout] = useState<LayoutMode>(() => {
    try {
      const saved = localStorage.getItem(LAYOUT_STORAGE_KEY);
      if (saved === "board" || saved === "list") return saved;
    } catch {
      /* ignore storage errors */
    }
    return "list";
  });
  const [filter, setFilter] = useState<QuickFilter>("all");
  const [searchQuery, setSearchQuery] = useState("");
  const [collapsed, setCollapsed] = useState<Partial<Record<ChannelTaskStatus, boolean>>>({});

  const [addingStatus, setAddingStatus] = useState<ChannelTaskStatus | null>(null);
  const [quickTitle, setQuickTitle] = useState("");
  const [creating, setCreating] = useState(false);

  const [draggingTaskId, setDraggingTaskId] = useState<string | null>(null);
  const [dragOverStatus, setDragOverStatus] = useState<ChannelTaskStatus | null>(null);

  const [boardStatuses, setBoardStatuses] = useState<BoardStatus[]>([]);
  const [addingColumn, setAddingColumn] = useState(false);
  const [newColumnLabel, setNewColumnLabel] = useState("");
  const [savingColumn, setSavingColumn] = useState(false);

  const quickInputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    if (!channelId) {
      setBoardStatuses([]);
      return;
    }
    let cancelled = false;
    void listBoardStatuses(channelId)
      .then((list) => {
        if (!cancelled) setBoardStatuses(list);
      })
      .catch(() => {
        /* fallback to default columns */
      });
    return () => {
      cancelled = true;
    };
  }, [channelId]);

  const activeColumns = useMemo(() => {
    if (boardStatuses.length > 0) {
      return boardStatuses.map((bs) => {
        const base = getTaskStatusMeta(bs.slug);
        return {
          ...base,
          status: bs.slug,
          label: bs.label || base.label,
          color: bs.color || "muted",
          position: bs.position,
          listenerProfileIds: bs.listener_profile_ids ?? [],
          listeners: bs.listeners ?? [],
        };
      });
    }
    return CHANNEL_TASK_COLUMNS.map((c, idx) => ({
      ...c,
      color: "muted",
      position: (idx + 1) * 1000,
      listenerProfileIds: [] as string[],
      listeners: [] as { id: string; slug: string; label: string }[],
    }));
  }, [boardStatuses]);

  const handleToggleColumnListener = useCallback(
    async (
      col: { status: string; label: string; color: string; position: number; listenerProfileIds: string[] },
      profileId: string,
    ) => {
      if (!channelId) return;
      const has = col.listenerProfileIds.includes(profileId);
      const nextIds = has
        ? col.listenerProfileIds.filter((id) => id !== profileId)
        : [...col.listenerProfileIds, profileId];
      try {
        const updated = await upsertBoardStatus(channelId, {
          slug: col.status,
          label: col.label,
          color: col.color,
          position: col.position,
          listener_profile_ids: nextIds,
        });
        setBoardStatuses(updated);
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not update column listeners.");
      }
    },
    [channelId],
  );

  const handleAddColumnSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!channelId || savingColumn) return;
    const label = newColumnLabel.trim();
    if (!label) return;
    setSavingColumn(true);
    try {
      const maxPos = activeColumns.reduce((acc, c) => Math.max(acc, c.position), 0);
      const updated = await upsertBoardStatus(channelId, {
        label,
        color: "blue",
        position: maxPos + 500,
        listener_profile_ids: [],
      });
      setBoardStatuses(updated);
      setNewColumnLabel("");
      setAddingColumn(false);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not add status.");
    } finally {
      setSavingColumn(false);
    }
  };

  const handleDeleteColumn = useCallback(
    async (slug: string) => {
      if (!channelId) return;
      try {
        const updated = await deleteBoardStatus(channelId, slug);
        setBoardStatuses(updated);
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not remove status.");
      }
    },
    [channelId],
  );

  const switchLayout = (next: LayoutMode) => {
    setLayout(next);
    try {
      localStorage.setItem(LAYOUT_STORAGE_KEY, next);
    } catch {
      /* ignore storage errors */
    }
  };

  const openQuickAdd = useCallback((status: ChannelTaskStatus) => {
    setCollapsed((prev) => ({ ...prev, [status]: false }));
    setAddingStatus(status);
    setQuickTitle("");
    requestAnimationFrame(() => quickInputRef.current?.focus());
  }, []);

  const cancelQuickAdd = useCallback(() => {
    setAddingStatus(null);
    setQuickTitle("");
  }, []);

  // Keyboard shortcut: `c` opens inline quick-add in Queued.
  useEffect(() => {
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey) return;
      if (isEditableElement(event.target)) return;
      if (event.key === "c" || event.key === "C") {
        event.preventDefault();
        openQuickAdd("queued");
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [openQuickAdd]);

  const filteredTasks = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    return tasks.filter((task) => {
      if (filter === "active" && task.status === "done") return false;
      if (filter === "needs_review" && task.status !== "needs_review") return false;
      if (filter === "agents" && task.assignee_type !== "profile") return false;
      if (filter === "unassigned" && task.assignee_id !== null) return false;
      if (q) {
        const ctx = getContextLabel(task) ?? "";
        const hay = `${task.title} ${task.description} ${task.assignee_label} ${ctx}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  }, [tasks, filter, searchQuery, getContextLabel]);

  const tasksByStatus = useMemo(() => {
    const grouped: Record<string, ChannelTask[]> = {};
    for (const col of activeColumns) {
      grouped[col.status] = [];
    }
    if (!grouped.queued) grouped.queued = [];
    for (const task of filteredTasks) {
      if (grouped[task.status]) {
        grouped[task.status].push(task);
      } else {
        grouped.queued.push(task);
      }
    }
    return grouped;
  }, [filteredTasks, activeColumns]);

  const tasksById = useMemo(() => {
    const map = new Map<string, ChannelTask>();
    for (const task of tasks) map.set(task.id, task);
    return map;
  }, [tasks]);

  const handleQuickAddSubmit = async (status: ChannelTaskStatus, event?: FormEvent) => {
    event?.preventDefault();
    const trimmed = quickTitle.trim();
    if (!trimmed || creating) return;
    setCreating(true);
    try {
      const created = await createTask({
        title: trimmed,
        status,
        ...(channelId ? { channel_id: channelId } : {}),
        ...(projectId ? { project_id: projectId } : {}),
      });
      upsertChannelTask(created);
      setQuickTitle("");
      requestAnimationFrame(() => quickInputRef.current?.focus());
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
        const updated = await updateTask(task.id, { status: nextStatus });
        upsertChannelTask(updated);
      } catch (err) {
        upsertChannelTask(previous);
        toast.error(err instanceof Error ? err.message : "Could not move task.");
      }
    },
    [],
  );

  const handleAssign = useCallback(
    async (
      task: ChannelTask,
      assignee_type: "member" | "profile" | null,
      assignee_id: string | null,
      assignee_label: string,
    ) => {
      if (task.assignee_type === assignee_type && task.assignee_id === assignee_id) return;
      const previous = task;
      upsertChannelTask({ ...task, assignee_type, assignee_id, assignee_label });
      try {
        const updated = await updateTask(task.id, { assignee_type, assignee_id });
        upsertChannelTask(updated);
      } catch (err) {
        upsertChannelTask(previous);
        toast.error(err instanceof Error ? err.message : "Could not update assignee.");
      }
    },
    [],
  );

  const handleDeleteTask = useCallback(
    async (task: ChannelTask) => {
      try {
        await deleteTask(task.id);
        removeChannelTask(task.id);
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not delete task.");
      }
    },
    [],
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

  const renderAssigneePicker = (task: ChannelTask, compact = false) => {
    const hasAssignee = Boolean(task.assignee_id && task.assignee_label);
    return (
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <button
            type="button"
            onClick={(e) => e.stopPropagation()}
            aria-label={hasAssignee ? `Assigned to ${task.assignee_label}` : `Assign ${task.title}`}
            title={hasAssignee ? task.assignee_label : "Assign"}
            className={`flex min-w-0 items-center gap-1.5 rounded-md px-1.5 py-0.5 text-xs transition-colors hover:bg-accent/70 ${
              hasAssignee
                ? "text-muted-foreground hover:text-foreground"
                : "text-muted-foreground/50 opacity-0 group-hover/row:opacity-100 group-hover/card:opacity-100 focus-visible:opacity-100 hover:text-foreground"
            }`}
          >
            {hasAssignee ? (
              <>
                {task.assignee_type === "profile" ? (
                  <span className="relative flex shrink-0 items-center justify-center">
                    <Icon
                      icon={Robot01Icon}
                      className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                      aria-hidden="true"
                    />
                    {task.chat_id && activeWorkingChatIds.has(task.chat_id) && (
                      <span
                        title="Agent is working"
                        className="absolute -right-0.5 -top-0.5 size-1.5 animate-pulse rounded-full bg-blue-500 ring-1 ring-background"
                      />
                    )}
                  </span>
                ) : (
                  <Avatar
                    name={task.assignee_label}
                    className="size-4 shrink-0 rounded-full text-3xs"
                  />
                )}
                {!compact && (
                  <FadeText className="hidden min-w-0 max-w-[14ch] sm:block">{task.assignee_label}</FadeText>
                )}
              </>
            ) : (
              <Icon icon={UserAdd01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
            )}
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="max-h-72 w-56 overflow-y-auto" onClick={(e) => e.stopPropagation()}>
          <DropdownMenuItem onSelect={() => void handleAssign(task, null, null, "")}>
            <span className="flex-1 text-muted-foreground">Unassigned</span>
            {!hasAssignee && (
              <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
            )}
          </DropdownMenuItem>
          {profiles.length > 0 && (
            <>
              <DropdownMenuSeparator />
              <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">
                Agents
              </DropdownMenuLabel>
              {profiles.map((p) => {
                const selected = task.assignee_type === "profile" && task.assignee_id === p.id;
                return (
                  <DropdownMenuItem
                    key={p.id}
                    onSelect={() => void handleAssign(task, "profile", p.id, p.label)}
                  >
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
              <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">
                People
              </DropdownMenuLabel>
              {members.map((m) => {
                const label = m.label || m.email || m.id;
                const selected = task.assignee_type === "member" && task.assignee_id === m.id;
                return (
                  <DropdownMenuItem
                    key={m.id}
                    onSelect={() => void handleAssign(task, "member", m.id, label)}
                  >
                    <Avatar src={m.avatar_url ?? undefined} name={label} className="size-4 shrink-0 rounded-full text-3xs" />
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
    );
  };

  const renderTaskOverflowMenu = (task: ChannelTask) => (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          onClick={(e) => e.stopPropagation()}
          aria-label={`Task actions for ${task.title}`}
          className="size-6 shrink-0 text-muted-foreground hover:text-foreground"
        >
          <Icon icon={MoreHorizontalIcon} className="size-3.5" aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-44" onClick={(e) => e.stopPropagation()}>
        {activeColumns.map((target) => (
          <DropdownMenuItem
            key={target.status}
            disabled={target.status === task.status}
            onSelect={() => void handleMoveStatus(task, target.status)}
          >
            <TaskStatusIcon status={target.status} className="size-3.5" />
            {target.label}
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
  );

  if (!loaded && tasks.length === 0) {
    return (
      <div className="flex min-h-0 flex-1 items-center justify-center text-muted-foreground">
        <Spinner className="size-5" />
      </div>
    );
  }

  const listGroups = activeColumns.filter(
    (col) => tasksByStatus[col.status].length > 0 || addingStatus === col.status,
  );
  const showEmptyCanvas = tasks.length === 0 && addingStatus === null;
  const showNoFilterMatches = tasks.length > 0 && filteredTasks.length === 0 && addingStatus === null;

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
      {/* Compact 36px Linear-style sub-toolbar */}
      <div className="flex h-10 shrink-0 items-center justify-between gap-3 border-b border-border/50 px-4">
        <div className="flex min-w-0 flex-1 items-center gap-3">
          {/* Inline search */}
          <div className="flex min-w-[110px] max-w-[200px] flex-1 items-center gap-1.5">
            <Icon
              icon={Search01Icon}
              className="size-3.5 shrink-0 text-muted-foreground/70"
              aria-hidden="true"
            />
            <input
              type="text"
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              placeholder="Filter tasks…"
              aria-label="Filter tasks"
              className="w-full min-w-0 border-0 bg-transparent text-xs text-foreground placeholder:text-muted-foreground/70 shadow-none outline-none"
            />
            {searchQuery && (
              <button
                type="button"
                aria-label="Clear filter"
                onClick={() => setSearchQuery("")}
                className="text-muted-foreground hover:text-foreground"
              >
                <Icon icon={Cancel01Icon} className="size-3" aria-hidden="true" />
              </button>
            )}
          </div>

          <span className="hidden h-3.5 w-px shrink-0 bg-border/60 sm:block" aria-hidden="true" />

          {/* Quiet text filter tabs */}
          <div
            role="tablist"
            aria-label="Filter tasks by scope"
            className="hidden min-w-0 items-center gap-1 overflow-x-auto sm:flex"
          >
            {(
              [
                { id: "all", label: "All" },
                { id: "active", label: "Active" },
                { id: "needs_review", label: "Needs review" },
                { id: "agents", label: "Agents" },
                { id: "unassigned", label: "Unassigned" },
              ] as const
            ).map((item) => (
              <button
                key={item.id}
                type="button"
                role="tab"
                aria-selected={filter === item.id}
                onClick={() => setFilter(item.id)}
                className={`shrink-0 whitespace-nowrap rounded-md px-2 py-1 text-xs transition-colors ${
                  filter === item.id
                    ? "bg-accent/60 font-medium text-foreground"
                    : "text-muted-foreground hover:text-foreground"
                }`}
              >
                {item.label}
              </button>
            ))}
          </div>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {/* List / Board view toggle */}
          <div
            role="group"
            aria-label="Task layout"
            className="flex items-center rounded-md bg-muted/40 p-0.5"
          >
            <button
              type="button"
              aria-label="List view"
              aria-pressed={layout === "list"}
              title="List view"
              onClick={() => switchLayout("list")}
              className={`flex size-6 items-center justify-center rounded-sm transition-colors ${
                layout === "list"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <Icon icon={LeftToRightListBulletIcon} className="size-3.5" aria-hidden="true" />
            </button>
            <button
              type="button"
              aria-label="Board view"
              aria-pressed={layout === "board"}
              title="Board view"
              onClick={() => switchLayout("board")}
              className={`flex size-6 items-center justify-center rounded-sm transition-colors ${
                layout === "board"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <Icon icon={KanbanIcon} className="size-3.5" aria-hidden="true" />
            </button>
          </div>

          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => openQuickAdd("queued")}
            className="h-7 gap-1 px-2 text-xs text-foreground hover:bg-accent/70"
          >
            <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
            <span>New task</span>
          </Button>
        </div>
      </div>

      {/* Empty canvas */}
      {showEmptyCanvas ? (
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center px-6 py-12 text-center">
          <div className="flex size-10 items-center justify-center rounded-xl border border-border/60 bg-muted/30 text-muted-foreground">
            <Icon icon={Task01Icon} className="size-5" aria-hidden="true" />
          </div>
          <h2 className="mt-4 text-sm font-medium text-foreground">No tasks yet</h2>
          <p className="mt-1 max-w-xs text-xs text-muted-foreground">
            {channelId
              ? "Queue work for teammates and agents, or promote any channel message into a task."
              : "Queue work for teammates and agents across projects and channels."}
          </p>
          <form
            onSubmit={(e) => void handleQuickAddSubmit("queued", e)}
            className="mt-5 flex w-full max-w-sm items-center gap-2 rounded-lg border border-border/60 bg-muted/20 px-3 py-1.5"
          >
            <TaskStatusIcon status="queued" className="size-3.5" />
            <input
              type="text"
              value={quickTitle}
              disabled={creating}
              onChange={(e) => setQuickTitle(e.target.value)}
              placeholder="Add a first task…"
              aria-label="New task in Queued"
              className="min-w-0 flex-1 border-0 bg-transparent text-sm text-foreground placeholder:text-muted-foreground shadow-none outline-none"
            />
            <Button
              type="submit"
              size="sm"
              disabled={!quickTitle.trim() || creating}
              className="h-7 px-2.5 text-xs"
            >
              {creating ? "Adding…" : "Add"}
            </Button>
          </form>
        </div>
      ) : showNoFilterMatches ? (
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center px-6 py-12 text-center">
          <p className="text-sm text-muted-foreground">No tasks match the current filter.</p>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => {
              setSearchQuery("");
              setFilter("all");
            }}
            className="mt-2 text-xs text-muted-foreground hover:text-foreground"
          >
            Clear filters
          </Button>
        </div>
      ) : layout === "list" ? (
        /* High-density Linear-style List View */
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
          {listGroups.map((col) => {
            const colTasks = tasksByStatus[col.status];
            const isCollapsed = Boolean(collapsed[col.status]);
            const isAdding = addingStatus === col.status;

            return (
              <section key={col.status} aria-label={col.label}>
                {/* Sticky group header */}
                <div className="group/hdr sticky top-0 z-10 flex h-9 items-center justify-between gap-2 border-b border-border/50 bg-background/95 px-4 backdrop-blur-xs">
                  <button
                    type="button"
                    onClick={() =>
                      setCollapsed((prev) => ({ ...prev, [col.status]: !prev[col.status] }))
                    }
                    className="flex min-w-0 items-center gap-2 text-left"
                  >
                    <Icon
                      icon={isCollapsed ? ArrowRight01Icon : ArrowDown01Icon}
                      className="size-3 shrink-0 text-muted-foreground/70"
                      aria-hidden="true"
                    />
                    <TaskStatusIcon status={col.status} className="size-3.5" />
                    <span className="text-xs font-medium text-foreground">{col.label}</span>
                    <span className="text-xs tabular-nums text-muted-foreground/70">
                      {colTasks.length}
                    </span>
                  </button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    aria-label={`Add task to ${col.label}`}
                    title={`Add task to ${col.label}`}
                    onClick={() => (isAdding ? cancelQuickAdd() : openQuickAdd(col.status))}
                    className="size-6 shrink-0 text-muted-foreground opacity-0 transition-opacity hover:text-foreground group-hover/hdr:opacity-100 focus-visible:opacity-100"
                  >
                    <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                  </Button>
                </div>

                {!isCollapsed && (
                  <div>
                    {isAdding && (
                      <form
                        onSubmit={(e) => void handleQuickAddSubmit(col.status, e)}
                        className="flex h-10 items-center gap-2.5 border-b border-border/50 bg-accent/20 px-4"
                      >
                        <div className="flex size-6 shrink-0 items-center justify-center">
                          <TaskStatusIcon status={col.status} className="size-3.5" />
                        </div>
                        <input
                          ref={quickInputRef}
                          autoFocus
                          type="text"
                          value={quickTitle}
                          disabled={creating}
                          onChange={(e) => setQuickTitle(e.target.value)}
                          onKeyDown={(e) => handleQuickAddKeyDown(col.status, e)}
                          placeholder={`New task in ${col.label}…`}
                          aria-label={`New task in ${col.label}`}
                          className="min-w-0 flex-1 border-0 bg-transparent text-sm text-foreground placeholder:text-muted-foreground shadow-none outline-none"
                        />
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          disabled={creating}
                          onClick={cancelQuickAdd}
                          className="h-6 px-2 text-xs text-muted-foreground"
                        >
                          Esc
                        </Button>
                        <Button
                          type="submit"
                          size="sm"
                          disabled={!quickTitle.trim() || creating}
                          className="h-6 px-2.5 text-xs"
                        >
                          {creating ? "Adding…" : "Add"}
                        </Button>
                      </form>
                    )}

                    {colTasks.map((task) => {
                      const isSelected = selectedTaskId === task.id;
                      const isDone = task.status === "done";
                      const hasBlocked = Boolean(task.blocked_by_task_id);
                      const hasThread = Boolean(task.chat_id);
                      const relTime = formatCompactRelative(task.updated_at);
                      const contextLabel = getContextLabel(task);

                      return (
                        <div
                          key={task.id}
                          onClick={() => onSelectTask(task.id)}
                          role="button"
                          tabIndex={0}
                          onKeyDown={(e) => {
                            if (e.key === "Enter" || e.key === " ") {
                              e.preventDefault();
                              onSelectTask(task.id);
                            }
                          }}
                          className={`group/row flex h-10 cursor-pointer items-center gap-2.5 border-b border-border/40 px-4 pl-9 transition-colors ${
                            isSelected ? "bg-accent/50" : "hover:bg-accent/25"
                          }`}
                        >
                          <div className="flex min-w-0 flex-1 items-baseline gap-2.5">
                            <FadeText
                              className={`min-w-0 flex-1 text-sm font-medium ${
                                isDone
                                  ? "text-muted-foreground line-through"
                                  : "text-foreground"
                              }`}
                            >
                              {task.title}
                            </FadeText>
                          </div>

                          <div className="flex shrink-0 items-center gap-2.5 text-xs text-muted-foreground">
                            {contextLabel && (
                              <FadeText className="hidden min-w-0 max-w-[20ch] text-xs text-muted-foreground/75 md:block">
                                {contextLabel}
                              </FadeText>
                            )}
                            {hasBlocked && (
                              <span
                                title="Blocked by another task"
                                className="flex items-center gap-1 text-amber-600 dark:text-amber-400"
                              >
                                <Icon icon={AlertCircleIcon} className="size-3.5" aria-hidden="true" />
                                <span className="hidden md:inline">Blocked</span>
                              </span>
                            )}
                            {hasThread && (
                              <Icon
                                icon={Message01Icon}
                                className="size-3.5 text-muted-foreground/75"
                                aria-hidden="true"
                              />
                            )}
                            {renderAssigneePicker(task)}
                            {relTime && (
                              <span className="w-8 text-right text-xs tabular-nums text-muted-foreground/65">
                                {relTime}
                              </span>
                            )}
                            <div className="opacity-0 transition-opacity group-hover/row:opacity-100 focus-within:opacity-100">
                              {renderTaskOverflowMenu(task)}
                            </div>
                          </div>
                        </div>
                      );
                    })}
                  </div>
                )}
              </section>
            );
          })}
        </div>
      ) : (
        /* Borderless Kanban Board View */
        <div
          data-scrollable
          className="min-h-0 flex-1 overflow-x-auto overflow-y-hidden overscroll-none px-4 pb-4 pt-3"
        >
          <div className="flex h-full min-w-max gap-4">
            {activeColumns.map((col) => {
              const colTasks = tasksByStatus[col.status] ?? [];
              const isDropTarget = dragOverStatus === col.status;
              const isAdding = addingStatus === col.status;

              return (
                <section
                  key={col.status}
                  aria-label={col.label}
                  onDragOver={(e) => handleColumnDragOver(e, col.status)}
                  onDragLeave={(e) => handleColumnDragLeave(e, col.status)}
                  onDrop={(e) => handleColumnDrop(e, col.status)}
                  className={`group/col flex h-full w-[272px] shrink-0 flex-col rounded-xl px-1.5 transition-colors ${
                    isDropTarget ? "bg-accent/30" : ""
                  }`}
                >
                  {/* Borderless single-line column header with inline stacked listener avatars */}
                  <div className="flex shrink-0 items-center justify-between gap-2 px-1.5 py-2">
                    <div className="flex min-w-0 items-center gap-2">
                      <TaskStatusIcon status={col.status} className="size-3.5" />
                      <FadeText className="text-xs font-medium text-foreground">
                        {col.label}
                      </FadeText>
                      <span className="shrink-0 text-xs tabular-nums text-muted-foreground/70">
                        {colTasks.length}
                      </span>
                    </div>
                    <div className="flex shrink-0 items-center gap-1">
                      {channelId ? (
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            {col.listeners.length > 0 ? (
                              <button
                                type="button"
                                aria-label={`Listening agents on ${col.label}: ${col.listeners.map((l) => l.label).join(", ")}`}
                                title={`Listening: ${col.listeners.map((l) => l.label).join(", ")}`}
                                className="flex items-center -space-x-1.5 rounded-full py-0.5 pl-0.5 pr-1 transition-opacity hover:opacity-85"
                              >
                                {col.listeners.slice(0, 3).map((l) => {
                                  const initials = (l.label || l.slug || "A")
                                    .split(/[\s_-]+/)
                                    .filter(Boolean)
                                    .slice(0, 2)
                                    .map((w) => w[0]?.toUpperCase() ?? "")
                                    .join("");
                                  return (
                                    <span
                                      key={l.id}
                                      className="inline-flex rounded-full bg-background ring-2 ring-background"
                                    >
                                      <span className="flex size-5 items-center justify-center rounded-full bg-blue-500/15 text-3xs font-medium text-blue-600 dark:bg-blue-400/20 dark:text-blue-300">
                                        {initials || "A"}
                                      </span>
                                    </span>
                                  );
                                })}
                                {col.listeners.length > 3 && (
                                  <span className="flex size-5 items-center justify-center rounded-full bg-muted text-3xs font-medium text-muted-foreground ring-2 ring-background">
                                    +{col.listeners.length - 3}
                                  </span>
                                )}
                              </button>
                            ) : (
                              <Button
                                type="button"
                                variant="ghost"
                                size="icon"
                                aria-label={`Configure ${col.label} listeners`}
                                title="Column listeners & actions"
                                className="size-6 shrink-0 text-muted-foreground opacity-0 transition-opacity hover:text-foreground group-hover/col:opacity-100 focus-visible:opacity-100"
                              >
                                <Icon icon={MoreHorizontalIcon} className="size-3.5" aria-hidden="true" />
                              </Button>
                            )}
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end" className="w-52">
                            <DropdownMenuLabel className="text-2xs font-medium text-muted-foreground">
                              Listening agents
                            </DropdownMenuLabel>
                            {profiles.length === 0 ? (
                              <DropdownMenuItem disabled>No agents available</DropdownMenuItem>
                            ) : (
                              profiles.map((p) => {
                                const active = col.listenerProfileIds.includes(p.id);
                                return (
                                  <DropdownMenuItem
                                    key={p.id}
                                    onSelect={(e) => {
                                      e.preventDefault();
                                      void handleToggleColumnListener(col, p.id);
                                    }}
                                  >
                                    <Icon
                                      icon={Robot01Icon}
                                      className="size-3.5 shrink-0 text-blue-500 dark:text-blue-400"
                                      aria-hidden="true"
                                    />
                                    <FadeText className="flex-1 text-xs">{p.label}</FadeText>
                                    {active && (
                                      <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />
                                    )}
                                  </DropdownMenuItem>
                                );
                              })
                            )}
                            {col.status !== "queued" && col.status !== "done" && (
                              <>
                                <DropdownMenuSeparator />
                                <DropdownMenuItem
                                  className="text-destructive focus:text-destructive"
                                  onSelect={() => void handleDeleteColumn(col.status)}
                                >
                                  <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                                  Remove status
                                </DropdownMenuItem>
                              </>
                            )}
                          </DropdownMenuContent>
                        </DropdownMenu>
                      ) : null}
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon"
                        aria-label={`Add task to ${col.label}`}
                        title={`Add task to ${col.label}`}
                        onClick={() => (isAdding ? cancelQuickAdd() : openQuickAdd(col.status))}
                        className="size-6 shrink-0 text-muted-foreground opacity-0 transition-opacity hover:text-foreground group-hover/col:opacity-100 focus-visible:opacity-100"
                      >
                        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                      </Button>
                    </div>
                  </div>

                  {/* Cards */}
                  <div
                    data-scrollable
                    className="min-h-0 flex-1 space-y-2 overflow-y-auto overscroll-none pb-3"
                  >
                    {isAdding && (
                      <form
                        onSubmit={(e) => void handleQuickAddSubmit(col.status, e)}
                        className="rounded-lg border border-border/70 bg-background p-3 shadow-xs"
                      >
                        <input
                          ref={quickInputRef}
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
                        <div className="mt-2.5 flex items-center justify-end gap-1.5">
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            disabled={creating}
                            onClick={cancelQuickAdd}
                            className="h-6 px-2 text-xs text-muted-foreground"
                          >
                            Cancel
                          </Button>
                          <Button
                            type="submit"
                            size="sm"
                            disabled={!quickTitle.trim() || creating}
                            className="h-6 px-2.5 text-xs"
                          >
                            {creating ? "Adding…" : "Add"}
                          </Button>
                        </div>
                      </form>
                    )}

                    {colTasks.map((task) => {
                      const isSelected = selectedTaskId === task.id;
                      const isDragging = draggingTaskId === task.id;
                      const isDone = task.status === "done";
                      const hasBlocked = Boolean(task.blocked_by_task_id);
                      const hasThread = Boolean(task.chat_id);
                      const relTime = formatCompactRelative(task.updated_at);
                      const contextLabel = getContextLabel(task);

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
                          className={`group/card relative cursor-pointer rounded-lg border px-3 py-2.5 text-left transition-colors ${
                            isSelected
                              ? "border-foreground/30 bg-accent/40"
                              : "border-border/50 bg-card/60 hover:border-border/90 hover:bg-card"
                          } ${isDragging ? "opacity-45" : ""}`}
                        >
                          <div className="flex items-start justify-between gap-2">
                            <p
                              className={`line-clamp-2 min-w-0 flex-1 text-sm font-medium leading-snug ${
                                isDone
                                  ? "text-muted-foreground line-through"
                                  : "text-foreground"
                              }`}
                            >
                              {task.title}
                            </p>
                            <div className="shrink-0 opacity-0 transition-opacity group-hover/card:opacity-100 focus-within:opacity-100">
                              {renderTaskOverflowMenu(task)}
                            </div>
                          </div>

                          {task.description.trim() && (
                            <p className="mt-1 line-clamp-1 text-xs text-muted-foreground/75">
                              {task.description.trim().replace(/\s+/g, " ")}
                            </p>
                          )}

                          {contextLabel && (
                            <FadeText className="mt-1.5 text-xs text-muted-foreground/75">
                              {contextLabel}
                            </FadeText>
                          )}

                          <div className="mt-2.5 flex items-center justify-between gap-2 text-xs text-muted-foreground">
                            <div className="flex min-w-0 items-center gap-2">
                              {hasBlocked && (
                                <span
                                  title="Blocked by another task"
                                  className="flex items-center gap-1 text-amber-600 dark:text-amber-400"
                                >
                                  <Icon icon={AlertCircleIcon} className="size-3.5" aria-hidden="true" />
                                  <span>Blocked</span>
                                </span>
                              )}
                              {hasThread && (
                                <Icon
                                  icon={Message01Icon}
                                  className="size-3.5 text-muted-foreground/75"
                                  aria-hidden="true"
                                />
                              )}
                              {relTime && (
                                <span className="tabular-nums text-muted-foreground/65">
                                  {relTime}
                                </span>
                              )}
                            </div>
                            {renderAssigneePicker(task)}
                          </div>
                        </div>
                      );
                    })}

                    {!isAdding && (
                      <button
                        type="button"
                        onClick={() => openQuickAdd(col.status)}
                        className="flex w-full items-center gap-1.5 rounded-lg px-2 py-1.5 text-xs text-muted-foreground/70 opacity-0 transition-opacity hover:bg-accent/40 hover:text-foreground group-hover/col:opacity-100 focus-visible:opacity-100"
                      >
                        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                        <span>Add task</span>
                      </button>
                    )}
                  </div>
                </section>
              );
            })}

            {channelId && (
              <div className="w-[240px] shrink-0 px-1.5 pt-2">
                {addingColumn ? (
                  <form
                    onSubmit={(e) => void handleAddColumnSubmit(e)}
                    className="rounded-lg border border-border/70 bg-background p-3 shadow-xs"
                  >
                    <input
                      autoFocus
                      type="text"
                      value={newColumnLabel}
                      disabled={savingColumn}
                      onChange={(e) => setNewColumnLabel(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Escape") {
                          setAddingColumn(false);
                          setNewColumnLabel("");
                        }
                      }}
                      placeholder="Status name (e.g. Needs Testing)…"
                      aria-label="New status name"
                      className="w-full border-0 bg-transparent text-sm text-foreground placeholder:text-muted-foreground shadow-none outline-none"
                    />
                    <div className="mt-2.5 flex items-center justify-end gap-1.5">
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={savingColumn}
                        onClick={() => {
                          setAddingColumn(false);
                          setNewColumnLabel("");
                        }}
                        className="h-6 px-2 text-xs text-muted-foreground"
                      >
                        Cancel
                      </Button>
                      <Button
                        type="submit"
                        size="sm"
                        disabled={!newColumnLabel.trim() || savingColumn}
                        className="h-6 px-2.5 text-xs"
                      >
                        {savingColumn ? "Adding…" : "Add"}
                      </Button>
                    </div>
                  </form>
                ) : (
                  <button
                    type="button"
                    onClick={() => setAddingColumn(true)}
                    className="flex items-center gap-1.5 rounded-lg px-2 py-1.5 text-xs text-muted-foreground hover:bg-accent/40 hover:text-foreground"
                  >
                    <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                    <span>Add status</span>
                  </button>
                )}
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
