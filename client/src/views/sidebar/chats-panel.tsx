import { memo, useEffect, useRef, useState, type DragEvent, type ReactNode } from "react";
import {
  Add01Icon,
  ArrowRight01Icon,
  Delete02Icon,
  Folder01Icon,
  HashtagIcon,
  LockIcon,
  MoreVerticalIcon,
  PencilEdit01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import {
  type ContextMenuPoint,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  PointerContextMenu,
} from "@guild/ui/components/dropdown-menu";
import { Select, SelectContent, SelectItem, SelectTrigger } from "@guild/ui/components/select";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import type { ChatSummary } from "../../lib/api/chats";
import type { ChannelSummary } from "../../lib/api/channels";
import type { Project } from "../../lib/api/projects";
import {
  assignChatToFolder,
  createChatFolder,
  deleteChatFolder,
  migrateProjectsToFolders,
  renameChatFolder,
  startNewChatInFolder,
  toggleChatFolderCollapsed,
  useWorkingFolders,
} from "../../lib/working-folders";
import { navigateInternalGuildPath } from "../markdown";
import { projectsStore } from "../thread/chat-stores";
import {
  byRecentActivity,
  chatActivityMs,
  PROJECT_PAGE_INITIAL,
  PROJECT_PAGE_STEP,
  RECENT_PAGE_INITIAL,
  RECENT_PAGE_STEP,
  type PickedProject,
  type SidebarGrouping,
} from "../projects/projects";
import { MoveToProjectDialog } from "../projects/CreateProjectDialog";
import { ChatListItem, ProjectHeader } from "./rows";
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
import { FadeText } from "@guild/ui/components/fade-text";

function ChatSection({
  label,
  open,
  onToggle,
  onLabelClick,
  active,
  action,
  dropTarget,
  onDragOver,
  onDrop,
  children,
}: {
  label: string;
  open: boolean;
  onToggle: () => void;
  onLabelClick?: () => void;
  active?: boolean;
  action?: ReactNode;
  dropTarget?: boolean;
  onDragOver?: (event: DragEvent<HTMLElement>) => void;
  onDrop?: (event: DragEvent<HTMLElement>) => void;
  children: ReactNode;
}) {
  return (
    <section aria-label={label} className="space-y-0.5 pb-3" onDragOver={onDragOver} onDrop={onDrop}>
      <div
        className={`flex h-7 items-center rounded-md px-2 pointer-coarse:h-9 ${active ? "bg-sidebar-accent" : ""} ${dropTarget ? "ring-1 ring-inset ring-ring/60" : ""}`}
      >
        {onLabelClick ? (
          <div className="flex h-full min-w-0 flex-1 items-center gap-2.5">
            <button
              type="button"
              aria-expanded={open}
              aria-label={open ? `Collapse ${label}` : `Expand ${label}`}
              onClick={onToggle}
              className="inline-flex h-full w-4 shrink-0 items-center justify-center text-muted-foreground transition-colors hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring"
            >
              <Icon
                icon={ArrowRight01Icon}
                aria-hidden="true"
                className={`size-3.5 shrink-0 transition-transform ${open ? "rotate-90" : ""}`}
              />
            </button>
            <button
              type="button"
              onClick={onLabelClick}
              aria-current={active ? "page" : undefined}
              className={`flex h-full min-w-0 flex-1 items-center text-left text-xs font-medium transition-colors hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring ${
                active ? "text-sidebar-foreground" : "text-muted-foreground"
              }`}
            >
              <FadeText className="whitespace-nowrap">{label}</FadeText>
            </button>
          </div>
        ) : (
          <button
            type="button"
            aria-expanded={open}
            onClick={onToggle}
            className="flex h-full min-w-0 flex-1 items-center gap-2.5 text-left text-xs font-medium text-muted-foreground transition-colors hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring"
          >
            <span className="inline-flex w-4 shrink-0 items-center justify-center">
              <Icon
                icon={ArrowRight01Icon}
                aria-hidden="true"
                className={`size-3.5 shrink-0 transition-transform ${open ? "rotate-90" : ""}`}
              />
            </span>
            <FadeText className="whitespace-nowrap">{label}</FadeText>
          </button>
        )}
        {action && <div className="-mr-1 flex shrink-0 items-center">{action}</div>}
      </div>
      {open && children}
    </section>
  );
}

export type ChatsPanelMode = "all" | "chats" | "channels" | "projects";

export const ChatsPanel = memo(function ChatsPanel({
  mode = "all",
  grouping,
  historyFilter,
  onHistoryFilter,
  projects = null,
  archivedProjects,
  projectId,
  channels,
  channelId = null,
  channelsPageActive = false,
  onOpenChannel,
  onOpenChannelsHome,
  onNewChannel,
  onNewChat,
  onNewChatInProject,
  onNewProject,
  onOpenProject,
  onOpenProjectsDirectory,
  projectsPageActive,
  onRenameProject,
  onArchiveProject,
  onUnarchiveProject,
  onPinChat,
  onReorderPin,
  onPinProject,
  loadingChats,
  chatId,
  archivedChats,
  onOpenChat,
  onRenameChat,
  onArchiveChat,
  onUnarchiveChat,
  onDeleteChat,
  onMoveChatToProject,
  hasMoreRecent = false,
  loadingMoreRecent = false,
  recentPageFailed = false,
  onLoadMoreRecent,
  hasMoreProject,
  loadingMoreProject,
  projectPageFailed,
  onLoadMoreProject,
  hasMoreArchived = false,
  loadingMoreArchived = false,
  onLoadMoreArchived,
}: {
  mode?: ChatsPanelMode;
  grouping: SidebarGrouping;
  historyFilter?: "chats" | "tasks";
  onHistoryFilter?: (filter: "chats" | "tasks" | null) => void;
  projects?: Project[] | null;
  archivedProjects?: Project[] | null;
  projectId?: string | null;
  channels?: ChannelSummary[] | null;
  channelId?: string | null;
  channelsPageActive?: boolean;
  onOpenChannel?: (id: string) => void;
  onOpenChannelsHome?: () => void;
  onNewChannel?: () => void;
  onNewChat?: () => void;
  onNewChatInProject?: (project: PickedProject) => void;
  onNewProject?: () => void;
  onOpenProject?: (id: string) => void;
  onOpenProjectsDirectory?: () => void;
  projectsPageActive?: boolean;
  onRenameProject?: (id: string, name: string) => void;
  onArchiveProject?: (id: string) => void;
  onUnarchiveProject?: (id: string) => void;
  onReorderPin?: (id: string, anchorId: string, after: boolean) => void;
  onPinChat?: (id: string, pinned: boolean) => void;
  onPinProject?: (id: string, pinned: boolean) => void;
  /** True while the chat list is still loading (skeleton rows). */
  loadingChats: boolean;
  chatId: string | null;
  /** Archived section: the rows and their restore action. */
  archivedChats?: ChatSummary[] | null;
  onOpenChat: (id: string) => void;
  onRenameChat?: (id: string, title: string) => void;
  onArchiveChat?: (id: string) => void;
  onUnarchiveChat?: (id: string) => void;
  onDeleteChat?: (id: string) => void;
  onMoveChatToProject?: (id: string, projectId: string | null) => Promise<void> | void;
  hasMoreRecent?: boolean;
  loadingMoreRecent?: boolean;
  /** The last automatic or manual recent page request failed; wait for a retry. */
  recentPageFailed?: boolean;
  onLoadMoreRecent?: () => void;
  hasMoreProject?: (projectId: string) => boolean;
  loadingMoreProject?: (projectId: string) => boolean;
  /** The last page request for a project failed; wait for a retry. */
  projectPageFailed?: (projectId: string) => boolean;
  onLoadMoreProject?: (projectId: string) => void;
  hasMoreArchived?: boolean;
  loadingMoreArchived?: boolean;
  onLoadMoreArchived?: () => void;
}) {
  const [sections, setSections] = useState({
    pinned: true,
    projects: true,
    channels: true,
    recent: true,
    archived: false,
  });
  const [expanded, setExpanded] = useState<Record<string, boolean>>({});
  const [moveTarget, setMoveTarget] = useState<{ id: string; title: string; projectId: string | null } | null>(null);
  const [limits, setLimits] = useState<Record<string, number>>({});
  const [deleteTarget, setDeleteTarget] = useState<{ id: string; title: string } | null>(null);

  const [dragged, setDragged] = useState<{ id: string; kind: "chat" | "project"; pinned: boolean } | null>(null);
  const [dropHint, setDropHint] = useState<{ id: string; after: boolean } | null>(null);

  const finishDrag = () => {
    setDragged(null);
    setDropHint(null);
  };
  const isCoarsePointer =
    typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? window.matchMedia("(pointer: coarse)").matches
      : false;
  const dragProps = (id: string, kind: "chat" | "project", pinned: boolean) =>
    isCoarsePointer
      ? undefined
      : {
          draggable: true,
          onDragStart: (event: DragEvent<HTMLElement>) => {
            event.stopPropagation();
            event.dataTransfer.setData("application/x-guild-sidebar-row", id);
            event.dataTransfer.effectAllowed = pinned ? "move" : "copy";
            setDragged({ id, kind, pinned });
          },
          onDragEnd: finishDrag,
        };
  const allowDrop = (event: DragEvent<HTMLElement>) => {
    if (!dragged || !event.dataTransfer.types.includes("application/x-guild-sidebar-row")) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = dragged.pinned ? "move" : "copy";
  };

  const activeProject = projects?.find((project) => project.id === projectId);
  const archivedProject = archivedProjects?.find((project) => project.id === projectId);
  const activeSection = archivedProject ? "archived" : activeProject?.pinned_at ? "pinned" : "projects";
  const hasProject = Boolean(activeProject || archivedProject);
  const activeProjectHeader = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!projectId || !hasProject) return;
    if (chatId !== null) {
      // Auto-expand the project whose thread is currently open so the active thread is visible in the tree.
      setExpanded((current) => (current[projectId] ? current : { ...current, [projectId]: true }));
      return;
    }
    if (!archivedProject && !activeProject?.pinned_at) return;
    setExpanded((current) => ({ ...current, [projectId]: true }));
    setSections((current) => ({ ...current, [activeSection]: true }));
    const frame = requestAnimationFrame(() => activeProjectHeader.current?.scrollIntoView?.({ block: "nearest" }));
    return () => cancelAnimationFrame(frame);
  }, [projectId, chatId, activeSection, hasProject, archivedProject, activeProject?.pinned_at]);

  const toggleSection = (section: keyof typeof sections) =>
    setSections((current) => ({ ...current, [section]: !current[section] }));
  const archivedProjectIds = new Set(archivedProjects?.map((project) => project.id));
  const activeProjectIds = new Set(projects?.map((project) => project.id));
  // Collaborators' private chats whose Project was archived by its owner or had access revoked
  // retain their project_id while disappearing from active and archived Project lists. Keep them
  // reachable and paginated under Chats without leaking inaccessible Project metadata.
  const orphanedProjectEntries =
    projects === null
      ? []
      : Object.entries(grouping.chatsByProject).filter(
          ([id]) => !activeProjectIds.has(id) && !archivedProjectIds.has(id),
        );
  const orphanedProjectChats = orphanedProjectEntries.flatMap(([, chats]) => chats);
  const orphanedProjectChatIds = new Set(orphanedProjectChats.map((chat) => chat.id));
  const recentProjectIds = [
    ...(projects?.map((project) => project.id) ?? []),
    ...orphanedProjectEntries.map(([id]) => id),
  ];
  const recentProjectIdsWithMore = recentProjectIds.filter((id) => Boolean(hasMoreProject?.(id)));
  const hasMoreRecentProjects = recentProjectIdsWithMore.length > 0;
  const loadingMoreRecentProjects = recentProjectIds.some((id) => Boolean(loadingMoreProject?.(id)));
  const allLiveChats = [
    ...grouping.visible,
    ...orphanedProjectChats,
    ...Object.entries(grouping.chatsByProject).flatMap(([id, chats]) => (activeProjectIds.has(id) ? chats : [])),
  ].sort(byRecentActivity);
  // All live chats (ungrouped, active project, and orphaned project) appear in "Chats"
  // sorted by recent activity; active project threads also remain grouped under "Projects",
  // and pinned items also appear as shortcuts under "Pinned".
  const recent = allLiveChats;
  const { folders: userFolders, scopeKey: workingFoldersScopeKey } = useWorkingFolders();
  const storeProjects = projectsStore.use();
  const migrationProjects = projects ?? storeProjects;
  useEffect(() => {
    if (workingFoldersScopeKey === null || migrationProjects === null || loadingChats) return;
    migrateProjectsToFolders(migrationProjects, allLiveChats);
  }, [workingFoldersScopeKey, migrationProjects, loadingChats, allLiveChats]);
  const [creatingFolder, setCreatingFolder] = useState(false);
  const [newFolderName, setNewFolderName] = useState("");
  const [renamingFolderId, setRenamingFolderId] = useState<string | null>(null);
  const [renameFolderDraft, setRenameFolderDraft] = useState("");
  const [folderContextMenu, setFolderContextMenu] = useState<{ folderId: string; point: ContextMenuPoint } | null>(
    null,
  );
  const [folderDropId, setFolderDropId] = useState<string | null>(null);
  const [foldersOpen, setFoldersOpen] = useState<boolean>(() => {
    try {
      const saved = window.localStorage.getItem("guild:sidebar:folders-open");
      return saved === null ? true : saved === "1";
    } catch {
      return true;
    }
  });
  const toggleFoldersOpen = () => {
    setFoldersOpen((v) => {
      const next = !v;
      try {
        window.localStorage.setItem("guild:sidebar:folders-open", next ? "1" : "0");
      } catch {
        /* ignore storage errors */
      }
      return next;
    });
  };

  const renderChat = (chat: ChatSummary, { restricted = false, showChatIcon = false, showActivity = false } = {}) => {
    const sharedInbox = chat.shared_agent_inbox === true;
    const hideProjectMeta = orphanedProjectChatIds.has(chat.id);
    const currentFolder = userFolders.find((f) => f.chatIds.includes(chat.id)) ?? null;
    return (
      <ChatListItem
        key={chat.id}
        title={chat.title ?? ""}
        showChatIcon={showChatIcon}
        routine={chat.routine?.name}
        scheduledTask={chat.type === "routine"}
        project={hideProjectMeta ? false : Boolean(chat.project_id)}
        projectName={hideProjectMeta ? undefined : chat.project_name}
        lastActivity={showActivity ? (chat.last_activity_at ?? chat.created_at) : undefined}
        hoverActivity={chat.last_activity_at ?? chat.created_at}
        lastMessagePreview={chat.last_message_preview}
        lastMessageRole={chat.last_message_role}
        active={chat.id === chatId}
        status={{
          generating: !!chat.generating,
          working: !!chat.working,
          unread: !!chat.unread && !chat.archived,
          blocked: !!chat.blocked,
        }}
        dragProps={
          !restricted && !chat.archived && !sharedInbox && onPinChat
            ? dragProps(chat.id, "chat", !!chat.pinned_at)
            : undefined
        }
        pinned={!!chat.pinned_at}
        onPin={!restricted && !sharedInbox && onPinChat ? () => onPinChat(chat.id, !chat.pinned_at) : undefined}
        onMoveToProject={
          !chat.archived && !sharedInbox && onMoveChatToProject && projects && projects.length > 0
            ? () => setMoveTarget({ id: chat.id, title: chat.title ?? "", projectId: chat.project_id ?? null })
            : undefined
        }
        folders={!chat.archived && !sharedInbox && userFolders.length > 0 ? userFolders : undefined}
        currentFolderId={currentFolder?.id ?? null}
        onMoveToFolder={
          !chat.archived && !sharedInbox && userFolders.length > 0
            ? (folderId) => assignChatToFolder(chat.id, folderId)
            : undefined
        }
        onClick={() => onOpenChat(chat.id)}
        onRename={!chat.archived && !sharedInbox && onRenameChat ? (title) => onRenameChat(chat.id, title) : undefined}
        archiveLabel={chat.archived ? "Unarchive" : undefined}
        onArchive={
          sharedInbox
            ? undefined
            : chat.archived
              ? onUnarchiveChat && (() => onUnarchiveChat(chat.id))
              : onArchiveChat && (() => onArchiveChat(chat.id))
        }
        onDelete={
          onDeleteChat && !sharedInbox ? () => setDeleteTarget({ id: chat.id, title: chat.title ?? "" }) : undefined
        }
      />
    );
  };

  const renderProject = (project: Project, archived = false) => {
    const chats = grouping.chatsByProject[project.id] ?? [];
    const history = archived
      ? [...chats, ...(archivedChats ?? []).filter((chat) => chat.project_id === project.id)].sort(byRecentActivity)
      : chats;
    const open = !!expanded[project.id];
    const activeIndex = open && projectId === project.id ? history.findIndex((chat) => chat.id === chatId) : -1;
    const limit = Math.max(limits[project.id] ?? PROJECT_PAGE_INITIAL, activeIndex + 1);
    const isOwner = project.access_level === undefined || project.access_level === "owner";
    const canEdit = isOwner || project.access_level === "edit";
    return (
      <div key={project.id}>
        <div ref={projectId === project.id ? activeProjectHeader : undefined}>
          <ProjectHeader
            name={project.name}
            status={{
              generating: chats.some((chat) => !!chat.generating),
              working: chats.some((chat) => !!chat.working),
              unread: chats.some((chat) => !!chat.unread),
              blocked: chats.some((chat) => !!chat.blocked),
            }}
            open={open}
            active={chatId === null && projectId === project.id}
            onToggle={() => setExpanded((current) => ({ ...current, [project.id]: !open }))}
            onOpenProject={
              !archived && onOpenProject
                ? () => {
                    setExpanded((current) => (current[project.id] ? current : { ...current, [project.id]: true }));
                    onOpenProject(project.id);
                  }
                : undefined
            }
            onRename={canEdit && onRenameProject ? (name) => onRenameProject(project.id, name) : undefined}
            onArchive={isOwner ? () => (archived ? onUnarchiveProject : onArchiveProject)?.(project.id) : undefined}
            archiveLabel={archived ? "Unarchive" : undefined}
            dragProps={
              isOwner && !archived && onPinProject ? dragProps(project.id, "project", !!project.pinned_at) : undefined
            }
            pinned={!!project.pinned_at}
            onPin={
              isOwner && !archived && onPinProject ? () => onPinProject(project.id, !project.pinned_at) : undefined
            }
            onNewChat={!archived && onNewChatInProject ? () => onNewChatInProject(project) : undefined}
          />
        </div>
        {open && (
          <div className="ml-3.5 mt-0.5 space-y-0.5 border-l border-foreground/[0.08] pl-2.5 pb-1">
            {loadingChats && <SkeletonRows rows={2} className="[&>div]:h-8 [&>div]:px-2" />}
            {history.slice(0, limit).map((chat) => renderChat(chat, { restricted: archived }))}
            {!loadingChats && history.length === 0 && (
              <p className="px-2 py-1 text-sm text-muted-foreground">No chats yet.</p>
            )}
            {(history.length > limit || Boolean(hasMoreProject?.(project.id))) && (
              <button
                type="button"
                disabled={Boolean(loadingMoreProject?.(project.id))}
                onClick={() => {
                  const nextLimit = limit + PROJECT_PAGE_STEP;
                  setLimits((current) => ({ ...current, [project.id]: nextLimit }));
                  if (hasMoreProject?.(project.id)) onLoadMoreProject?.(project.id);
                }}
                className="ml-1 mt-0.5 rounded-md px-2 py-1 text-sm text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-50"
              >
                {loadingMoreProject?.(project.id) ? "Loading…" : "Show more"}
              </button>
            )}
          </div>
        )}
      </div>
    );
  };

  const pins = [
    ...allLiveChats.flatMap((chat) =>
      chat.pinned_at
        ? [
            {
              id: chat.id,
              rank: chat.pin_rank,
              time: chat.pinned_at,
              render: () => renderChat(chat, { showChatIcon: true }),
            },
          ]
        : [],
    ),
    ...(mode === "chats" ? [] : (projects ?? [])).flatMap((project) =>
      project.pinned_at
        ? [{ id: project.id, rank: project.pin_rank, time: project.pinned_at, render: () => renderProject(project) }]
        : [],
    ),
  ].sort(
    (a, b) =>
      (a.rank ?? -1) - (b.rank ?? -1) ||
      b.time.slice(0, -1).localeCompare(a.time.slice(0, -1)) ||
      a.id.localeCompare(b.id),
  );
  const dropOnPinned = (event: DragEvent<HTMLElement>, anchorId = pins[0]?.id, after = false) => {
    if (!dragged || event.dataTransfer.getData("application/x-guild-sidebar-row") !== dragged.id) return;
    event.preventDefault();
    if (dragged.pinned) {
      if (anchorId && anchorId !== dragged.id) onReorderPin?.(dragged.id, anchorId, after);
    } else {
      (dragged.kind === "chat" ? onPinChat : onPinProject)?.(dragged.id, true);
    }
    setSections((current) => ({ ...current, pinned: true }));
    finishDrag();
  };
  const archivedThreads = archivedChats?.filter((chat) => !chat.project_id || !archivedProjectIds.has(chat.project_id));
  const history = recent.filter(
    (chat) => !historyFilter || (chat.type === "routine" || Boolean(chat.routine)) === (historyFilter === "tasks"),
  );
  const activeHistoryIndex = chatId === null ? -1 : history.findIndex((chat) => chat.id === chatId);
  const requestedRecentLimit = limits.recent ?? RECENT_PAGE_INITIAL;
  const recentLimit = Math.max(requestedRecentLimit, activeHistoryIndex + 1);
  const displayedChats = history.slice(0, recentLimit);
  // The cutoff follows the explicit page size, not a selected deep chat that
  // expanded the rendered slice. One page of automatic loading stays bounded.
  const chronologicalCutoff = history[Math.min(requestedRecentLimit, history.length) - 1];

  // Before merging scopes, extend every truncated scope whose oldest loaded row
  // is newer than the visible cutoff. Its missing rows can still belong in
  // the visible chronological head. Pinned and generating rows are always sent
  // by the server, so they do not mark the pagination frontier. A failed page
  // waits for a user retry instead of retrying on every loading-state render.
  useEffect(() => {
    if (mode === "channels" || mode === "projects") return;
    if (loadingChats || !sections.recent || !chronologicalCutoff) return;
    const cutoffMs = chatActivityMs(chronologicalCutoff);
    const scopeNeedsRows = (chats: ChatSummary[]) => {
      let oldest: ChatSummary | undefined;
      for (const chat of chats) {
        if (chat.pinned_at || chat.generating) continue;
        if (!oldest || chatActivityMs(chat) < chatActivityMs(oldest)) oldest = chat;
      }
      return !oldest || chatActivityMs(oldest) > cutoffMs;
    };
    if (
      hasMoreRecent &&
      !loadingMoreRecent &&
      !recentPageFailed &&
      onLoadMoreRecent &&
      scopeNeedsRows(grouping.visible)
    ) {
      onLoadMoreRecent();
    }
    for (const pid of recentProjectIdsWithMore) {
      if (loadingMoreProject?.(pid) || projectPageFailed?.(pid) || !onLoadMoreProject) continue;
      if (scopeNeedsRows(grouping.chatsByProject[pid] ?? [])) onLoadMoreProject(pid);
    }
  }, [
    loadingChats,
    sections.recent,
    chronologicalCutoff,
    hasMoreRecent,
    loadingMoreRecent,
    recentPageFailed,
    onLoadMoreRecent,
    recentProjectIdsWithMore,
    loadingMoreProject,
    projectPageFailed,
    onLoadMoreProject,
    grouping,
    mode,
  ]);

  const activeChannels = (channels ?? []).filter((c) => !c.archived);
  const renderChannelRow = (channel: ChannelSummary) => {
    const isActive = channel.id === channelId;
    const hasUnread = !isActive && channel.unread_count > 0;
    return (
      <button
        key={channel.id}
        type="button"
        aria-current={isActive ? "page" : undefined}
        onClick={() => onOpenChannel?.(channel.id)}
        className={`flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-sm transition-colors pointer-coarse:h-10 ${
          isActive
            ? "bg-sidebar-accent font-medium text-sidebar-foreground"
            : hasUnread
              ? "font-semibold text-sidebar-foreground hover:bg-sidebar-accent"
              : "text-sidebar-foreground/80 hover:bg-sidebar-accent hover:text-sidebar-foreground"
        }`}
      >
        <Icon
          icon={channel.visibility === "private" ? LockIcon : HashtagIcon}
          className="size-3.5 shrink-0 text-muted-foreground"
          aria-hidden="true"
        />
        <FadeText className="min-w-0 flex-1 whitespace-nowrap">{channel.name}</FadeText>
        {hasUnread && (
          <span className="flex shrink-0 items-center gap-1.5">
            <span className="size-1.5 rounded-full bg-blue-500" aria-hidden="true" />
            <span className="text-xs font-medium tabular-nums text-muted-foreground">{channel.unread_count}</span>
          </span>
        )}
      </button>
    );
  };

  if (mode === "channels") {
    return (
      <div className="flex min-h-0 w-full flex-1 flex-col text-sm">
        <div className="space-y-0.5 px-2 py-2">
          {channels === null && <SkeletonRows rows={3} className="[&>div]:h-8 [&>div]:px-2" />}
          {channels !== null && channels !== undefined && activeChannels.length === 0 && (
            <p className="px-2 py-1.5 text-sm text-muted-foreground">No channels yet.</p>
          )}
          {activeChannels.map(renderChannelRow)}
        </div>
      </div>
    );
  }

  const showPinned = mode === "all" || mode === "chats";
  const showChannels = mode === "all" && (channels !== undefined || onNewChannel !== undefined);
  const showProjects = mode === "all" || mode === "projects";
  const showChats = mode === "all" || mode === "chats";
  const showArchivedProjects = mode === "all" || mode === "projects";
  const showArchivedChats = mode === "all" || mode === "chats";
  const showArchivedSection =
    mode === "all" || mode === "chats" || (mode === "projects" && Boolean(archivedProjects?.length));

  return (
    <div className="flex min-h-0 w-full flex-1 flex-col text-sm">
      <div className={mode === "all" ? "px-2" : "px-2 pt-2"}>
        {showPinned && (pins.length > 0 || dragged !== null) && (
          <ChatSection
            label="Pinned"
            open={sections.pinned}
            dropTarget={!!dragged && !dropHint}
            onToggle={() => toggleSection("pinned")}
            onDragOver={(event) => {
              allowDrop(event);
              if (dropHint) setDropHint(null);
            }}
            onDrop={dropOnPinned}
          >
            {pins.map((pin) => (
              <div
                key={pin.id}
                className="relative"
                onDragOver={(event) => {
                  if (!dragged?.pinned || dragged.id === pin.id || !onReorderPin) return;
                  event.stopPropagation();
                  allowDrop(event);
                  const bounds = event.currentTarget.getBoundingClientRect();
                  const after = event.clientY >= bounds.top + bounds.height / 2;
                  if (dropHint?.id !== pin.id || dropHint.after !== after) setDropHint({ id: pin.id, after });
                }}
                onDragLeave={(event) => {
                  if (!(event.relatedTarget instanceof Node) || !event.currentTarget.contains(event.relatedTarget)) {
                    setDropHint(null);
                  }
                }}
                onDrop={(event) => {
                  if (!dragged?.pinned) return;
                  event.stopPropagation();
                  dropOnPinned(event, pin.id, dropHint?.id === pin.id && dropHint.after);
                }}
              >
                {dropHint?.id === pin.id && (
                  <div
                    className={`pointer-events-none absolute inset-x-1 z-20 h-0.5 rounded bg-ring ${dropHint.after ? "bottom-0" : "top-0"}`}
                  />
                )}
                {pin.render()}
              </div>
            ))}
          </ChatSection>
        )}
        {mode === "chats" && (
          <ChatSection
            label="Folders"
            open={foldersOpen}
            onToggle={toggleFoldersOpen}
            action={
              <button
                type="button"
                onClick={() => {
                  setCreatingFolder((v) => !v);
                  setNewFolderName("");
                }}
                aria-label="New folder"
                title="New folder"
                className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground pointer-coarse:size-8"
              >
                <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
              </button>
            }
          >
            {creatingFolder && (
              <form
                onSubmit={(e) => {
                  e.preventDefault();
                  const name = newFolderName.trim();
                  if (!name) return;
                  createChatFolder(name);
                  setNewFolderName("");
                  setCreatingFolder(false);
                }}
                className="flex items-center gap-1 px-2 py-1"
              >
                <Icon icon={Folder01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                <input
                  type="text"
                  autoFocus
                  value={newFolderName}
                  onChange={(e) => setNewFolderName(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Escape") {
                      setCreatingFolder(false);
                      setNewFolderName("");
                    }
                  }}
                  placeholder="Folder name…"
                  className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground placeholder:text-muted-foreground/60 shadow-none outline-none"
                />
              </form>
            )}
            {userFolders.map((folder) => {
              const folderChats = allLiveChats.filter((c) => folder.chatIds.includes(c.id));
              const isDrop = folderDropId === folder.id;
              const isRenaming = renamingFolderId === folder.id;
              const commitFolderRename = () => {
                const trimmed = renameFolderDraft.trim();
                if (trimmed && trimmed !== folder.name) {
                  renameChatFolder(folder.id, trimmed);
                }
                setRenamingFolderId(null);
              };
              const openNewChatInThisFolder = () => {
                startNewChatInFolder(folder.id);
                if (onNewChat) {
                  onNewChat();
                } else {
                  navigateInternalGuildPath("/chats/new");
                }
              };
              const folderMenuItems = (
                <>
                  <DropdownMenuItem onSelect={openNewChatInThisFolder}>
                    <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                    New chat
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    onSelect={() => {
                      setRenamingFolderId(folder.id);
                      setRenameFolderDraft(folder.name);
                    }}
                  >
                    <Icon icon={PencilEdit01Icon} className="size-3.5" aria-hidden="true" />
                    Rename
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    className="text-destructive focus:text-destructive"
                    onSelect={() => deleteChatFolder(folder.id)}
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                    Delete
                  </DropdownMenuItem>
                </>
              );
              return (
                <div
                  key={folder.id}
                  onDragOver={(e) => {
                    if (dragged?.kind === "chat") {
                      e.preventDefault();
                      setFolderDropId(folder.id);
                    }
                  }}
                  onDragLeave={() => {
                    if (folderDropId === folder.id) setFolderDropId(null);
                  }}
                  onDrop={(e) => {
                    if (dragged?.kind === "chat") {
                      e.preventDefault();
                      assignChatToFolder(dragged.id, folder.id);
                      setFolderDropId(null);
                    }
                  }}
                  className={`rounded-md ${isDrop ? "ring-1 ring-inset ring-ring/60" : ""}`}
                >
                  {isRenaming ? (
                    <div className="flex h-8 items-center gap-1.5 rounded-md px-2">
                      <Icon
                        icon={Folder01Icon}
                        className="size-3.5 shrink-0 text-muted-foreground"
                        aria-hidden="true"
                      />
                      <input
                        type="text"
                        autoFocus
                        value={renameFolderDraft}
                        onFocus={(e) => e.currentTarget.select()}
                        onChange={(e) => setRenameFolderDraft(e.target.value)}
                        onBlur={commitFolderRename}
                        onKeyDown={(e) => {
                          e.stopPropagation();
                          if (e.key === "Enter") {
                            e.preventDefault();
                            commitFolderRename();
                          } else if (e.key === "Escape") {
                            e.preventDefault();
                            setRenamingFolderId(null);
                          }
                        }}
                        aria-label={`Rename folder ${folder.name}`}
                        className="min-w-0 flex-1 border-0 bg-transparent text-sm text-foreground shadow-none outline-none"
                      />
                    </div>
                  ) : (
                    <div
                      onContextMenu={(e) => {
                        e.preventDefault();
                        setFolderContextMenu({ folderId: folder.id, point: { x: e.clientX, y: e.clientY } });
                      }}
                      className="group/cf flex h-8 items-center gap-1 rounded-md px-2 hover:bg-sidebar-accent/60"
                    >
                      <button
                        type="button"
                        onClick={() => toggleChatFolderCollapsed(folder.id)}
                        className="flex min-w-0 flex-1 items-center gap-2 text-left text-sm text-sidebar-foreground/90"
                      >
                        <Icon
                          icon={ArrowRight01Icon}
                          className={`size-3 shrink-0 text-muted-foreground transition-transform ${
                            folder.collapsed ? "" : "rotate-90"
                          }`}
                          aria-hidden="true"
                        />
                        <Icon
                          icon={Folder01Icon}
                          className="size-3.5 shrink-0 text-muted-foreground"
                          aria-hidden="true"
                        />
                        <FadeText className="min-w-0 flex-1 text-sm">{folder.name}</FadeText>
                      </button>
                      <button
                        type="button"
                        title={`New chat in ${folder.name}`}
                        aria-label={`New chat in ${folder.name}`}
                        onClick={openNewChatInThisFolder}
                        className="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground opacity-0 transition-opacity hover:text-sidebar-foreground focus-visible:opacity-100 group-hover/cf:opacity-100"
                      >
                        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                      </button>
                      <DropdownMenu modal={false}>
                        <DropdownMenuTrigger asChild>
                          <button
                            type="button"
                            title={`Folder actions for ${folder.name}`}
                            aria-label={`Folder actions for ${folder.name}`}
                            className="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground opacity-0 transition-opacity hover:text-sidebar-foreground focus-visible:opacity-100 data-[state=open]:opacity-100 group-hover/cf:opacity-100 pointer-coarse:opacity-100"
                          >
                            <Icon icon={MoreVerticalIcon} className="size-3.5" aria-hidden="true" />
                          </button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end" className="min-w-36">
                          {folderMenuItems}
                        </DropdownMenuContent>
                      </DropdownMenu>
                      <PointerContextMenu
                        point={folderContextMenu?.folderId === folder.id ? folderContextMenu.point : null}
                        onClose={() => setFolderContextMenu(null)}
                        className="min-w-36"
                      >
                        {folderMenuItems}
                      </PointerContextMenu>
                    </div>
                  )}
                  {!folder.collapsed && folderChats.length > 0 && (
                    <div className="ml-3.5 mt-0.5 space-y-0.5 border-l border-foreground/[0.08] pl-2.5 pb-1">
                      {folderChats.map((chat) => renderChat(chat))}
                    </div>
                  )}
                </div>
              );
            })}
            {userFolders.length === 0 && !creatingFolder && (
              <p className="px-2 py-0.5 text-xs text-muted-foreground/70">Click + to group chats into folders.</p>
            )}
          </ChatSection>
        )}
        {showChannels && (
          <ChatSection
            label="Channels"
            open={sections.channels}
            onToggle={() => toggleSection("channels")}
            onLabelClick={onOpenChannelsHome}
            active={channelsPageActive}
            action={
              onNewChannel && (
                <button
                  type="button"
                  onClick={onNewChannel}
                  aria-label="New channel"
                  title="New channel"
                  className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground pointer-coarse:size-8"
                >
                  <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                </button>
              )
            }
          >
            {channels === null && <SkeletonRows rows={2} className="[&>div]:h-8 [&>div]:px-2" />}
            {channels !== null && channels !== undefined && activeChannels.length === 0 && (
              <p className="px-2 py-1 text-sm text-muted-foreground">No channels yet.</p>
            )}
            {activeChannels.map(renderChannelRow)}
          </ChatSection>
        )}
        {showProjects &&
          (mode === "projects" ? (
            <section aria-label="Projects" className="space-y-0.5 pb-3">
              <div
                className={`flex h-7 items-center rounded-md px-2 pointer-coarse:h-9 ${projectsPageActive ? "bg-sidebar-accent" : ""}`}
              >
                {onOpenProjectsDirectory ? (
                  <button
                    type="button"
                    onClick={onOpenProjectsDirectory}
                    aria-current={projectsPageActive ? "page" : undefined}
                    className={`flex h-full min-w-0 flex-1 items-center text-left text-xs font-medium outline-none transition-colors hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring ${
                      projectsPageActive ? "text-sidebar-foreground" : "text-muted-foreground"
                    }`}
                  >
                    <FadeText className="whitespace-nowrap">Projects</FadeText>
                  </button>
                ) : (
                  <span className="flex h-full min-w-0 flex-1 items-center text-xs font-medium text-muted-foreground">
                    <FadeText className="whitespace-nowrap">Projects</FadeText>
                  </span>
                )}
                {onNewProject && (
                  <div className="-mr-1 flex shrink-0 items-center">
                    <button
                      type="button"
                      onClick={onNewProject}
                      aria-label="New project"
                      title="New project"
                      className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground outline-none transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring pointer-coarse:size-8"
                    >
                      <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                    </button>
                  </div>
                )}
              </div>
              {projects === null && <SkeletonRows rows={3} className="[&>div]:h-8 [&>div]:px-2" />}
              {projects !== null && projects.length === 0 && (
                <p className="px-2 py-1 text-sm text-muted-foreground">No projects yet.</p>
              )}
              {(projects ?? []).map((project) => renderProject(project))}
            </section>
          ) : (
            <ChatSection
              label="Projects"
              open={sections.projects}
              onToggle={() => toggleSection("projects")}
              onLabelClick={onOpenProjectsDirectory}
              active={projectsPageActive}
              action={
                onNewProject && (
                  <button
                    type="button"
                    onClick={onNewProject}
                    aria-label="New project"
                    title="New project"
                    className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground pointer-coarse:size-8"
                  >
                    <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                  </button>
                )
              }
            >
              {projects === null && <SkeletonRows rows={3} className="[&>div]:h-8 [&>div]:px-2" />}
              {projects !== null && projects.length === 0 && (
                <p className="px-2 py-1 text-sm text-muted-foreground">No projects yet.</p>
              )}
              {(projects ?? []).map((project) => renderProject(project))}
            </ChatSection>
          ))}
        {showChats &&
          (mode === "chats" ? (
            <div className="space-y-0.5 pb-3 pt-1">
              {loadingChats && <SkeletonRows rows={5} className="[&>div]:h-8 [&>div]:px-2" />}
              {!loadingChats && displayedChats.map((chat) => renderChat(chat))}
              {!loadingChats && (history.length > recentLimit || hasMoreRecent || hasMoreRecentProjects) && (
                <button
                  type="button"
                  disabled={loadingMoreRecent || loadingMoreRecentProjects}
                  onClick={() => {
                    const nextLimit = recentLimit + RECENT_PAGE_STEP;
                    setLimits((current) => ({ ...current, recent: nextLimit }));
                    if (hasMoreRecent) onLoadMoreRecent?.();
                    for (const pid of recentProjectIdsWithMore) onLoadMoreProject?.(pid);
                  }}
                  className="ml-1.5 mt-1 rounded-md px-2 py-1 text-sm text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-50"
                >
                  {loadingMoreRecent || loadingMoreRecentProjects ? "Loading…" : "Show more"}
                </button>
              )}
              {!loadingChats && history.length === 0 && (
                <p className="px-2 py-1.5 text-muted-foreground">No conversations yet.</p>
              )}
            </div>
          ) : (
            <ChatSection
              label={historyFilter === "chats" ? "Chats" : historyFilter === "tasks" ? "Tasks" : "Chats"}
              open={sections.recent}
              onToggle={() => toggleSection("recent")}
              action={
                onHistoryFilter && (
                  <Select
                    value={historyFilter ?? "all"}
                    onValueChange={(value) => {
                      onHistoryFilter(value === "chats" || value === "tasks" ? value : null);
                    }}
                  >
                    <SelectTrigger
                      aria-label="Filter history"
                      className="size-7 shrink-0 justify-center border-0 bg-transparent p-0 text-muted-foreground shadow-none hover:bg-sidebar-accent hover:text-sidebar-foreground pointer-coarse:size-8"
                    />
                    <SelectContent>
                      <SelectItem value="all" className="text-sm">
                        Chats and tasks
                      </SelectItem>
                      <SelectItem value="chats" className="text-sm">
                        Chats
                      </SelectItem>
                      <SelectItem value="tasks" className="text-sm">
                        Tasks
                      </SelectItem>
                    </SelectContent>
                  </Select>
                )
              }
            >
              {loadingChats && <SkeletonRows rows={5} className="[&>div]:h-8 [&>div]:px-2" />}
              {!loadingChats && displayedChats.map((chat) => renderChat(chat))}
              {!loadingChats && (history.length > recentLimit || hasMoreRecent || hasMoreRecentProjects) && (
                <button
                  type="button"
                  disabled={loadingMoreRecent || loadingMoreRecentProjects}
                  onClick={() => {
                    const nextLimit = recentLimit + RECENT_PAGE_STEP;
                    setLimits((current) => ({ ...current, recent: nextLimit }));
                    if (hasMoreRecent) onLoadMoreRecent?.();
                    for (const pid of recentProjectIdsWithMore) onLoadMoreProject?.(pid);
                  }}
                  className="ml-1.5 mt-1 rounded-md px-2 py-1 text-sm text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-50"
                >
                  {loadingMoreRecent || loadingMoreRecentProjects ? "Loading…" : "Show more"}
                </button>
              )}
              {!loadingChats && history.length === 0 && (
                <p className="px-2 py-1.5 text-muted-foreground">No conversations yet.</p>
              )}
            </ChatSection>
          ))}
        {showArchivedSection && (
          <ChatSection label="Archived" open={sections.archived} onToggle={() => toggleSection("archived")}>
            {!(showArchivedProjects && archivedProjects?.length) && !(showArchivedChats && archivedThreads?.length) && (
              <p className="px-2 py-1.5 text-sm text-muted-foreground">Nothing archived yet.</p>
            )}
            {showArchivedProjects && !!archivedProjects?.length && (
              <div role="group" aria-label="Archived projects" className="space-y-0.5">
                {showArchivedChats && <p className="px-2 py-1 text-sm text-muted-foreground">Projects</p>}
                {archivedProjects.map((project) => renderProject(project, true))}
              </div>
            )}
            {showArchivedChats && !!archivedThreads?.length && (
              <div role="group" aria-label="Archived chats" className="space-y-0.5">
                {showArchivedProjects && <p className="px-2 py-1 text-sm text-muted-foreground">Chats</p>}
                {archivedThreads.map((chat) => renderChat(chat, { restricted: true }))}
              </div>
            )}
            {showArchivedChats && hasMoreArchived && (
              <button
                type="button"
                disabled={loadingMoreArchived}
                onClick={() => onLoadMoreArchived?.()}
                className="ml-1.5 mt-1 rounded-md px-2 py-1 text-sm text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-50"
              >
                {loadingMoreArchived ? "Loading…" : "Show more"}
              </button>
            )}
          </ChatSection>
        )}
      </div>
      <AlertDialog open={deleteTarget !== null} onOpenChange={() => setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete “{deleteTarget?.title || "this thread"}”?</AlertDialogTitle>
            <AlertDialogDescription>
              The thread leaves your lists and its runs stop. Its transcript is kept. This cannot be undone in the app.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              onClick={() => {
                const target = deleteTarget;
                setDeleteTarget(null);
                if (target) onDeleteChat?.(target.id);
              }}
            >
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
      {onMoveChatToProject && (
        <MoveToProjectDialog
          open={moveTarget !== null}
          onOpenChange={(open) => !open && setMoveTarget(null)}
          chatTitle={moveTarget?.title ?? ""}
          currentProjectId={moveTarget?.projectId ?? null}
          projects={projects ?? []}
          onSelect={async (nextProjectId) => {
            if (!moveTarget) return;
            await onMoveChatToProject(moveTarget.id, nextProjectId);
          }}
        />
      )}
    </div>
  );
});
