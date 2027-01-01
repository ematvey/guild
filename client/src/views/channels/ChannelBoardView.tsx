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
  Settings01Icon,
  Task01Icon,
  Tick02Icon,
  UserAdd01Icon,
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
import { toast } from "sonner";
import { createBoardTask, listBoardStatusesByBoard, upsertBoardStatusByBoard, type Board } from "../../lib/api/boards";
import {
  createTask,
  deleteTask,
  listBoardStatuses,
  updateTask,
  upsertBoardStatus,
  type BoardStatus,
  type ChannelTask,
  type ChannelTaskAssigneeType,
  type ChannelTaskStatus,
} from "../../lib/api/channel-tasks";
import { listSwarms, type AgentSwarm } from "../../lib/api/swarms";
import {
  setSyncedBoardStatuses,
  setSyncedSwarms,
  useSyncedBoardStatuses,
  useSyncedSwarms,
  useTaskDetailReconnectEpoch,
} from "../../lib/workspace-sync-store";
import { registerSessionReset } from "../../lib/session-reset";
import { chatStatusStore, projectsStore } from "../thread/chat-stores";
import { isImeEnter } from "../thread/route";
import { useWorkProfiles } from "../thread/work-profiles-store";
import { useChannelList } from "./channels-store";
import { removeChannelTask, upsertChannelTask } from "./channel-tasks-store";
import { BoardSettingsPage } from "./BoardSettingsPage";
import { ColumnWorkflowDialog, type BoardStatusWithWorkflow } from "./ColumnWorkflowDialog";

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

export function formatTaskIdentifier(task: Pick<ChannelTask, "task_key" | "task_number">): string {
  if (task.task_key?.trim()) return task.task_key.trim();
  if (task.task_number && task.task_number > 0) return `#${task.task_number}`;
  return "";
}

export function TaskStatusIcon({ status, className = "size-3.5" }: { status: ChannelTaskStatus; className?: string }) {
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

let boardStatusesCacheEpoch = 0;
let lastBoardStatusesReconnectEpoch = 0;
const boardStatusesCache = new Map<string, BoardStatus[]>();
registerSessionReset(() => {
  boardStatusesCacheEpoch += 1;
  lastBoardStatusesReconnectEpoch = 0;
  boardStatusesCache.clear();
});

export function ChannelBoardView({
  channelId = null,
  projectId = null,
  boardId = null,
  board = null,
  boardsById,
  onBoardUpdated,
  onBoardDeleted,
  tasks,
  loaded,
  members = [],
  selectedTaskId = null,
  onSelectTask,
  layout: layoutProp,
  onLayoutChange,
  filter: filterProp,
  onFilterChange,
  settingsOpen,
  settingsColumnSlug,
  onOpenSettings,
  onCloseSettings,
  onSelectSettingsColumn,
}: {
  channelId?: string | null;
  projectId?: string | null;
  boardId?: string | null;
  board?: Board | null;
  boardsById?: Record<string, Board>;
  onBoardUpdated?: (updated: Board) => void;
  onBoardDeleted?: (deletedId: string) => void;
  tasks: ChannelTask[];
  loaded: boolean;
  members?: TaskAssigneePerson[];
  selectedTaskId?: string | null;
  onSelectTask: (taskId: string) => void;
  layout?: LayoutMode;
  onLayoutChange?: (next: LayoutMode) => void;
  filter?: QuickFilter;
  onFilterChange?: (next: QuickFilter) => void;
  settingsOpen?: boolean;
  settingsColumnSlug?: string | null;
  onOpenSettings?: (columnSlug?: string | null) => void;
  onCloseSettings?: () => void;
  onSelectSettingsColumn?: (columnSlug: string | null) => void;
}) {
  const { profiles } = useWorkProfiles();
  const chatStatus = chatStatusStore.use();
  const activeWorkingChatIds = useMemo(() => {
    const set = new Set<string>();
    for (const [chatId, status] of Object.entries(chatStatus)) {
      if (status?.generating || status?.working) set.add(chatId);
    }
    return set;
  }, [chatStatus]);
  const channels = useChannelList();
  const projects = projectsStore.use();
  const isGlobalMode = !channelId && !projectId && !boardId;
  const hasBoardConfig = Boolean(boardId || channelId);
  const statusCacheKey = boardId ? `board:${boardId}` : channelId ? `channel:${channelId}` : null;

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
      const taskBoardId = (task as ChannelTask & { board_id?: string | null }).board_id;
      if (taskBoardId && boardsById?.[taskBoardId]) {
        const b = boardsById[taskBoardId];
        parts.push(b.board_key ? `${b.board_key} ${b.name}` : b.name);
      }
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
    [isGlobalMode, boardsById, channelNamesById, projectNamesById],
  );

  const [localLayout, setLocalLayout] = useState<LayoutMode>(() => {
    try {
      const saved = localStorage.getItem(LAYOUT_STORAGE_KEY);
      if (saved === "board" || saved === "list") return saved;
    } catch {
      /* ignore storage errors */
    }
    return "list";
  });
  const layout: LayoutMode = layoutProp ?? localLayout;
  const [localFilter, setLocalFilter] = useState<QuickFilter>("all");
  const filter: QuickFilter = filterProp ?? localFilter;
  const setFilter = useCallback(
    (next: QuickFilter) => {
      if (onFilterChange) onFilterChange(next);
      else setLocalFilter(next);
    },
    [onFilterChange],
  );
  const [searchQuery, setSearchQuery] = useState("");
  const [collapsed, setCollapsed] = useState<Partial<Record<ChannelTaskStatus, boolean>>>({});

  const [addingStatus, setAddingStatus] = useState<ChannelTaskStatus | null>(null);
  const [quickAssignee, setQuickAssignee] = useState<{
    assignee_type: "profile" | "swarm";
    assignee_id: string;
  } | null>(null);
  const [quickTitle, setQuickTitle] = useState("");
  const [creating, setCreating] = useState(false);

  const [draggingTaskId, setDraggingTaskId] = useState<string | null>(null);
  const [dragOverStatus, setDragOverStatus] = useState<ChannelTaskStatus | null>(null);

  const [boardStatuses, setBoardStatuses] = useState<BoardStatus[]>(() =>
    statusCacheKey ? (boardStatusesCache.get(statusCacheKey) ?? []) : [],
  );
  const [swarms, setSwarms] = useState<AgentSwarm[]>([]);
  const [addingColumn, setAddingColumn] = useState(false);
  const [newColumnLabel, setNewColumnLabel] = useState("");
  const [savingColumn, setSavingColumn] = useState(false);
  const [workflowDialogColumnSlug, setWorkflowDialogColumnSlug] = useState<string | null>(null);
  const [localShowBoardSettings, setLocalShowBoardSettings] = useState(false);
  const [localBoardSettingsInitialSlug, setLocalBoardSettingsInitialSlug] = useState<string | null>(null);
  const showBoardSettings = settingsOpen !== undefined ? settingsOpen : localShowBoardSettings;
  const boardSettingsInitialSlug =
    settingsColumnSlug !== undefined ? settingsColumnSlug : localBoardSettingsInitialSlug;

  const quickInputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    setLocalShowBoardSettings(false);
    setWorkflowDialogColumnSlug(null);
    setLocalBoardSettingsInitialSlug(null);
  }, [boardId, channelId]);

  const syncedSwarms = useSyncedSwarms();
  const syncedBoardStatuses = useSyncedBoardStatuses(statusCacheKey);
  const workspaceReconnectEpoch = useTaskDetailReconnectEpoch();

  if (workspaceReconnectEpoch !== lastBoardStatusesReconnectEpoch) {
    lastBoardStatusesReconnectEpoch = workspaceReconnectEpoch;
    boardStatusesCacheEpoch += 1;
    boardStatusesCache.clear();
  }

  useEffect(() => {
    if (syncedBoardStatuses !== null && statusCacheKey) {
      boardStatusesCache.set(statusCacheKey, syncedBoardStatuses);
      setBoardStatuses(syncedBoardStatuses);
    }
  }, [syncedBoardStatuses, statusCacheKey]);

  useEffect(() => {
    if (syncedSwarms !== null) {
      setSwarms(syncedSwarms);
      return;
    }
    let cancelled = false;
    void listSwarms()
      .then((rows) => {
        if (!cancelled) setSyncedSwarms(Array.isArray(rows) ? rows : []);
      })
      .catch(() => {
        if (!cancelled) setSwarms([]);
      });
    return () => {
      cancelled = true;
    };
  }, [syncedSwarms]);

  // Seed board column definitions once per scope (initial paint); live updates
  // arrive over WebSocket via `workspace_sync(board_statuses)`.
  const prevStatusCacheKeyRef = useRef<string | null>(statusCacheKey);
  useEffect(() => {
    const keyChanged = prevStatusCacheKeyRef.current !== statusCacheKey;
    prevStatusCacheKeyRef.current = statusCacheKey;
    if (!statusCacheKey) {
      setBoardStatuses([]);
      return;
    }
    if (syncedBoardStatuses !== null) {
      boardStatusesCache.set(statusCacheKey, syncedBoardStatuses);
      setBoardStatuses(syncedBoardStatuses);
      return;
    }
    if (keyChanged) {
      const cached = boardStatusesCache.get(statusCacheKey);
      if (cached) {
        setBoardStatuses(cached);
      } else {
        setBoardStatuses([]);
      }
    }
    let cancelled = false;
    const fetchEpoch = boardStatusesCacheEpoch;
    const fetcher = boardId
      ? listBoardStatusesByBoard(boardId)
      : channelId
        ? listBoardStatuses(channelId)
        : Promise.resolve([]);
    void fetcher
      .then((list) => {
        if (cancelled || fetchEpoch !== boardStatusesCacheEpoch) return;
        boardStatusesCache.set(statusCacheKey, list);
        setSyncedBoardStatuses(statusCacheKey, list);
        setBoardStatuses(list);
      })
      .catch(() => {
        /* fallback to default columns */
      });
    return () => {
      cancelled = true;
    };
  }, [boardId, channelId, statusCacheKey, syncedBoardStatuses]);

  const activeColumns = useMemo(() => {
    if (boardStatuses.length > 0) {
      return boardStatuses.map((bs) => {
        const wf = bs as BoardStatusWithWorkflow;
        const base = getTaskStatusMeta(bs.slug);
        return {
          ...base,
          status: bs.slug,
          label: bs.label || base.label,
          color: bs.color || "muted",
          position: bs.position,
          description: wf.description ?? "",
          workflowRules: wf.workflow_rules ?? [],
          listenerProfileIds: bs.listener_profile_ids ?? [],
          listeners: bs.listeners ?? [],
          raw: wf,
        };
      });
    }
    const baseCols = CHANNEL_TASK_COLUMNS.map((c, idx) => {
      const raw: BoardStatusWithWorkflow = {
        slug: c.status,
        label: c.label,
        color: "muted",
        position: (idx + 1) * 1000,
        listener_profile_ids: [],
        listeners: [],
        description: "",
        workflow_rules: [],
      };
      return {
        ...c,
        color: "muted",
        position: raw.position,
        description: "",
        workflowRules: raw.workflow_rules ?? [],
        listenerProfileIds: [] as string[],
        listeners: [] as { id: string; slug: string; label: string }[],
        raw,
      };
    });
    const knownSlugs = new Set(baseCols.map((c) => c.status));
    for (const t of tasks) {
      if (t.status && !knownSlugs.has(t.status)) {
        knownSlugs.add(t.status);
        const meta = getTaskStatusMeta(t.status);
        const raw: BoardStatusWithWorkflow = {
          slug: t.status,
          label: meta.label,
          color: "muted",
          position: (baseCols.length + 1) * 1000,
          listener_profile_ids: [],
          listeners: [],
          description: "",
          workflow_rules: [],
        };
        baseCols.push({
          ...meta,
          status: t.status,
          color: "muted",
          position: raw.position,
          description: "",
          workflowRules: [],
          listenerProfileIds: [],
          listeners: [],
          raw,
        });
      }
    }
    return baseCols;
  }, [boardStatuses, tasks]);

  const workflowDialogColumn: BoardStatusWithWorkflow | null = useMemo(() => {
    if (!workflowDialogColumnSlug) return null;
    const found = activeColumns.find((c) => c.status === workflowDialogColumnSlug);
    return found?.raw ?? null;
  }, [activeColumns, workflowDialogColumnSlug]);

  const allColumnOptions = useMemo(
    () => activeColumns.map((c) => ({ slug: c.status, label: c.label })),
    [activeColumns],
  );

  const handleOpenBoardSettings = useCallback(
    (columnSlug?: string) => {
      if (onOpenSettings) {
        onOpenSettings(columnSlug ?? null);
      } else {
        setLocalBoardSettingsInitialSlug(columnSlug ?? null);
        setLocalShowBoardSettings(true);
      }
    },
    [onOpenSettings],
  );

  const applyBoardStatusesUpdate = useCallback(
    (capturedCacheKey: string | null, capturedEpoch: number, updated: BoardStatus[]) => {
      if (capturedEpoch !== boardStatusesCacheEpoch) return;
      if (capturedCacheKey) {
        boardStatusesCache.set(capturedCacheKey, updated);
      }
      if (prevStatusCacheKeyRef.current === capturedCacheKey) {
        setBoardStatuses(updated);
      }
    },
    [],
  );

  const handleAddColumnSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!hasBoardConfig || savingColumn) return;
    const label = newColumnLabel.trim();
    if (!label) return;
    const saveBoardId = boardId;
    const saveChannelId = channelId;
    const saveCacheKey = statusCacheKey;
    const saveEpoch = boardStatusesCacheEpoch;
    setSavingColumn(true);
    try {
      const maxPos = activeColumns.reduce((acc, c) => Math.max(acc, c.position), 0);
      const payload = {
        label,
        color: "blue",
        position: maxPos + 500,
        listener_profile_ids: [],
      };
      let updated: BoardStatus[];
      if (saveBoardId) {
        const slug =
          label
            .toLowerCase()
            .replace(/[^a-z0-9]+/g, "_")
            .replace(/^_+|_+$/g, "")
            .slice(0, 48) || `col_${Date.now()}`;
        await upsertBoardStatusByBoard(saveBoardId, slug, { ...payload, slug });
        updated = await listBoardStatusesByBoard(saveBoardId);
      } else {
        updated = await upsertBoardStatus(saveChannelId!, payload);
      }
      if (saveCacheKey && saveEpoch === boardStatusesCacheEpoch) {
        boardStatusesCache.set(saveCacheKey, updated);
      }
      if (prevStatusCacheKeyRef.current === saveCacheKey && saveEpoch === boardStatusesCacheEpoch) {
        setBoardStatuses(updated);
        setNewColumnLabel("");
        setAddingColumn(false);
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not add status.");
    } finally {
      setSavingColumn(false);
    }
  };

  const switchLayout = (next: LayoutMode) => {
    setLocalLayout(next);
    onLayoutChange?.(next);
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
    setQuickAssignee(null);
    requestAnimationFrame(() => quickInputRef.current?.focus());
  }, []);

  const cancelQuickAdd = useCallback(() => {
    setAddingStatus(null);
    setQuickTitle("");
    setQuickAssignee(null);
  }, []);

  // Keyboard shortcut: `c` opens inline quick-add in Queued.
  useEffect(() => {
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey) return;
      if (isEditableElement(event.target)) return;
      if (
        showBoardSettings ||
        workflowDialogColumnSlug !== null ||
        selectedTaskId ||
        document.querySelector('[role="dialog"], [role="alertdialog"]')
      ) {
        return;
      }
      if (event.key === "c" || event.key === "C") {
        event.preventDefault();
        openQuickAdd("queued");
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [openQuickAdd, showBoardSettings, workflowDialogColumnSlug, selectedTaskId]);

  const filteredTasks = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    return tasks.filter((task) => {
      if (filter === "active" && task.status === "done") return false;
      if (filter === "needs_review" && task.status !== "needs_review") return false;
      if (filter === "agents" && task.assignee_type !== "profile" && task.assignee_type !== "swarm") {
        return false;
      }
      if (filter === "unassigned" && task.assignee_id !== null) return false;
      if (q) {
        const ctx = getContextLabel(task) ?? "";
        const taskIdent = formatTaskIdentifier(task);
        const hay =
          `${taskIdent} ${task.title} ${task.description} ${task.assignee_label} ${task.swarm_instance_slug ?? ""} ${ctx}`.toLowerCase();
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

  const assignees = [
    ...profiles.map((p) => ({ type: "profile" as const, id: p.id, label: p.label })),
    ...swarms.map((s) => ({ type: "swarm" as const, id: s.id, label: s.label })),
  ];
  const selectedAssignee = assignees.find(
    (a) => a.type === quickAssignee?.assignee_type && a.id === quickAssignee.assignee_id,
  );
  const chooseAssignee = assignees.length > 0 && (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          aria-label="Assign new task"
          title={selectedAssignee?.label ?? "Unassigned"}
          disabled={creating}
          className="h-7 min-w-0 max-w-28 gap-1 px-1.5 text-xs"
        >
          {selectedAssignee && (
            <Icon
              icon={selectedAssignee.type === "profile" ? Robot01Icon : UserGroupIcon}
              className="size-3.5 shrink-0"
              aria-hidden="true"
            />
          )}
          <FadeText className="min-w-0">{selectedAssignee?.label ?? "Unassigned"}</FadeText>
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="max-h-64 w-64 overflow-y-auto">
        <DropdownMenuItem onSelect={() => setQuickAssignee(null)}>Unassigned</DropdownMenuItem>
        {assignees.map((a) => (
          <DropdownMenuItem
            key={`${a.type}:${a.id}`}
            onSelect={() => setQuickAssignee({ assignee_type: a.type, assignee_id: a.id })}
          >
            <Icon
              icon={a.type === "profile" ? Robot01Icon : UserGroupIcon}
              className="size-3.5 shrink-0"
              aria-hidden="true"
            />
            <FadeText className="min-w-0 flex-1" title={a.label}>
              {a.label}
            </FadeText>
            <span className="text-xs text-muted-foreground">{a.type === "profile" ? "Agent" : "Swarm"}</span>
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
  const handleQuickAddSubmit = async (status: ChannelTaskStatus, event?: FormEvent) => {
    event?.preventDefault();
    const trimmed = quickTitle.trim();
    if (!trimmed || creating) return;
    setCreating(true);
    try {
      const created = boardId
        ? await createBoardTask(boardId, { title: trimmed, status, ...quickAssignee })
        : await createTask({
            ...quickAssignee,
            title: trimmed,
            status,
            ...(channelId ? { channel_id: channelId } : {}),
            ...(projectId ? { project_id: projectId } : {}),
          });
      upsertChannelTask(created);
      if (boardId) {
        window.dispatchEvent(new Event("guild:boards-changed"));
      }
      setQuickTitle("");
      setQuickAssignee(null);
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

  const handleMoveStatus = useCallback(async (task: ChannelTask, nextStatus: ChannelTaskStatus) => {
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
  }, []);

  const handleAssign = useCallback(
    async (
      task: ChannelTask,
      assignee_type: ChannelTaskAssigneeType,
      assignee_id: string | null,
      assignee_label: string,
    ) => {
      if (task.assignee_type === assignee_type && task.assignee_id === assignee_id) return;
      const previous = task;
      upsertChannelTask({
        ...task,
        assignee_type,
        assignee_id,
        assignee_label,
        swarm_instance_slug: assignee_type === "swarm" ? task.swarm_instance_slug : undefined,
      });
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

  const handleDeleteTask = useCallback(async (task: ChannelTask) => {
    try {
      await deleteTask(task.id);
      removeChannelTask(task.id);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete task.");
    }
  }, []);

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

  const renderSwarmStatus = (task: ChannelTask) => {
    const total = task.swarm_total ?? 0;
    const working = task.swarm_working ?? 0;
    const paused = task.swarm_paused ?? 0;
    const failed = task.swarm_failed ?? 0;
    const chatWorking = Boolean(task.chat_id && activeWorkingChatIds.has(task.chat_id));
    const hasAssignedOrChat = Boolean(task.assignee_id || task.chat_id);
    if (total === 0 && !chatWorking && !hasAssignedOrChat) return null;

    let dotClass = "bg-muted-foreground/45";
    let label = total > 1 ? `${total} idle` : "Idle";
    let textClass = "text-muted-foreground/75";
    if (working > 0 || chatWorking) {
      dotClass = "animate-pulse bg-blue-500";
      label = working > 1 ? `${working} working` : "Working";
      textClass = "text-blue-600 dark:text-blue-400";
    } else if (failed > 0) {
      dotClass = "bg-destructive";
      label = failed > 1 ? `${failed} failed` : "Failed";
      textClass = "text-destructive";
    } else if (paused > 0) {
      dotClass = "bg-amber-500";
      label = paused > 1 ? `${paused} paused` : "Paused";
      textClass = "text-amber-600 dark:text-amber-400";
    }

    const tooltip =
      total > 0
        ? `Swarm: ${total} member${total === 1 ? "" : "s"} (${working} working, ${paused} paused, ${failed} failed)`
        : chatWorking
          ? "Agent is working"
          : "Agent is idle";

    return (
      <span title={tooltip} className={`inline-flex shrink-0 items-center gap-1 text-xs font-medium ${textClass}`}>
        <span className={`size-1.5 rounded-full ${dotClass}`} />
        <span>{label}</span>
      </span>
    );
  };

  const renderAssigneePicker = (
    task: ChannelTask,
    opts?: { compact?: boolean; inlineStatus?: boolean; fullWidth?: boolean },
  ) => {
    const compact = opts?.compact ?? false;
    const inlineStatus = opts?.inlineStatus ?? false;
    const fullWidth = opts?.fullWidth ?? false;
    const isSwarmAssignee = task.assignee_type === "swarm";
    const displayLabel = isSwarmAssignee ? task.swarm_instance_slug || task.assignee_label : task.assignee_label;
    const hasAssignee = Boolean(task.assignee_id && displayLabel);
    const working = task.swarm_working ?? 0;
    const paused = task.swarm_paused ?? 0;
    const failed = task.swarm_failed ?? 0;
    const chatWorking = Boolean(task.chat_id && activeWorkingChatIds.has(task.chat_id));
    const isSwarmRunning = working > 0 || (isSwarmAssignee && chatWorking);
    const isWorking = isSwarmRunning || chatWorking;

    const inlineStatusIndicator = inlineStatus ? (
      isWorking ? (
        <span
          title={working > 1 ? `${working} working` : "Working"}
          className="inline-flex shrink-0 items-center gap-1"
        >
          <Spinner className="size-3 shrink-0 text-blue-500" />
          {working > 1 && (
            <span className="tabular-nums text-xs font-medium text-blue-600 dark:text-blue-400">{working}</span>
          )}
        </span>
      ) : failed > 0 ? (
        <span
          title={failed > 1 ? `${failed} failed` : "Failed"}
          className="size-1.5 shrink-0 rounded-full bg-destructive"
        />
      ) : paused > 0 ? (
        <span
          title={paused > 1 ? `${paused} paused` : "Paused"}
          className="size-1.5 shrink-0 rounded-full bg-amber-500"
        />
      ) : null
    ) : null;

    const triggerContent = hasAssignee ? (
      <>
        {isSwarmAssignee ? (
          <span className="relative flex shrink-0 items-center justify-center">
            <Icon
              icon={UserGroupIcon}
              className="size-3.5 shrink-0 text-violet-600 dark:text-violet-400"
              aria-hidden="true"
            />
            {!inlineStatus && isSwarmRunning && (
              <span
                title="Swarm is working"
                className="absolute -right-0.5 -top-0.5 size-1.5 animate-pulse rounded-full bg-blue-500 ring-1 ring-background"
              />
            )}
          </span>
        ) : task.assignee_type === "profile" ? (
          <span className="relative flex shrink-0 items-center justify-center">
            <Icon
              icon={Robot01Icon}
              className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
              aria-hidden="true"
            />
            {!inlineStatus && isWorking && (
              <span
                title="Agent is working"
                className="absolute -right-0.5 -top-0.5 size-1.5 animate-pulse rounded-full bg-blue-500 ring-1 ring-background"
              />
            )}
          </span>
        ) : (
          <Avatar name={task.assignee_label} className="size-4 shrink-0 rounded-full text-3xs" />
        )}
        {!compact && (
          <FadeText className={fullWidth ? "min-w-0" : "hidden min-w-0 max-w-[18ch] sm:block"}>{displayLabel}</FadeText>
        )}
        {inlineStatusIndicator}
      </>
    ) : (
      <>
        <Icon icon={UserAdd01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
        {inlineStatusIndicator}
      </>
    );

    if (isSwarmRunning) {
      return (
        <button
          type="button"
          disabled
          onClick={(e) => e.stopPropagation()}
          aria-label={hasAssignee ? `Assigned to ${displayLabel}` : `Assign ${task.title}`}
          title="Cannot reassign while swarm is running"
          className="flex min-w-0 max-w-full cursor-not-allowed items-center gap-1.5 overflow-hidden rounded-md px-1.5 py-0.5 text-xs text-muted-foreground"
        >
          {triggerContent}
        </button>
      );
    }

    return (
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <button
            type="button"
            onClick={(e) => e.stopPropagation()}
            aria-label={hasAssignee ? `Assigned to ${displayLabel}` : `Assign ${task.title}`}
            title={hasAssignee ? displayLabel : "Assign"}
            className={`flex min-w-0 max-w-full items-center gap-1.5 overflow-hidden rounded-md px-1.5 py-0.5 text-xs transition-colors hover:bg-accent/70 ${
              hasAssignee
                ? "text-muted-foreground hover:text-foreground"
                : "text-muted-foreground/50 opacity-0 group-hover/row:opacity-100 group-hover/card:opacity-100 focus-visible:opacity-100 pointer-coarse:opacity-100 hover:text-foreground"
            }`}
          >
            {triggerContent}
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="max-h-72 w-60 overflow-y-auto" onClick={(e) => e.stopPropagation()}>
          <DropdownMenuItem onSelect={() => void handleAssign(task, null, null, "")}>
            <span className="flex-1 text-muted-foreground">Unassigned</span>
            {!hasAssignee && <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />}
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
                      if (!selected) void handleAssign(task, "swarm", s.id, s.label);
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
                  <DropdownMenuItem key={p.id} onSelect={() => void handleAssign(task, "profile", p.id, p.label)}>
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
                  <DropdownMenuItem key={m.id} onSelect={() => void handleAssign(task, "member", m.id, label)}>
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

  const callbackCacheKey = statusCacheKey;
  const callbackEpoch = boardStatusesCacheEpoch;

  if (showBoardSettings && hasBoardConfig) {
    return (
      <BoardSettingsPage
        key={boardId ?? channelId ?? "settings"}
        boardId={boardId ?? undefined}
        board={board ?? undefined}
        channelId={channelId ?? undefined}
        channelName={channelId ? channelNamesById.get(channelId) : undefined}
        boardStatuses={boardStatuses as BoardStatusWithWorkflow[]}
        initialColumnSlug={boardSettingsInitialSlug}
        selectedColumnSlug={settingsColumnSlug}
        onSelectColumnSlug={onSelectSettingsColumn}
        profiles={profiles}
        onBack={() => {
          if (onCloseSettings) onCloseSettings();
          else setLocalShowBoardSettings(false);
        }}
        onStatusesChanged={(updated) => {
          applyBoardStatusesUpdate(callbackCacheKey, callbackEpoch, updated);
        }}
        onBoardUpdated={onBoardUpdated}
        onBoardDeleted={onBoardDeleted}
      />
    );
  }

  if (!loaded && tasks.length === 0) {
    return (
      <div className="flex min-h-0 flex-1 items-center justify-center text-muted-foreground">
        <Spinner className="size-5" />
      </div>
    );
  }

  const listGroups = activeColumns.filter((col) => tasksByStatus[col.status].length > 0 || addingStatus === col.status);
  const showEmptyCanvas = tasks.length === 0 && addingStatus === null;
  const showNoFilterMatches = tasks.length > 0 && filteredTasks.length === 0 && addingStatus === null;

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
      {/* Compact Linear-style sub-toolbar (wraps filter tabs below on < sm) */}
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-x-3 gap-y-1.5 border-b border-border/50 px-4 py-1.5 sm:h-10 sm:flex-nowrap sm:py-0">
        {/* Inline search */}
        <div className="flex min-w-[110px] max-w-[200px] flex-1 items-center gap-1.5 sm:w-[180px] sm:flex-initial">
          <Icon icon={Search01Icon} className="size-3.5 shrink-0 text-muted-foreground/70" aria-hidden="true" />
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

        {/* Quiet text filter tabs (accessible on mobile as wrapped horizontal strip) */}
        <div
          role="tablist"
          aria-label="Filter tasks by scope"
          data-scrollable
          className="order-last flex w-full min-w-0 items-center gap-1 overflow-x-auto sm:order-none sm:w-auto sm:flex-1"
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

        <div className="flex shrink-0 items-center gap-2">
          {/* List / Board view toggle */}
          <div role="group" aria-label="Task layout" className="flex items-center rounded-md bg-muted/40 p-0.5">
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

          {hasBoardConfig && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => handleOpenBoardSettings()}
              title="Board settings"
              aria-label="Board settings"
              className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:bg-accent/70 hover:text-foreground"
            >
              <Icon icon={Settings01Icon} className="size-3.5" aria-hidden="true" />
              <span className="hidden sm:inline">Board settings</span>
            </Button>
          )}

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
            {boardId
              ? "Queue work for teammates, agents, and swarms on this board."
              : channelId
                ? "Queue work for teammates and agents, or promote any channel message into a task."
                : "Queue work for teammates and agents across boards and projects."}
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
            {chooseAssignee}
            <Button type="submit" size="sm" disabled={!quickTitle.trim() || creating} className="h-7 px-2.5 text-xs">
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
                    onClick={() => setCollapsed((prev) => ({ ...prev, [col.status]: !prev[col.status] }))}
                    className="flex min-w-0 items-center gap-2 text-left"
                  >
                    <Icon
                      icon={isCollapsed ? ArrowRight01Icon : ArrowDown01Icon}
                      className="size-3 shrink-0 text-muted-foreground/70"
                      aria-hidden="true"
                    />
                    <TaskStatusIcon status={col.status} className="size-3.5" />
                    <span className="text-xs font-medium text-foreground">{col.label}</span>
                    <span className="text-xs tabular-nums text-muted-foreground/70">{colTasks.length}</span>
                  </button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    aria-label={`Add task to ${col.label}`}
                    title={`Add task to ${col.label}`}
                    onClick={() => (isAdding ? cancelQuickAdd() : openQuickAdd(col.status))}
                    className="size-6 shrink-0 text-muted-foreground opacity-0 transition-opacity hover:text-foreground group-hover/hdr:opacity-100 focus-visible:opacity-100 pointer-coarse:opacity-100"
                  >
                    <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                  </Button>
                </div>

                {!isCollapsed && (
                  <div>
                    {isAdding && (
                      <form
                        onSubmit={(e) => void handleQuickAddSubmit(col.status, e)}
                        className="flex flex-wrap items-center justify-end gap-2 border-b border-border/50 bg-accent/20 px-4 py-1.5"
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
                          className="min-w-0 flex-[1_1_10rem] border-0 bg-transparent text-sm text-foreground placeholder:text-muted-foreground shadow-none outline-none"
                        />
                        <div className="flex min-w-0 items-center gap-2">
                          {chooseAssignee}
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
                        </div>
                      </form>
                    )}

                    {colTasks.map((task) => {
                      const isSelected = selectedTaskId === task.id;
                      const isDone = task.status === "done";
                      const hasBlocked = Boolean(task.blocked_by_task_id);
                      const hasThread = Boolean(task.chat_id);
                      const relTime = formatCompactRelative(task.updated_at);
                      const contextLabel = getContextLabel(task);
                      const taskIdent = formatTaskIdentifier(task);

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
                            {taskIdent && (
                              <span className="shrink-0 font-mono text-xs tabular-nums text-muted-foreground/75">
                                {taskIdent}
                              </span>
                            )}
                            <FadeText
                              className={`min-w-0 flex-1 text-sm font-medium ${
                                isDone ? "text-muted-foreground line-through" : "text-foreground"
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
                            {renderSwarmStatus(task)}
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
                            <div className="opacity-0 transition-opacity group-hover/row:opacity-100 focus-within:opacity-100 pointer-coarse:opacity-100">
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
                      <FadeText className="text-xs font-medium text-foreground">{col.label}</FadeText>
                      <span className="shrink-0 text-xs tabular-nums text-muted-foreground/70">{colTasks.length}</span>
                    </div>
                    <div className="flex shrink-0 items-center gap-1">
                      {hasBoardConfig ? (
                        col.listeners.length > 0 ? (
                          <button
                            type="button"
                            onClick={() => setWorkflowDialogColumnSlug(col.status)}
                            aria-label={`Configure workflow for ${col.label}: ${col.listeners.map((l) => l.label).join(", ")}`}
                            title={`Workflow agents: ${col.listeners.map((l) => l.label).join(", ")}`}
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
                            onClick={() => setWorkflowDialogColumnSlug(col.status)}
                            aria-label={`Configure ${col.label} workflow`}
                            title="Column workflow & rules"
                            className="size-6 shrink-0 text-muted-foreground opacity-0 transition-opacity hover:text-foreground group-hover/col:opacity-100 focus-visible:opacity-100 pointer-coarse:opacity-100"
                          >
                            <Icon icon={MoreHorizontalIcon} className="size-3.5" aria-hidden="true" />
                          </Button>
                        )
                      ) : null}
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon"
                        aria-label={`Add task to ${col.label}`}
                        title={`Add task to ${col.label}`}
                        onClick={() => (isAdding ? cancelQuickAdd() : openQuickAdd(col.status))}
                        className="size-6 shrink-0 text-muted-foreground opacity-0 transition-opacity hover:text-foreground group-hover/col:opacity-100 focus-visible:opacity-100 pointer-coarse:opacity-100"
                      >
                        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                      </Button>
                    </div>
                  </div>

                  {/* Cards */}
                  <div data-scrollable className="min-h-0 flex-1 space-y-2 overflow-y-auto overscroll-none pb-3">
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
                          {chooseAssignee}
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
                      const taskIdent = formatTaskIdentifier(task);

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
                          <div className="mb-1 flex items-center justify-between gap-2 text-xs text-muted-foreground/75">
                            <div className="flex min-w-0 items-center gap-1.5">
                              {taskIdent && (
                                <span className="shrink-0 font-mono text-xs tabular-nums">{taskIdent}</span>
                              )}
                              {contextLabel && (
                                <>
                                  {taskIdent && <span aria-hidden="true">·</span>}
                                  <FadeText className="min-w-0">{contextLabel}</FadeText>
                                </>
                              )}
                              {hasBlocked && (
                                <>
                                  <span aria-hidden="true">·</span>
                                  <span
                                    title="Blocked by another task"
                                    className="inline-flex shrink-0 items-center gap-1 text-amber-600 dark:text-amber-400"
                                  >
                                    <Icon icon={AlertCircleIcon} className="size-3" aria-hidden="true" />
                                    <span>Blocked</span>
                                  </span>
                                </>
                              )}
                            </div>
                            <div className="flex shrink-0 items-center gap-1">
                              {hasThread && (
                                <Icon
                                  icon={Message01Icon}
                                  className="size-3 text-muted-foreground/65"
                                  aria-hidden="true"
                                />
                              )}
                              {relTime && <span className="tabular-nums text-muted-foreground/65">{relTime}</span>}
                              <div className="opacity-0 transition-opacity group-hover/card:opacity-100 focus-within:opacity-100 pointer-coarse:opacity-100">
                                {renderTaskOverflowMenu(task)}
                              </div>
                            </div>
                          </div>

                          <p
                            className={`text-sm font-medium leading-snug [overflow-wrap:anywhere] ${
                              isDone ? "text-muted-foreground line-through" : "text-foreground"
                            }`}
                          >
                            {task.title}
                          </p>

                          <div className="mt-2.5 flex min-w-0 items-center text-xs text-muted-foreground">
                            {renderAssigneePicker(task, { inlineStatus: true, fullWidth: true })}
                          </div>
                        </div>
                      );
                    })}

                    {!isAdding && (
                      <button
                        type="button"
                        onClick={() => openQuickAdd(col.status)}
                        className="flex w-full items-center gap-1.5 rounded-lg px-2 py-1.5 text-xs text-muted-foreground/70 opacity-0 transition-opacity hover:bg-accent/40 hover:text-foreground group-hover/col:opacity-100 focus-visible:opacity-100 pointer-coarse:opacity-100"
                      >
                        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                        <span>Add task</span>
                      </button>
                    )}
                  </div>
                </section>
              );
            })}

            {hasBoardConfig && (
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
      {hasBoardConfig ? (
        <ColumnWorkflowDialog
          open={workflowDialogColumn !== null}
          onOpenChange={(open) => {
            if (!open) setWorkflowDialogColumnSlug(null);
          }}
          boardId={boardId}
          channelId={channelId}
          projectId={projectId}
          column={workflowDialogColumn}
          allColumns={allColumnOptions}
          profiles={profiles}
          onSaved={(updated) => {
            applyBoardStatusesUpdate(callbackCacheKey, callbackEpoch, updated);
          }}
          onOpenBoardSettings={handleOpenBoardSettings}
        />
      ) : null}
    </div>
  );
}
