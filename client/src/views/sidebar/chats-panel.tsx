import { memo, useEffect, useRef, useState, type DragEvent, type ReactNode } from "react";
import { CaretRight, Cloud, Stack, Chat, Plus } from "@phosphor-icons/react";
import { Button } from "@guild/ui/components/button";
import { Select, SelectContent, SelectItem, SelectTrigger } from "@guild/ui/components/select";
import { PageHeader } from "../../components/page-header";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import type { ChatSummary } from "../../lib/api/chats";
import type { Project } from "../../lib/api/projects";
import type { MachineInfo } from "../../lib/api/machines";
import {
  byRecentActivity,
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
        className={`flex h-8 items-center rounded-md px-2 pointer-coarse:h-9 ${active ? "bg-sidebar-accent" : ""} ${dropTarget ? "ring-1 ring-inset ring-ring/60" : ""}`}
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
              <CaretRight
                aria-hidden="true"
                className={`size-3.5 shrink-0 transition-transform ${open ? "rotate-90" : ""}`}
              />
            </button>
            <button
              type="button"
              onClick={onLabelClick}
              aria-current={active ? "page" : undefined}
              className={`flex h-full min-w-0 flex-1 items-center text-left text-sm font-medium tracking-wide transition-colors hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring ${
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
            className="flex h-full min-w-0 flex-1 items-center gap-2.5 text-left text-sm font-medium tracking-wide text-muted-foreground transition-colors hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring"
          >
            <span className="inline-flex w-4 shrink-0 items-center justify-center">
              <CaretRight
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

export const ChatsPanel = memo(function ChatsPanel({
  grouping,
  mode = "history",
  historyFilter,
  onHistoryFilter,
  projects = null,
  archivedProjects,
  machines,
  projectId,
  onNewChatInProject,
  onNewProject,
  onOpenProject,
  onOpenProjectsDirectory,
  projectsPageActive,
  onOpenProjectWorkspace,
  onBackToProjects,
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
  onLoadMoreRecent,
  hasMoreProject,
  loadingMoreProject,
  onLoadMoreProject,
  hasMoreArchived = false,
  loadingMoreArchived = false,
  onLoadMoreArchived,
}: {
  grouping: SidebarGrouping;
  mode?: "history" | "projects";
  historyFilter?: "chats" | "tasks";
  onHistoryFilter?: (filter: "chats" | "tasks" | null) => void;
  projects?: Project[] | null;
  archivedProjects?: Project[] | null;
  machines?: MachineInfo[] | null;
  projectId?: string | null;
  onNewChatInProject?: (project: PickedProject) => void;
  onNewProject?: () => void;
  onOpenProject?: (id: string) => void;
  onOpenProjectsDirectory?: () => void;
  projectsPageActive?: boolean;
  onOpenProjectWorkspace?: (id: string) => void;
  onBackToProjects?: () => void;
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
  onLoadMoreRecent?: () => void;
  hasMoreProject?: (projectId: string) => boolean;
  loadingMoreProject?: (projectId: string) => boolean;
  onLoadMoreProject?: (projectId: string) => void;
  hasMoreArchived?: boolean;
  loadingMoreArchived?: boolean;
  onLoadMoreArchived?: () => void;
}) {
  const [sections, setSections] = useState({ pinned: true, projects: true, recent: true, archived: false });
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
  const dragProps = (id: string, kind: "chat" | "project", pinned: boolean) => ({
    draggable: true,
    onDragStart: (event: DragEvent<HTMLElement>) => {
      event.stopPropagation();
      event.dataTransfer.setData("application/x-guild-sidebar-row", id);
      event.dataTransfer.effectAllowed = pinned ? "move" : "copy";
      setDragged({ id, kind, pinned });
    },
    onDragEnd: finishDrag,
  });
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
  const allLiveChats = [
    ...grouping.visible,
    ...Object.entries(grouping.chatsByProject).flatMap(([id, chats]) => (activeProjectIds.has(id) ? chats : [])),
  ].sort(byRecentActivity);
  // Ungrouped chats live under "Chats"; project threads live under their project in the "Projects" tree.
  const recent = grouping.visible;
  const renderChat = (chat: ChatSummary, { restricted = false, showChatIcon = false, showActivity = false } = {}) => {
    const sharedInbox = chat.shared_agent_inbox === true;
    return (
      <ChatListItem
        key={chat.id}
        title={chat.title ?? ""}
        showChatIcon={showChatIcon}
        routine={chat.routine?.name}
        scheduledTask={chat.type === "routine"}
        project={mode !== "projects" && Boolean(chat.project_id)}
        projectName={chat.project_name}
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
    const machine = project.machine_id ? machines?.find((item) => item.machine_id === project.machine_id) : undefined;
    const isOwner = project.access_level === undefined || project.access_level === "owner";
    const canEdit = isOwner || project.access_level === "edit";
    return (
      <div key={project.id}>
        <div ref={projectId === project.id ? activeProjectHeader : undefined}>
          <ProjectHeader
            name={project.name}
            folder={project.folder}
            createdAt={project.created_at}
            shared={project.shared}
            shareSummary={project.share_summary}
            docCount={project.doc_count}
            machine={
              project.machine_id
                ? { name: machine?.name ?? project.machine_label, online: machine?.connected }
                : undefined
            }
            status={{
              generating: chats.some((chat) => !!chat.generating),
              working: chats.some((chat) => !!chat.working),
              unread: chats.some((chat) => !!chat.unread),
              blocked: chats.some((chat) => !!chat.blocked),
            }}
            open={mode === "projects" ? undefined : open}
            active={mode !== "projects" && chatId === null && projectId === project.id}
            onToggle={() => {
              if (mode === "projects") onOpenProject?.(project.id);
              else setExpanded((current) => ({ ...current, [project.id]: !open }));
            }}
            onOpenProject={
              mode !== "projects" && !archived && onOpenProject ? () => onOpenProject(project.id) : undefined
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
            onOpenWorkspace={onOpenProjectWorkspace ? () => onOpenProjectWorkspace(project.id) : undefined}
          />
        </div>
        {open && mode !== "projects" && (
          <div className="ml-3.5 mt-0.5 space-y-0.5 border-l border-foreground/[0.08] pl-2.5 pb-1">
            {loadingChats && <SkeletonRows rows={2} className="[&>div]:h-8 [&>div]:px-2" />}
            {history.slice(0, limit).map((chat) => renderChat(chat, { restricted: archived }))}
            {!loadingChats && history.length === 0 && (
              <p className="px-2 py-1 text-sm text-muted-foreground">No chats yet.</p>
            )}
            {(history.length > limit || (!archived && Boolean(hasMoreProject?.(project.id)))) && (
              <button
                type="button"
                disabled={!archived && Boolean(loadingMoreProject?.(project.id))}
                onClick={() => {
                  const nextLimit = limit + PROJECT_PAGE_STEP;
                  setLimits((current) => ({ ...current, [project.id]: nextLimit }));
                  if (!archived && hasMoreProject?.(project.id) && history.length < nextLimit) {
                    onLoadMoreProject?.(project.id);
                  }
                }}
                className="ml-1 mt-0.5 rounded-md px-2 py-1 text-sm text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-50"
              >
                {!archived && loadingMoreProject?.(project.id) ? "Loading…" : "Show more"}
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
    ...(projects ?? []).flatMap((project) =>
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
  if (mode === "projects") {
    const project = activeProject ?? archivedProject;
    const machine = project?.machine_id ? machines?.find((item) => item.machine_id === project.machine_id) : undefined;
    const machineName = project?.machine_id ? (machine?.name ?? project.machine_label) : null;
    const isCloudProject = Boolean(project && !project.machine_id && !project.folder);
    const projectChats = project
      ? [
          ...(grouping.chatsByProject[project.id] ?? []),
          ...(archivedChats ?? []).filter((chat) => chat.project_id === project.id),
        ].sort(byRecentActivity)
      : [];
    return (
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
        <PageHeader
          variant="work"
          inlineActions
          title={project?.name ?? "Projects"}
          back={projectId ? { label: "Projects", onClick: () => onBackToProjects?.() } : undefined}
          actions={
            project
              ? !archivedProject && (
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label="New chat"
                    title="New chat"
                    onClick={() => onNewChatInProject?.(project)}
                  >
                    <Plus />
                  </Button>
                )
              : !projectId && (
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label="New project"
                    title="New project"
                    onClick={onNewProject}
                  >
                    <Plus />
                  </Button>
                )
          }
        />
        <div className="work-page-content pb-8 pt-3">
          {projectId ? (
            <>
              {project && (
                <div className="mb-4 flex flex-wrap items-center justify-between gap-2">
                  <p className="flex flex-wrap items-baseline gap-x-2 text-muted-foreground">
                    {isCloudProject ? (
                      <span className="inline-flex items-center gap-1.5 text-sm text-muted-foreground">
                        <Cloud className="size-3.5 shrink-0" aria-hidden="true" />
                        <span>Cloud project</span>
                      </span>
                    ) : (
                      <>
                        {machineName && (
                          <span className="inline-flex items-center gap-1.5 font-semibold text-foreground">
                            {machines && (
                              <span
                                role="img"
                                aria-label={machine?.connected ? "Online" : "Offline"}
                                title={machine?.connected ? "Online" : "Offline"}
                                className={`size-2 shrink-0 rounded-full ${machine?.connected ? "bg-emerald-500" : "bg-muted-foreground/40"}`}
                              />
                            )}
                            {machineName}
                          </span>
                        )}
                        {project.folder && <span className="break-all">{project.folder}</span>}
                      </>
                    )}
                  </p>
                  {onOpenProjectWorkspace && (
                    <div
                      role="tablist"
                      aria-label="Project view"
                      className="inline-flex items-center rounded-lg bg-secondary/70 p-0.5 text-sm"
                    >
                      <button
                        type="button"
                        role="tab"
                        aria-selected="true"
                        className="inline-flex items-center gap-1.5 rounded-md bg-background px-2.5 py-1 font-medium text-foreground shadow-xs"
                      >
                        <Chat className="size-3.5" aria-hidden="true" />
                        <span>Chats</span>
                      </button>
                      <button
                        type="button"
                        role="tab"
                        aria-selected="false"
                        onClick={() => onOpenProjectWorkspace(project.id)}
                        className="inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 font-medium text-muted-foreground transition-colors hover:text-foreground"
                      >
                        <Stack className="size-3.5" aria-hidden="true" />
                        <span>Workspace</span>
                      </button>
                    </div>
                  )}
                </div>
              )}
              {projects === null || loadingChats ? (
                <SkeletonRows rows={3} />
              ) : !project ? (
                <p className="text-muted-foreground">This project is unavailable.</p>
              ) : projectChats.length === 0 ? (
                <p className="text-muted-foreground">No chats yet.</p>
              ) : (
                <section aria-label="Project chats" className="divide-y divide-border border-y border-border">
                  {projectChats.map((chat) => renderChat(chat, { restricted: chat.archived, showActivity: true }))}
                </section>
              )}
            </>
          ) : (
            <section aria-label="Projects" className="divide-y divide-border border-y border-border">
              {projects === null && <SkeletonRows rows={3} />}
              {projects?.map((item) => renderProject(item))}
              {projects?.length === 0 && <p className="py-4 text-muted-foreground">No projects yet.</p>}
            </section>
          )}
        </div>
      </div>
    );
  }
  const history = recent.filter(
    (chat) => !historyFilter || (chat.type === "routine" || Boolean(chat.routine)) === (historyFilter === "tasks"),
  );
  const activeHistoryIndex = chatId === null ? -1 : history.findIndex((chat) => chat.id === chatId);
  const recentLimit = Math.max(limits.recent ?? RECENT_PAGE_INITIAL, activeHistoryIndex + 1);
  const unpinnedProjects = (projects ?? []).filter((project) => !project.pinned_at);
  return (
    <div className="flex min-h-0 w-full flex-1 flex-col text-sm">
      <div className="px-2">
        {(pins.length > 0 || dragged !== null) && (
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
                <Plus className="size-3.5" aria-hidden="true" />
              </button>
            )
          }
        >
          {projects === null && <SkeletonRows rows={3} className="[&>div]:h-8 [&>div]:px-2" />}
          {projects !== null && unpinnedProjects.length === 0 && (
            <p className="px-2 py-1 text-sm text-muted-foreground">
              {pins.some((p) => projects.some((pr) => pr.id === p.id)) ? "All projects are pinned." : "No projects yet."}
            </p>
          )}
          {unpinnedProjects.map((project) => renderProject(project))}
        </ChatSection>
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
          {!loadingChats && history.slice(0, recentLimit).map((chat) => renderChat(chat))}
          {!loadingChats && (history.length > recentLimit || hasMoreRecent) && (
            <button
              type="button"
              disabled={loadingMoreRecent}
              onClick={() => {
                const nextLimit = recentLimit + RECENT_PAGE_STEP;
                setLimits((current) => ({ ...current, recent: nextLimit }));
                if (hasMoreRecent && history.length < nextLimit) {
                  onLoadMoreRecent?.();
                }
              }}
              className="ml-1.5 mt-1 rounded-md px-2 py-1 text-sm text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-50"
            >
              {loadingMoreRecent ? "Loading…" : "Show more"}
            </button>
          )}
          {!loadingChats && history.length === 0 && (
            <p className="px-2 py-1.5 text-muted-foreground">No conversations yet.</p>
          )}
        </ChatSection>
        <ChatSection label="Archived" open={sections.archived} onToggle={() => toggleSection("archived")}>
          {!archivedProjects?.length && !archivedThreads?.length && (
            <p className="px-2 py-1.5 text-sm text-muted-foreground">Nothing archived yet.</p>
          )}
          {!!archivedProjects?.length && (
            <div role="group" aria-label="Archived projects" className="space-y-0.5">
              <p className="px-2 py-1 text-sm text-muted-foreground">Projects</p>
              {archivedProjects.map((project) => renderProject(project, true))}
            </div>
          )}
          {!!archivedThreads?.length && (
            <div role="group" aria-label="Archived chats" className="space-y-0.5">
              <p className="px-2 py-1 text-sm text-muted-foreground">Chats</p>
              {archivedThreads.map((chat) => renderChat(chat, { restricted: true }))}
            </div>
          )}
          {hasMoreArchived && (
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
