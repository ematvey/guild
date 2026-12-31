import {
  useCallback,
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
} from "react";
import {
  Archive02Icon,
  BubbleChatIcon,
  Calendar03Icon,
  Cancel01Icon,
  CornerDownLeftIcon,
  DashboardSquare01Icon,
  File01Icon,
  Folder01Icon,
  FolderAddIcon,
  HashtagIcon,
  InboxIcon,
  KanbanIcon,
  LaptopPhoneSyncIcon,
  Layers01Icon,
  LockIcon,
  PackageIcon,
  PencilEdit02Icon,
  Plug01Icon,
  Robot01Icon,
  Search01Icon,
  Settings01Icon,
  Task01Icon,
  UserGroupIcon,
} from "@hugeicons/core-free-icons";
import { Icon, type IconData } from "@guild/ui/components/icon";
import { Dialog, DialogContent, DialogTitle } from "@guild/ui/components/dialog";
import { FadeText } from "@guild/ui/components/fade-text";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { Spinner } from "@guild/ui/components/spinner";
import type { WorkProfile } from "@guild/wire/rest";
import { modKey } from "../../components/hotkey-hint";
import { listBoards, type Board } from "../../lib/api/boards";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { ChannelSummary } from "../../lib/api/channels";
import type { ChatSummary } from "../../lib/api/chats";
import { searchGlobal, type GlobalSearchHit, type GlobalSearchKind } from "../../lib/api/search";
import { listSwarms, type AgentSwarm } from "../../lib/api/swarms";
import { relativeTime } from "../../lib/relative-time";
import { HAS_SHELL } from "../../lib/session";
import { useAllTasks } from "../channels/channel-tasks-store";
import { useChannelList } from "../channels/channels-store";
import { byRecentActivity } from "../projects/projects";
import { projectsStore, useSidebarRows } from "../thread/chat-stores";
import { CHAT_ROOT, isImeEnter, type ConnectionDetailRef, type RoutePatch } from "../thread/route";
import { useWorkProfiles } from "../thread/work-profiles-store";

const SEARCH_DEBOUNCE_MS = 140;
const RECENT_CHATS_ALL_LIMIT = 7;
const RECENT_CHATS_TAB_LIMIT = 14;
const QUICK_ACTIONS_ALL_LIMIT = 4;

export type SearchFilterTab =
  | "all"
  | "chats"
  | "channels"
  | "tasks"
  | "boards"
  | "agents"
  | "spaces"
  | "projects"
  | "apps"
  | "routines"
  | "skills"
  | "connections"
  | "actions";

interface FilterTabSpec {
  id: SearchFilterTab;
  label: string;
  kinds?: readonly GlobalSearchKind[];
}

const FILTER_TABS: readonly FilterTabSpec[] = [
  { id: "all", label: "All" },
  { id: "chats", label: "Chats", kinds: ["chat"] },
  { id: "channels", label: "Channels" },
  { id: "tasks", label: "Tasks" },
  { id: "boards", label: "Boards" },
  { id: "agents", label: "Agents" },
  { id: "spaces", label: "Spaces", kinds: ["space", "space_doc"] },
  { id: "projects", label: "Projects", kinds: ["project"] },
  { id: "apps", label: "Apps", kinds: ["app"] },
  { id: "routines", label: "Routines", kinds: ["routine"] },
  { id: "skills", label: "Skills", kinds: ["skill"] },
  { id: "connections", label: "Connections", kinds: ["connection"] },
  { id: "actions", label: "Actions" },
];

type PaletteIcon = IconData;

interface PaletteItem {
  key: string;
  section: string;
  icon: PaletteIcon;
  title: string;
  untitled?: boolean;
  subtitle?: string;
  preview?: string;
  previewKindLabel?: string;
  previewFromLatest?: boolean;
  actionLabel?: string;
  ts?: string;
  shortcut?: string;
  projectBadge?: boolean;
  archivedBadge?: boolean;
  active?: boolean;
  onSelect: () => void;
}

interface PaletteSection {
  id: string;
  label: string;
  items: PaletteItem[];
}

interface QuickActionDef {
  id: string;
  title: string;
  keywords: string;
  icon: PaletteIcon;
  shortcut?: string;
  featured?: boolean;
  onSelect: () => void;
}

function formatSearchTimestamp(iso: string): { label: string; full: string } | null {
  const parsed = Date.parse(iso);
  if (Number.isNaN(parsed)) return null;
  const date = new Date(parsed);
  const full = date.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
  const ageMs = Math.max(0, Date.now() - parsed);
  const label =
    ageMs < 7 * 24 * 60 * 60 * 1000
      ? relativeTime(iso)
      : date.toLocaleDateString(undefined, { month: "short", day: "numeric", year: "numeric" });
  return { label, full };
}

function matchesQuickAction(action: QuickActionDef, normalizedQuery: string): boolean {
  const tokens = normalizedQuery.split(/\s+/).filter(Boolean);
  if (tokens.length === 0) return true;
  const haystack = `${action.title} ${action.keywords}`.toLocaleLowerCase();
  return tokens.every((tok) => haystack.includes(tok));
}

function matchesChannel(channel: ChannelSummary, normalizedQuery: string): boolean {
  const tokens = normalizedQuery.split(/\s+/).filter(Boolean);
  if (tokens.length === 0) return true;
  const haystack = `#${channel.name} ${channel.name} ${channel.topic}`.toLocaleLowerCase();
  return tokens.every((tok) => haystack.includes(tok));
}

function formatTaskKey(task: Pick<ChannelTask, "task_key" | "task_number">): string {
  if (task.task_key && task.task_key.trim() !== "") return task.task_key.trim();
  if (typeof task.task_number === "number" && task.task_number > 0) return `#${task.task_number}`;
  return "";
}

function matchesTask(task: ChannelTask, normalizedQuery: string): boolean {
  const tokens = normalizedQuery.split(/\s+/).filter(Boolean);
  if (tokens.length === 0) return true;
  const key = formatTaskKey(task);
  const haystack = `${key} ${task.title} ${task.description ?? ""}`.toLocaleLowerCase();
  return tokens.every((tok) => haystack.includes(tok));
}

function matchesBoard(board: Board, normalizedQuery: string): boolean {
  const tokens = normalizedQuery.split(/\s+/).filter(Boolean);
  if (tokens.length === 0) return true;
  const haystack = `${board.board_key} ${board.name} ${board.description ?? ""}`.toLocaleLowerCase();
  return tokens.every((tok) => haystack.includes(tok));
}

function matchesProfile(profile: WorkProfile, normalizedQuery: string): boolean {
  const tokens = normalizedQuery.split(/\s+/).filter(Boolean);
  if (tokens.length === 0) return true;
  const haystack = `${profile.label} ${profile.slug} @${profile.slug} ${profile.description ?? ""}`.toLocaleLowerCase();
  return tokens.every((tok) => haystack.includes(tok));
}

function matchesSwarm(swarm: AgentSwarm, normalizedQuery: string): boolean {
  const tokens = normalizedQuery.split(/\s+/).filter(Boolean);
  if (tokens.length === 0) return true;
  const haystack = `${swarm.label} ${swarm.slug} @${swarm.slug} ${swarm.description ?? ""}`.toLocaleLowerCase();
  return tokens.every((tok) => haystack.includes(tok));
}

function readMetaString(meta: Record<string, unknown> | undefined, key: string): string | null {
  const value = meta?.[key];
  return typeof value === "string" && value !== "" ? value : null;
}

function readMetaNumber(meta: Record<string, unknown> | undefined, key: string): number | null {
  const value = meta?.[key];
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

function readMetaBoolean(meta: Record<string, unknown> | undefined, key: string): boolean {
  return meta?.[key] === true;
}

function cleanPreviewParagraphs(raw: string): string[] {
  return raw
    .replace(/\r\n/g, "\n")
    .split(/\n{2,}/)
    .map((para) =>
      para
        .split("\n")
        .map((line) => stripMarkdown(line).trim())
        .filter(Boolean)
        .join("\n"),
    )
    .filter(Boolean);
}

function escapeRegExp(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

function highlightMatches(text: string, query: string): ReactNode {
  const tokens = query
    .trim()
    .split(/\s+/)
    .map((t) => t.replace(/^["(-]+|["()]+$/g, ""))
    .filter((t) => t.length >= 2);
  if (tokens.length === 0) return text;
  const pattern = new RegExp(`(${tokens.map(escapeRegExp).join("|")})`, "gi");
  const parts = text.split(pattern);
  if (parts.length <= 1) return text;
  return parts.map((part, idx) =>
    idx % 2 === 1 ? (
      <mark key={idx} className="rounded-sm bg-primary/20 px-0.5 text-foreground">
        {part}
      </mark>
    ) : (
      part
    ),
  );
}

export interface GlobalSearchDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  chatId: string | null;
  personalAgentId: string | null;
  onOpenChat: (chatId: string, messageSeq?: number | null) => void;
  onOpenProject: (projectId: string) => void;
  onNewChat: () => void;
  onNewProject: () => void;
  onNavigate: (patch: RoutePatch) => void;
}

export function GlobalSearchDialog(props: GlobalSearchDialogProps) {
  return (
    <Dialog open={props.open} onOpenChange={props.onOpenChange}>
      <DialogContent
        hideClose
        aria-describedby={undefined}
        className="top-1/2 flex h-[min(560px,78dvh)] w-[calc(100vw-2rem)] max-w-4xl -translate-y-1/2 flex-col gap-0 overflow-hidden rounded-2xl border border-foreground/[0.08] bg-card/95 p-0 shadow-2xl backdrop-blur-xl dark:bg-[#161616]/96 max-sm:h-[min(540px,84dvh)]"
      >
        <DialogTitle className="sr-only">Search Guild</DialogTitle>
        {props.open ? <GlobalSearchPalette {...props} /> : null}
      </DialogContent>
    </Dialog>
  );
}

/** Inner palette body — mounted only while the dialog is open so store
 *  subscriptions and timers carry zero cost while closed. */
export function GlobalSearchPalette({
  chatId,
  personalAgentId,
  onOpenChange,
  onOpenChat,
  onOpenProject,
  onNewChat,
  onNewProject,
  onNavigate,
}: GlobalSearchDialogProps) {
  const { chats, grouping, archivedRows } = useSidebarRows();
  const projects = projectsStore.use();
  const channels = useChannelList();
  const { tasks: allTasks } = useAllTasks();
  const { profiles } = useWorkProfiles();
  const loadingChats = chats === null;

  const [query, setQuery] = useState("");
  const [tab, setTab] = useState<SearchFilterTab>("all");
  const [activeIndex, setActiveIndex] = useState(0);
  const [serverHits, setServerHits] = useState<GlobalSearchHit[]>([]);
  const [serverCounts, setServerCounts] = useState<Partial<Record<GlobalSearchKind, number>>>({});
  const [searching, setSearching] = useState(false);
  const [previewHasMore, setPreviewHasMore] = useState(false);
  const [boards, setBoards] = useState<Board[]>([]);
  const [swarms, setSwarms] = useState<AgentSwarm[]>([]);

  const inputRef = useRef<HTMLInputElement | null>(null);
  const listboxRef = useRef<HTMLDivElement | null>(null);
  const previewScrollRef = useRef<HTMLDivElement | null>(null);
  const optionRefs = useRef<Array<HTMLButtonElement | null>>([]);
  const scrollSelectionRef = useRef(false);
  const listboxId = useId();

  useEffect(() => {
    const frame = requestAnimationFrame(() => inputRef.current?.focus());
    return () => cancelAnimationFrame(frame);
  }, []);

  // Load Boards and Agent Swarms when the palette opens for client-side indexing.
  useEffect(() => {
    let cancelled = false;
    void listBoards()
      .then((rows) => {
        if (!cancelled && Array.isArray(rows)) setBoards(rows);
      })
      .catch(() => {
        /* ignore */
      });
    void listSwarms()
      .then((rows) => {
        if (!cancelled && Array.isArray(rows)) setSwarms(rows);
      })
      .catch(() => {
        /* ignore */
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const trimmedQuery = query.trim();
  const normalizedQuery = trimmedQuery.toLocaleLowerCase();

  // Execute one authoritative backend search across all domains per query
  // string. Category tabs filter this exact result set client-side so counts,
  // ordering, and items never mutate when switching tabs.
  useEffect(() => {
    if (trimmedQuery === "") {
      setServerHits([]);
      setServerCounts({});
      setSearching(false);
      return;
    }
    const controller = new AbortController();
    setSearching(true);
    const timer = setTimeout(() => {
      searchGlobal(trimmedQuery, {
        limit: 20,
        signal: controller.signal,
      })
        .then((res) => {
          if (controller.signal.aborted) return;
          setServerHits(res.hits);
          setServerCounts(res.counts);
          setSearching(false);
        })
        .catch(() => {
          if (controller.signal.aborted) return;
          setServerHits([]);
          setServerCounts({});
          setSearching(false);
        });
    }, SEARCH_DEBOUNCE_MS);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [trimmedQuery]);

  // Non-routing dialog triggers (e.g. New project modal) still need an explicit
  // search close; routing callbacks (`onOpenChat`, `onOpenProject`, `onNewChat`)
  // clear `searchOpen: false` inside their single destination `pushRoute`.
  const closeAnd = useCallback(
    (fn: () => void) => {
      onOpenChange(false);
      fn();
    },
    [onOpenChange],
  );

  const openRoutine = useCallback(
    (routineId?: string) => {
      onNavigate({
        ...CHAT_ROOT,
        searchOpen: false,
        agents: {
          view: "agent",
          agentId: personalAgentId ?? "me",
          tab: "routines",
          ...(routineId ? { routineId } : {}),
          personalRoutines: true,
        },
      });
    },
    [onNavigate, personalAgentId],
  );

  const newChatShortcut = `${modKey()}${HAS_SHELL ? "" : "+Alt"}+N`;

  const quickActions = useMemo<QuickActionDef[]>(
    () => [
      {
        id: "new-chat",
        title: "New chat",
        keywords: "new thread start conversation compose",
        icon: PencilEdit02Icon,
        shortcut: newChatShortcut,
        featured: true,
        onSelect: () => onNewChat(),
      },
      {
        id: "new-project",
        title: "New project",
        keywords: "create folder workspace project",
        icon: FolderAddIcon,
        featured: true,
        onSelect: () => closeAnd(onNewProject),
      },
      {
        id: "go-spaces",
        title: "Open Spaces",
        keywords: "knowledge documents rag wiki files spaces",
        icon: Layers01Icon,
        featured: true,
        onSelect: () => onNavigate({ ...CHAT_ROOT, tab: "chats", searchOpen: false, spaces: { spaceId: null } }),
      },
      {
        id: "go-settings",
        title: "Open Settings",
        keywords: "preferences account appearance profile api keys settings",
        icon: Settings01Icon,
        featured: true,
        onSelect: () =>
          onNavigate({
            ...CHAT_ROOT,
            searchOpen: false,
            tab: "settings",
            agents: null,
            projectsPage: false,
            connectionsPage: false,
            settingsSection: "account",
            settingsDetail: null,
          }),
      },
      {
        id: "go-tasks",
        title: "Open Tasks / Boards",
        keywords: "tasks boards kanban work backlog issues",
        icon: Task01Icon,
        onSelect: () =>
          onNavigate({
            ...CHAT_ROOT,
            tab: "chats",
            searchOpen: false,
            tasksPage: true,
            tasksBoardId: null,
            tasksTaskId: null,
            tasksBoardSettings: false,
            tasksBoardSettingsColumn: null,
          }),
      },
      {
        id: "go-agents",
        title: "Open Agents",
        keywords: "agents profiles swarms assistants",
        icon: Robot01Icon,
        onSelect: () =>
          onNavigate({
            ...CHAT_ROOT,
            tab: "chats",
            searchOpen: false,
            agentsPage: true,
            agentsProfileId: null,
          }),
      },
      {
        id: "go-inbox",
        title: "Open Inbox",
        keywords: "inbox attention notifications mentions unread approvals review",
        icon: InboxIcon,
        onSelect: () =>
          onNavigate({
            ...CHAT_ROOT,
            searchOpen: false,
            tab: "chats",
            agents: null,
            attentionPage: true,
            attentionItemKey: null,
          }),
      },
      {
        id: "go-channels",
        title: "Open Channels",
        keywords: "channels rooms team chat discussions",
        icon: HashtagIcon,
        onSelect: () =>
          onNavigate({
            ...CHAT_ROOT,
            tab: "chats",
            searchOpen: false,
            channels: { channelId: null },
          }),
      },
      {
        id: "go-projects",
        title: "Browse Projects",
        keywords: "folders repositories workspaces projects",
        icon: Folder01Icon,
        onSelect: () => onNavigate({ ...CHAT_ROOT, searchOpen: false, tab: "chats", agents: null, projectsPage: true }),
      },
      {
        id: "go-apps",
        title: "Open Apps",
        keywords: "dashboards tools web apps",
        icon: DashboardSquare01Icon,
        onSelect: () => onNavigate({ ...CHAT_ROOT, tab: "chats", searchOpen: false, apps: { appId: null } }),
      },
      {
        id: "go-connections",
        title: "Manage Connections",
        keywords: "integrations oauth mcp connectors",
        icon: Plug01Icon,
        onSelect: () =>
          onNavigate({
            ...CHAT_ROOT,
            searchOpen: false,
            tab: "chats",
            agents: null,
            connectionsPage: true,
            connectionDetail: null,
          }),
      },
      {
        id: "go-routines",
        title: "Open Routines",
        keywords: "routines scheduled cron automation",
        icon: Calendar03Icon,
        onSelect: () => openRoutine(),
      },
      {
        id: "go-skills",
        title: "Customize skills",
        keywords: "skills registry prompts customize",
        icon: PackageIcon,
        onSelect: () =>
          onNavigate({
            ...CHAT_ROOT,
            tab: "chats",
            searchOpen: false,
            skills: { view: "catalog", slug: null, editor: null },
          }),
      },
      {
        id: "setup-device",
        title: "Set up a device",
        keywords: "pair machine desktop cli device",
        icon: LaptopPhoneSyncIcon,
        onSelect: () => onNavigate({ searchOpen: false, overlay: { kind: "device" } }),
      },
    ],
    [closeAnd, newChatShortcut, onNavigate, onNewChat, onNewProject, openRoutine],
  );

  // Build live chat index for zero-state recents + reconciling server hits with
  // real-time WebSocket updates (rename, archive, delete).
  const { liveChatsById, recentChats, archivedLoaded } = useMemo(() => {
    const activeProjectIds = new Set(projects?.map((p) => p.id));
    const map = new Map<string, ChatSummary>();
    for (const chat of [
      ...grouping.visible,
      ...Object.values(grouping.chatsByProject).flat(),
      ...(archivedRows ?? []),
    ]) {
      if (!map.has(chat.id)) map.set(chat.id, chat);
    }
    const recent = [
      ...grouping.visible,
      ...Object.entries(grouping.chatsByProject).flatMap(([id, list]) => (activeProjectIds.has(id) ? list : [])),
    ].sort(byRecentActivity);
    return {
      liveChatsById: map,
      recentChats: recent,
      archivedLoaded: Array.isArray(archivedRows),
    };
  }, [grouping, archivedRows, projects]);

  const openHit = useCallback(
    (hit: GlobalSearchHit) => {
      const meta = hit.meta;
      switch (hit.kind) {
        case "chat": {
          const seq = readMetaNumber(meta, "seq");
          const matchType = readMetaString(meta, "match_type");
          const targetSeq = matchType !== "title" && seq !== null && seq >= 1 ? seq : null;
          onOpenChat(hit.id, targetSeq);
          return;
        }
        case "project":
          onOpenProject(hit.id);
          return;
        case "space":
          onNavigate({ ...CHAT_ROOT, searchOpen: false, spaces: { spaceId: hit.id } });
          return;
        case "space_doc": {
          const spaceId = readMetaString(meta, "space_id");
          const chunk = readMetaNumber(meta, "chunk_index");
          const page = readMetaNumber(meta, "page_number");
          if (spaceId) {
            onNavigate({
              ...CHAT_ROOT,
              searchOpen: false,
              spaces: {
                spaceId,
                docId: hit.id,
                ...(chunk !== null && chunk >= 0 ? { chunk } : {}),
                ...(page !== null && page >= 1 ? { page } : {}),
              },
            });
          }
          return;
        }
        case "app":
          onNavigate({ ...CHAT_ROOT, searchOpen: false, apps: { appId: hit.id } });
          return;
        case "routine":
          openRoutine(hit.id);
          return;
        case "skill":
          onNavigate({
            ...CHAT_ROOT,
            searchOpen: false,
            skills: { view: "catalog", slug: readMetaString(meta, "slug") ?? hit.id, editor: null },
          });
          return;
        case "connection": {
          const connKind = readMetaString(meta, "connection_kind");
          let detail: ConnectionDetailRef;
          if (connKind === "custom") {
            detail = { kind: "custom", id: readMetaString(meta, "server_id") ?? hit.id };
          } else {
            const slug = readMetaString(meta, "slug") ?? hit.id;
            const scope = readMetaString(meta, "scope");
            detail = { kind: "integration", id: slug, ...(scope ? { scope } : {}) };
          }
          onNavigate({
            ...CHAT_ROOT,
            searchOpen: false,
            tab: "chats",
            agents: null,
            connectionsPage: true,
            connectionDetail: detail,
          });
          return;
        }
      }
    },
    [closeAnd, onNavigate, onOpenChat, onOpenProject, openRoutine],
  );

  const activeChannels = useMemo(
    () => (channels ?? []).filter((ch) => !ch.archived),
    [channels],
  );

  const matchedChannels = useMemo(
    () => (normalizedQuery === "" ? activeChannels : activeChannels.filter((ch) => matchesChannel(ch, normalizedQuery))),
    [activeChannels, normalizedQuery],
  );

  const boardsById = useMemo(() => {
    const map = new Map<string, Board>();
    for (const board of boards) map.set(board.id, board);
    return map;
  }, [boards]);

  const matchedTasks = useMemo(
    () => (normalizedQuery === "" ? allTasks : allTasks.filter((task) => matchesTask(task, normalizedQuery))),
    [allTasks, normalizedQuery],
  );

  const matchedBoards = useMemo(
    () => (normalizedQuery === "" ? boards : boards.filter((board) => matchesBoard(board, normalizedQuery))),
    [boards, normalizedQuery],
  );

  const matchedProfiles = useMemo(
    () => (normalizedQuery === "" ? profiles : profiles.filter((profile) => matchesProfile(profile, normalizedQuery))),
    [profiles, normalizedQuery],
  );

  const matchedSwarms = useMemo(
    () => (normalizedQuery === "" ? swarms : swarms.filter((swarm) => matchesSwarm(swarm, normalizedQuery))),
    [swarms, normalizedQuery],
  );

  const sections = useMemo<PaletteSection[]>(() => {
    const out: PaletteSection[] = [];
    const pushSection = (id: string, label: string, items: PaletteItem[]) => {
      if (items.length > 0) out.push({ id, label, items });
    };

    const actionToItem = (a: QuickActionDef): PaletteItem => ({
      key: `action:${a.id}`,
      section: "actions",
      icon: a.icon,
      title: a.title,
      previewKindLabel: "Quick action",
      actionLabel: "Run action",
      shortcut: a.shortcut,
      onSelect: a.onSelect,
    });

    const channelToItem = (ch: ChannelSummary): PaletteItem => ({
      key: `channel:${ch.id}`,
      section: "channels",
      icon: ch.visibility === "private" ? LockIcon : HashtagIcon,
      title: ch.name,
      subtitle: ch.topic.trim() || undefined,
      preview: ch.topic.trim() || undefined,
      previewKindLabel: ch.visibility === "private" ? "Private channel" : "Channel",
      actionLabel: "Open channel",
      ts: ch.last_message_at ?? undefined,
      onSelect: () => onNavigate({ ...CHAT_ROOT, tab: "chats", searchOpen: false, channels: { channelId: ch.id } }),
    });

    const taskToItem = (task: ChannelTask): PaletteItem => {
      const taskKey = formatTaskKey(task);
      const boardId = task.board_id ?? null;
      const board = boardId ? boardsById.get(boardId) : undefined;
      const subtitle = board ? board.name : task.status.replace(/_/g, " ");
      return {
        key: `task:${task.id}`,
        section: "tasks",
        icon: Task01Icon,
        title: taskKey ? `${taskKey} ${task.title}` : task.title,
        subtitle: subtitle || undefined,
        preview: task.description.trim() || undefined,
        previewKindLabel: taskKey ? `Task · ${taskKey}` : "Task",
        actionLabel: "Open task",
        ts: task.updated_at || task.created_at,
        onSelect: () =>
          onNavigate({
            ...CHAT_ROOT,
            tab: "chats",
            searchOpen: false,
            tasksPage: true,
            tasksBoardId: boardId,
            tasksTaskId: task.id,
            tasksBoardSettings: false,
            tasksBoardSettingsColumn: null,
          }),
      };
    };

    const boardToItem = (board: Board): PaletteItem => ({
      key: `board:${board.id}`,
      section: "boards",
      icon: KanbanIcon,
      title: board.name,
      subtitle: board.board_key || undefined,
      preview: board.description.trim() || undefined,
      previewKindLabel: board.board_key ? `Board · ${board.board_key}` : "Board",
      actionLabel: "Open board",
      ts: board.updated_at || board.created_at,
      onSelect: () =>
        onNavigate({
          ...CHAT_ROOT,
          tab: "chats",
          searchOpen: false,
          tasksPage: true,
          tasksBoardId: board.id,
          tasksTaskId: null,
          tasksBoardSettings: false,
          tasksBoardSettingsColumn: null,
        }),
    });

    const profileToItem = (profile: WorkProfile): PaletteItem => ({
      key: `agent:${profile.id}`,
      section: "agents",
      icon: Robot01Icon,
      title: profile.label.trim() || profile.slug,
      subtitle: profile.slug ? `@${profile.slug}` : undefined,
      preview: profile.description.trim() || undefined,
      previewKindLabel: "Agent",
      actionLabel: "Open agent",
      onSelect: () =>
        onNavigate({
          ...CHAT_ROOT,
          tab: "chats",
          searchOpen: false,
          agentsPage: true,
          agentsProfileId: profile.id,
        }),
    });

    const swarmToItem = (swarm: AgentSwarm): PaletteItem => ({
      key: `swarm:${swarm.id}`,
      section: "agents",
      icon: UserGroupIcon,
      title: swarm.label.trim() || swarm.slug,
      subtitle: swarm.slug ? `@${swarm.slug}` : undefined,
      preview: swarm.description.trim() || undefined,
      previewKindLabel: "Swarm",
      actionLabel: "Open swarm",
      onSelect: () =>
        onNavigate({
          ...CHAT_ROOT,
          tab: "chats",
          searchOpen: false,
          agentsPage: true,
          agentsProfileId: `swarm:${swarm.id}`,
        }),
    });

    const chatToItem = (chat: ChatSummary): PaletteItem => {
      const displayTitle = stripMarkdown(chat.title ?? "");
      return {
        key: `chat:${chat.id}`,
        section: "chats",
        icon: chat.type === "routine" ? Calendar03Icon : BubbleChatIcon,
        title: displayTitle === "" ? "New thread" : displayTitle,
        untitled: displayTitle === "",
        previewKindLabel: chat.type === "routine" ? "Routine thread" : "Thread",
        actionLabel: "Open thread",
        ts: chat.last_activity_at ?? chat.created_at,
        projectBadge: Boolean(chat.project_id),
        archivedBadge: Boolean(chat.archived),
        active: chat.id === chatId,
        onSelect: () => onOpenChat(chat.id),
      };
    };

    // Zero-state (empty query): show instant quick actions + live recent items.
    if (normalizedQuery === "") {
      if (tab === "all") {
        pushSection(
          "actions",
          "Quick actions",
          quickActions
            .filter((a) => a.featured)
            .slice(0, QUICK_ACTIONS_ALL_LIMIT)
            .map(actionToItem),
        );
        pushSection("chats", "Recent chats", recentChats.slice(0, RECENT_CHATS_ALL_LIMIT).map(chatToItem));
        pushSection("channels", "Channels", activeChannels.slice(0, 6).map(channelToItem));
        return out;
      }
      if (tab === "actions") {
        pushSection("actions", "Quick actions", quickActions.map(actionToItem));
        return out;
      }
      if (tab === "chats") {
        pushSection("chats", "Recent chats", recentChats.slice(0, RECENT_CHATS_TAB_LIMIT).map(chatToItem));
        return out;
      }
      if (tab === "channels") {
        pushSection("channels", "Channels", activeChannels.map(channelToItem));
        return out;
      }
      if (tab === "tasks") {
        if (allTasks.length > 0) {
          pushSection("tasks", "Tasks", allTasks.slice(0, 14).map(taskToItem));
        } else {
          const openTasksAction = quickActions.find((a) => a.id === "go-tasks");
          if (openTasksAction) pushSection("actions", "Shortcut", [actionToItem(openTasksAction)]);
        }
        return out;
      }
      if (tab === "boards") {
        if (boards.length > 0) {
          pushSection("boards", "Boards", boards.slice(0, 14).map(boardToItem));
        } else {
          const openTasksAction = quickActions.find((a) => a.id === "go-tasks");
          if (openTasksAction) pushSection("actions", "Shortcut", [actionToItem(openTasksAction)]);
        }
        return out;
      }
      if (tab === "agents") {
        const agentItems = [...profiles.map(profileToItem), ...swarms.map(swarmToItem)].slice(0, 14);
        if (agentItems.length > 0) {
          pushSection("agents", "Agents & swarms", agentItems);
        } else {
          const openAgentsAction = quickActions.find((a) => a.id === "go-agents");
          if (openAgentsAction) pushSection("actions", "Shortcut", [actionToItem(openAgentsAction)]);
        }
        return out;
      }
      if (tab === "projects") {
        const liveProjItems: PaletteItem[] = (projects ?? []).slice(0, 12).map((p) => ({
          key: `project:${p.id}`,
          section: "projects",
          icon: Folder01Icon,
          title: p.name,
          subtitle: p.description || undefined,
          preview: p.description || undefined,
          previewKindLabel: "Project",
          actionLabel: "Open project",
          onSelect: () => onOpenProject(p.id),
        }));
        pushSection("projects", "Projects", liveProjItems);
        return out;
      }
      const tabActionMap: Partial<Record<SearchFilterTab, string>> = {
        spaces: "go-spaces",
        apps: "go-apps",
        routines: "go-routines",
        skills: "go-skills",
        connections: "go-connections",
      };
      const targetId = tabActionMap[tab];
      const targetAction = quickActions.find((a) => a.id === targetId);
      if (targetAction) {
        pushSection("actions", "Shortcut", [actionToItem(targetAction)]);
      }
      return out;
    }

    // Active query: combine instant local matches with federated server results.
    const includeTab = (target: SearchFilterTab) => tab === "all" || tab === target;

    // 1. Quick actions (instant local match).
    if (includeTab("actions")) {
      const matchedActions = quickActions
        .filter((a) => matchesQuickAction(a, normalizedQuery))
        .slice(0, tab === "all" ? 3 : quickActions.length)
        .map(actionToItem);
      pushSection("actions", "Quick actions", matchedActions);
    }

    // 1b. Channels (instant local match from channelsStore).
    if (includeTab("channels")) {
      pushSection(
        "channels",
        "Channels",
        matchedChannels
          .slice(0, tab === "all" ? 5 : matchedChannels.length)
          .map(channelToItem),
      );
    }

    // 1c. Tasks (instant local match from channelTasksStore).
    if (includeTab("tasks")) {
      pushSection(
        "tasks",
        "Tasks",
        matchedTasks
          .slice(0, tab === "all" ? 5 : matchedTasks.length)
          .map(taskToItem),
      );
    }

    // 1d. Boards (instant local match from listBoards).
    if (includeTab("boards")) {
      pushSection(
        "boards",
        "Boards",
        matchedBoards
          .slice(0, tab === "all" ? 5 : matchedBoards.length)
          .map(boardToItem),
      );
    }

    // 1e. Agents & Swarms (instant local match from workProfilesStore + listSwarms).
    if (includeTab("agents")) {
      const combinedAgents = [
        ...matchedProfiles.map(profileToItem),
        ...matchedSwarms.map(swarmToItem),
      ];
      pushSection(
        "agents",
        "Agents & swarms",
        combinedAgents.slice(0, tab === "all" ? 5 : combinedAgents.length),
      );
    }

    // 2. Chats & messages (authoritative backend results reconciled against live socket renames/deletes).
    if (includeTab("chats")) {
      const serverChatHits = serverHits.filter((h) => h.kind === "chat");
      const reconciledServerChats: PaletteItem[] = [];
      for (const hit of serverChatHits) {
        const live = liveChatsById.get(hit.id);
        const archived = live ? Boolean(live.archived) : readMetaBoolean(hit.meta, "archived");
        if (!live && !loadingChats && (!archived || archivedLoaded)) {
          // Deleted remotely since the query executed.
          continue;
        }
        const projectId = live ? (live.project_id ?? null) : readMetaString(hit.meta, "project_id");
        const rawTitle = live ? (live.title ?? "") : hit.title;
        const displayTitle = stripMarkdown(rawTitle);
        const matchType = readMetaString(hit.meta, "match_type");
        const seq = readMetaNumber(hit.meta, "seq") ?? 0;
        const isMessageHit = matchType !== "title" && seq >= 1;
        const previewText = hit.preview || hit.snippet || undefined;
        reconciledServerChats.push({
          key: `chat:${hit.id}:${seq}`,
          section: "chats",
          icon: live?.type === "routine" ? Calendar03Icon : BubbleChatIcon,
          title: displayTitle === "" ? "New thread" : displayTitle,
          untitled: displayTitle === "",
          preview: previewText,
          previewFromLatest: matchType === "title" && Boolean(previewText),
          previewKindLabel:
            matchType === "user_message"
              ? "Your message"
              : matchType === "assistant_message"
                ? "Assistant reply"
                : "Thread",
          actionLabel: isMessageHit ? "Jump to message" : "Open thread",
          ts: hit.ts,
          projectBadge: Boolean(projectId),
          archivedBadge: archived,
          active: hit.id === chatId,
          onSelect: () => openHit(hit),
        });
      }
      pushSection("chats", "Chats", reconciledServerChats);
    }

    // 3. Projects (authoritative backend results).
    if (includeTab("projects")) {
      const mappedServerProjects: PaletteItem[] = serverHits
        .filter((h) => h.kind === "project")
        .map((hit) => ({
          key: `project:${hit.id}`,
          section: "projects",
          icon: Folder01Icon,
          title: hit.title,
          subtitle: hit.subtitle,
          preview: hit.preview || hit.snippet || readMetaString(hit.meta, "folder") || undefined,
          previewKindLabel: "Project",
          actionLabel: "Open project",
          archivedBadge: readMetaBoolean(hit.meta, "archived"),
          onSelect: () => openHit(hit),
        }));
      pushSection("projects", "Projects", mappedServerProjects);
    }

    // 4. Spaces & Space documents.
    if (includeTab("spaces")) {
      const spaceHits = serverHits.filter((h) => h.kind === "space" || h.kind === "space_doc");
      pushSection(
        "spaces",
        "Spaces & documents",
        spaceHits.map((hit) => ({
          key: `${hit.kind}:${hit.id}`,
          section: "spaces",
          icon: hit.kind === "space" ? Layers01Icon : File01Icon,
          title: hit.title,
          subtitle: hit.subtitle,
          preview: hit.preview || hit.snippet || undefined,
          previewKindLabel: hit.kind === "space" ? "Space" : "Document",
          actionLabel: hit.kind === "space" ? "Open space" : "Open document",
          onSelect: () => openHit(hit),
        })),
      );
    }

    // 5. Apps.
    if (includeTab("apps")) {
      pushSection(
        "apps",
        "Apps",
        serverHits
          .filter((h) => h.kind === "app")
          .map((hit) => ({
            key: `app:${hit.id}`,
            section: "apps",
            icon: DashboardSquare01Icon,
            title: hit.title,
            subtitle: hit.subtitle,
            preview: hit.preview || hit.snippet || undefined,
            previewKindLabel: "App",
            actionLabel: "Open app",
            onSelect: () => openHit(hit),
          })),
      );
    }

    // 6. Routines (scheduled automations).
    if (includeTab("routines")) {
      pushSection(
        "routines",
        "Routines",
        serverHits
          .filter((h) => h.kind === "routine")
          .map((hit) => ({
            key: `routine:${hit.id}`,
            section: "routines",
            icon: Calendar03Icon,
            title: hit.title,
            subtitle: hit.subtitle,
            preview: hit.preview || hit.snippet || undefined,
            previewKindLabel: "Routine",
            actionLabel: "Open routine",
            onSelect: () => openHit(hit),
          })),
      );
    }

    // 7. Skills.
    if (includeTab("skills")) {
      pushSection(
        "skills",
        "Skills",
        serverHits
          .filter((h) => h.kind === "skill")
          .map((hit) => ({
            key: `skill:${hit.id}`,
            section: "skills",
            icon: PackageIcon,
            title: hit.title,
            subtitle: hit.subtitle,
            preview: hit.preview || hit.snippet || undefined,
            previewKindLabel: "Skill",
            actionLabel: "Open skill",
            onSelect: () => openHit(hit),
          })),
      );
    }

    // 8. Connections.
    if (includeTab("connections")) {
      pushSection(
        "connections",
        "Connections",
        serverHits
          .filter((h) => h.kind === "connection")
          .map((hit) => ({
            key: `connection:${hit.id}`,
            section: "connections",
            icon: Plug01Icon,
            title: hit.title,
            subtitle: hit.subtitle,
            preview: hit.preview || hit.snippet || undefined,
            previewKindLabel: "Connection",
            actionLabel: "Open connection",
            onSelect: () => openHit(hit),
          })),
      );
    }

    return out;
  }, [
    normalizedQuery,
    tab,
    quickActions,
    recentChats,
    activeChannels,
    matchedChannels,
    allTasks,
    matchedTasks,
    boards,
    boardsById,
    matchedBoards,
    profiles,
    matchedProfiles,
    swarms,
    matchedSwarms,
    projects,
    serverHits,
    liveChatsById,
    loadingChats,
    archivedLoaded,
    chatId,
    closeAnd,
    onNavigate,
    onOpenChat,
    onOpenProject,
    openHit,
  ]);

  const flatItems = useMemo(() => sections.flatMap((s) => s.items), [sections]);

  // Clamp active highlight when the visible item list changes.
  useEffect(() => {
    setActiveIndex((prev) => {
      if (flatItems.length === 0) return 0;
      return prev >= flatItems.length ? 0 : prev;
    });
  }, [flatItems.length]);

  // Reset highlight and scroll position whenever query or filter tab changes.
  useEffect(() => {
    setActiveIndex(0);
    if (listboxRef.current) listboxRef.current.scrollTop = 0;
  }, [normalizedQuery, tab]);

  // Keep the keyboard-selected row visible inside the scroll container;
  // pointer hover never hijacks the scroll position.
  useEffect(() => {
    if (!scrollSelectionRef.current) return;
    scrollSelectionRef.current = false;
    optionRefs.current[activeIndex]?.scrollIntoView?.({ block: "nearest" });
  }, [activeIndex]);

  const activeItem = flatItems[activeIndex];
  const activeOptionId = activeItem ? `${listboxId}-opt-${activeIndex}` : undefined;
  const activePreviewParagraphs = useMemo(
    () => (activeItem?.preview ? cleanPreviewParagraphs(activeItem.preview) : []),
    [activeItem?.preview],
  );
  const activeTimestamp = activeItem?.ts ? formatSearchTimestamp(activeItem.ts) : null;

  const updatePreviewOverflow = useCallback(() => {
    const el = previewScrollRef.current;
    if (!el) {
      setPreviewHasMore(false);
      return;
    }
    setPreviewHasMore(el.scrollHeight - el.scrollTop - el.clientHeight > 6);
  }, []);

  useLayoutEffect(() => {
    const el = previewScrollRef.current;
    if (el) el.scrollTop = 0;
    updatePreviewOverflow();
    if (!el || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(updatePreviewOverflow);
    observer.observe(el);
    return () => observer.disconnect();
  }, [activeItem?.key, activePreviewParagraphs, updatePreviewOverflow]);

  const handleInputKeyDown = (event: KeyboardEvent<HTMLInputElement>) => {
    if (event.key === "ArrowDown") {
      if (flatItems.length === 0) return;
      event.preventDefault();
      scrollSelectionRef.current = true;
      setActiveIndex((prev) => (prev + 1) % flatItems.length);
    } else if (event.key === "ArrowUp") {
      if (flatItems.length === 0) return;
      event.preventDefault();
      scrollSelectionRef.current = true;
      setActiveIndex((prev) => (prev - 1 + flatItems.length) % flatItems.length);
    } else if (event.key === "Enter" && !isImeEnter(event)) {
      if (!activeItem) return;
      event.preventDefault();
      activeItem.onSelect();
    } else if (event.key === "Tab") {
      event.preventDefault();
      const currentIdx = FILTER_TABS.findIndex((t) => t.id === tab);
      const step = event.shiftKey ? -1 : 1;
      const nextTab = FILTER_TABS[(currentIdx + step + FILTER_TABS.length) % FILTER_TABS.length];
      if (nextTab) setTab(nextTab.id);
    }
  };

  const tabBadgeCount = (spec: FilterTabSpec): number | null => {
    if (normalizedQuery === "") return null;
    if (spec.id === "channels") {
      return matchedChannels.length > 0 ? matchedChannels.length : null;
    }
    if (spec.id === "tasks") {
      return matchedTasks.length > 0 ? matchedTasks.length : null;
    }
    if (spec.id === "boards") {
      return matchedBoards.length > 0 ? matchedBoards.length : null;
    }
    if (spec.id === "agents") {
      const total = matchedProfiles.length + matchedSwarms.length;
      return total > 0 ? total : null;
    }
    if (!spec.kinds) return null;
    const sum = spec.kinds.reduce((acc, kind) => acc + (serverCounts[kind] ?? 0), 0);
    return sum > 0 ? sum : null;
  };

  let runningIndex = 0;

  return (
    <div className="flex min-h-0 flex-1 flex-col text-sm">
      {/* Top command input */}
      <div className="flex shrink-0 items-center gap-2.5 border-b border-border/70 px-4 py-3">
        <Icon icon={Search01Icon} aria-hidden="true" className="size-4 shrink-0 text-muted-foreground" />
        <input
          ref={inputRef}
          type="text"
          role="combobox"
          aria-label="Search Guild"
          aria-expanded="true"
          aria-controls={listboxId}
          aria-activedescendant={activeOptionId}
          aria-autocomplete="list"
          placeholder="Search Guild…"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
          onKeyDown={handleInputKeyDown}
          className="min-w-0 flex-1 border-0 bg-transparent text-sm text-foreground placeholder:text-muted-foreground outline-none focus:outline-none focus-visible:outline-none"
        />
        {searching && <Spinner aria-label="Searching" className="size-4 shrink-0 text-muted-foreground" />}
        {query !== "" ? (
          <button
            type="button"
            aria-label="Clear search"
            onClick={() => {
              setQuery("");
              inputRef.current?.focus();
            }}
            className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
          >
            <Icon icon={Cancel01Icon} aria-hidden="true" className="size-3.5" />
          </button>
        ) : (
          <button
            type="button"
            aria-label="Close search"
            onClick={() => onOpenChange(false)}
            className="hidden shrink-0 rounded-md border border-border/80 px-1.5 py-0.5 font-sans text-sm leading-none text-muted-foreground transition-colors hover:bg-accent hover:text-foreground sm:inline-flex"
          >
            Esc
          </button>
        )}
      </div>

      {/* Body: left results list + right fixed-box content preview pane */}
      <div className="flex min-h-0 flex-1 overflow-hidden">
        <div
          ref={listboxRef}
          id={listboxId}
          role="listbox"
          aria-label="Search results"
          data-scrollable
          className="min-h-0 min-w-0 flex-1 overflow-y-auto overscroll-none px-2 py-2"
        >
          {sections.map((section, sectionIdx) => (
            <div key={section.id} role="group" aria-label={section.label} className={sectionIdx > 0 ? "mt-2" : ""}>
              <div className="px-2.5 pb-1 pt-1 text-sm font-medium text-muted-foreground">{section.label}</div>
              <div className="space-y-0.5">
                {section.items.map((item) => {
                  const idx = runningIndex++;
                  const isSelected = idx === activeIndex;
                  const timestamp = item.ts ? formatSearchTimestamp(item.ts) : null;
                  return (
                    <button
                      key={item.key}
                      id={`${listboxId}-opt-${idx}`}
                      ref={(el) => {
                        optionRefs.current[idx] = el;
                      }}
                      type="button"
                      role="option"
                      aria-selected={isSelected}
                      aria-current={item.active ? "page" : undefined}
                      onMouseMove={() => {
                        if (activeIndex !== idx) setActiveIndex(idx);
                      }}
                      onClick={item.onSelect}
                      className={`flex w-full items-center gap-2.5 rounded-lg px-2.5 py-2 text-left text-sm outline-none transition-colors ${
                        isSelected ? "bg-accent text-accent-foreground" : "text-foreground hover:bg-accent/60"
                      }`}
                    >
                      <Icon
                        icon={item.icon}
                        aria-hidden="true"
                        className={`size-4 shrink-0 ${isSelected ? "text-foreground" : "text-muted-foreground"}`}
                      />
                      <FadeText
                        className={`min-w-0 flex-1 ${
                          item.untitled ? "text-muted-foreground" : isSelected ? "font-medium" : ""
                        }`}
                      >
                        {item.title}
                      </FadeText>
                      {item.projectBadge && (
                        <Icon
                          icon={Folder01Icon}
                          aria-label="Project chat"
                          className="size-3.5 shrink-0 text-muted-foreground"
                        />
                      )}
                      {item.archivedBadge && (
                        <Icon
                          icon={Archive02Icon}
                          aria-label="Archived"
                          className="size-3.5 shrink-0 text-muted-foreground"
                        />
                      )}
                      {item.shortcut && (
                        <kbd className="shrink-0 whitespace-nowrap font-sans text-sm text-muted-foreground">
                          {item.shortcut}
                        </kbd>
                      )}
                      {!item.shortcut && item.subtitle && (
                        <FadeText className="max-w-[38%] shrink-0 text-sm text-muted-foreground">
                          {item.subtitle}
                        </FadeText>
                      )}
                      {!item.shortcut && !item.subtitle && timestamp && (
                        <time
                          dateTime={item.ts}
                          title={timestamp.full}
                          className="shrink-0 whitespace-nowrap text-sm text-muted-foreground"
                        >
                          {timestamp.label}
                        </time>
                      )}
                    </button>
                  );
                })}
              </div>
            </div>
          ))}

          {searching && flatItems.length === 0 && (
            <div
              className="flex items-center justify-center gap-2 px-4 py-10 text-sm text-muted-foreground"
              role="status"
            >
              <Spinner aria-hidden="true" className="size-4" />
              <span>Searching…</span>
            </div>
          )}

          {!searching && normalizedQuery !== "" && flatItems.length === 0 && (
            <div className="px-4 py-10 text-center text-sm text-muted-foreground">
              No matching results for “{trimmedQuery}”.
            </div>
          )}

          {!searching && normalizedQuery === "" && flatItems.length === 0 && (
            <div className="px-4 py-10 text-center text-sm text-muted-foreground">
              Type to search across chats, channels, tasks, boards, agents, spaces, projects, apps, routines, skills, and connections.
            </div>
          )}
        </div>

        {/* Right-side content preview pane — fixed share of modal, never resizes dialog */}
        <aside
          aria-label="Result preview"
          className="hidden min-h-0 w-[46%] shrink-0 flex-col overflow-hidden border-l border-foreground/[0.07] bg-muted/15 sm:flex"
        >
          {activeItem ? (
            <>
              <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden">
                <div
                  ref={previewScrollRef}
                  data-scrollable
                  onScroll={updatePreviewOverflow}
                  className="min-h-0 flex-1 overflow-y-auto overscroll-none px-4 py-3.5"
                >
                  <div className="flex items-center gap-2 text-sm text-muted-foreground">
                    <Icon icon={activeItem.icon} aria-hidden="true" className="size-3.5 shrink-0" />
                    <FadeText className="min-w-0 flex-1">{activeItem.previewKindLabel ?? "Result"}</FadeText>
                    {activeTimestamp && (
                      <time
                        dateTime={activeItem.ts}
                        title={activeTimestamp.full}
                        className="shrink-0 whitespace-nowrap text-sm text-muted-foreground"
                      >
                        {activeTimestamp.label}
                      </time>
                    )}
                  </div>
                  <div className="mt-1.5 text-sm font-semibold text-foreground">{activeItem.title}</div>
                  {activeItem.subtitle && (
                    <div className="mt-0.5 text-sm text-muted-foreground">{activeItem.subtitle}</div>
                  )}
                  {activePreviewParagraphs.length > 0 ? (
                    <div className="mt-3 space-y-2.5 text-sm leading-relaxed text-foreground/90">
                      {activeItem.previewFromLatest && (
                        <div className="text-sm font-medium text-muted-foreground">Latest messages</div>
                      )}
                      {activePreviewParagraphs.map((para, i) => (
                        <p key={i} className="whitespace-pre-wrap break-words">
                          {activeItem.previewFromLatest ? para : highlightMatches(para, trimmedQuery)}
                        </p>
                      ))}
                    </div>
                  ) : (
                    <p className="mt-3 text-sm text-muted-foreground">
                      {activeItem.section === "chats" && normalizedQuery !== ""
                        ? "No messages in this thread yet."
                        : activeItem.section === "actions"
                          ? "Press Enter to run this action."
                          : "Press Enter to open."}
                    </p>
                  )}
                </div>
                {/* Subtle bottom overflow shading when preview extends below the box */}
                <div
                  aria-hidden="true"
                  data-preview-overflow-fade={previewHasMore ? "true" : undefined}
                  className={`pointer-events-none absolute inset-x-0 bottom-0 h-8 transition-opacity duration-150 ${
                    previewHasMore ? "opacity-100" : "opacity-0"
                  }`}
                  style={{
                    background:
                      "linear-gradient(to top, color-mix(in srgb, var(--card) 75%, transparent) 0%, color-mix(in srgb, var(--card) 28%, transparent) 55%, transparent 100%)",
                  }}
                />
              </div>
              <div className="flex shrink-0 items-center justify-between border-t border-foreground/[0.07] px-4 py-2">
                <button
                  type="button"
                  onClick={activeItem.onSelect}
                  className="inline-flex items-center gap-1.5 text-sm text-muted-foreground transition-colors hover:text-foreground"
                >
                  <Icon icon={CornerDownLeftIcon} aria-hidden="true" className="size-3.5 shrink-0" />
                  <span>{activeItem.actionLabel ?? "Open"}</span>
                </button>
              </div>
            </>
          ) : (
            <div className="flex flex-1 items-center justify-center px-4 text-center text-sm text-muted-foreground">
              {searching ? "Searching…" : "Select a result to preview."}
            </div>
          )}
        </aside>
      </div>

      {/* Bottom category filter bar */}
      <div
        role="tablist"
        aria-label="Filter search results"
        data-scrollable
        className="flex shrink-0 items-center gap-1 overflow-x-auto border-t border-border/70 px-3 py-2"
      >
        {FILTER_TABS.map((spec) => {
          const selected = tab === spec.id;
          const badge = tabBadgeCount(spec);
          return (
            <button
              key={spec.id}
              type="button"
              role="tab"
              aria-selected={selected}
              onClick={() => {
                setTab(spec.id);
                inputRef.current?.focus();
              }}
              className={`inline-flex shrink-0 items-center gap-1.5 rounded-md px-2.5 py-1 text-sm transition-colors outline-none focus-visible:ring-1 focus-visible:ring-ring ${
                selected
                  ? "bg-accent font-medium text-foreground"
                  : "text-muted-foreground hover:bg-accent/50 hover:text-foreground"
              }`}
            >
              <span>{spec.label}</span>
              {badge !== null && <span className="text-sm text-muted-foreground">{badge}</span>}
            </button>
          );
        })}
      </div>
    </div>
  );
}
