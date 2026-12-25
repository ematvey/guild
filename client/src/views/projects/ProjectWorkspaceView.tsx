// Unified full-width Project view for BOTH `/project/<id>` (Chats tab) and
// `/project/<id>/workspace[/folder/<fid>|/doc/<did>]` (Workspace tab), shared
// across all projects (cloud-only and paired-machine alike).
// Keeps one rock-steady h-11 full-width chrome header (project identity,
// Chats | Workspace tabs, + New chat) so switching tabs never shifts layout.
import { useCallback, useMemo, useEffect, useState } from "react";
import {
  Add01Icon,
  ArrowLeft01Icon,
  BubbleChatIcon,
  Cancel01Icon,
  CloudIcon,
  Folder01Icon,
  Layers01Icon,
  Search01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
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
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Skeleton, SkeletonRows } from "@guild/ui/components/skeleton";
import { ensureProjectSpace } from "../../lib/api/projects";
import { useMachines } from "../../lib/machines-store";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { ChatListItem } from "../sidebar/rows";
import { SpaceWorkspace, SpaceWorkspaceSkeleton, type SpaceWorkspaceNavigateTarget } from "../spaces/SpacesPage";
import type { SpacesRoute } from "../spaces/spaces-route";
import { archivedProjectsStore, projectsStore, useSidebarRows } from "../thread/chat-stores";
import { useChatActions } from "../thread/hooks/use-chat-actions";
import type { ProjectWorkspaceRoute } from "../thread/route";
import { byRecentActivity, type PickedProject } from "./projects";

export interface ProjectWorkspaceViewProps {
  projectId: string;
  activeTab: "chats" | "workspace";
  workspace: ProjectWorkspaceRoute | null;
  chatId?: string | null;
  onNavigateWorkspace: (next: ProjectWorkspaceRoute, opts?: { replace?: boolean }) => void;
  onNavigateProjectWorkspace?: (
    targetProjectId: string,
    next: ProjectWorkspaceRoute,
    opts?: { replace?: boolean },
  ) => void;
  onNavigateSpace?: (next: SpacesRoute, opts?: { replace?: boolean }) => void;
  onOpenChats: (projectId: string) => void;
  onOpenWorkspace: (projectId: string) => void;
  onOpenChat: (chatId: string) => void;
  onNewChat: (project: PickedProject) => void;
  onBackToProjects?: () => void;
  onOpenChatDeleted?: () => void;
}

export function ProjectWorkspaceView({
  projectId,
  activeTab,
  workspace,
  chatId = null,
  onNavigateWorkspace,
  onNavigateProjectWorkspace,
  onNavigateSpace,
  onOpenChats,
  onOpenWorkspace,
  onOpenChat,
  onNewChat,
  onBackToProjects,
  onOpenChatDeleted,
}: ProjectWorkspaceViewProps) {
  const projects = projectsStore.use();
  const archivedProjects = archivedProjectsStore.use();
  const machines = useMachines();
  const { chats, grouping, archivedRows } = useSidebarRows();
  const { pinChat, renameChat, archiveChat, unarchiveChat, deleteChat } = useChatActions();

  const activeProject = projects?.find((p) => p.id === projectId);
  const archivedProject = archivedProjects?.find((p) => p.id === projectId);
  const project = activeProject ?? archivedProject ?? null;
  const isArchived = Boolean(archivedProject && !activeProject);

  const [chatQuery, setChatQuery] = useState("");
  const [deleteTarget, setDeleteTarget] = useState<{ id: string; title: string } | null>(null);
  const [provisionedSpaceId, setProvisionedSpaceId] = useState<string | null>(null);
  const [provisionError, setProvisionError] = useState<string | null>(null);
  const [retryToken, setRetryToken] = useState(0);

  // Reset local state when switching projects.
  useEffect(() => {
    setChatQuery("");
    setDeleteTarget(null);
    setProvisionedSpaceId(null);
    setProvisionError(null);
  }, [projectId]);

  const effectiveSpaceId = project?.space_id || provisionedSpaceId;

  // Older paired-machine projects created before project workspaces may not yet
  // have a linked Space; provision it automatically when the Workspace tab opens.
  useEffect(() => {
    if (activeTab !== "workspace" || !project || effectiveSpaceId) return;
    let cancelled = false;
    setProvisionError(null);
    void ensureProjectSpace(project.id)
      .then((res) => {
        if (cancelled) return;
        setProvisionedSpaceId(res.space_id);
      })
      .catch((err) => {
        if (cancelled) return;
        setProvisionError(err instanceof Error ? err.message : "Could not initialize project workspace");
      });
    return () => {
      cancelled = true;
    };
  }, [activeTab, project?.id, effectiveSpaceId, retryToken]);

  const projectChats = useMemo(() => {
    if (!project) return [];
    return [
      ...(grouping.chatsByProject[project.id] ?? []),
      ...(archivedRows ?? []).filter((chat) => chat.project_id === project.id),
    ].sort(byRecentActivity);
  }, [project, grouping.chatsByProject, archivedRows]);

  const filteredChats = useMemo(() => {
    const q = chatQuery.trim().toLowerCase();
    if (!q) return projectChats;
    return projectChats.filter((chat) => (chat.title ?? "New chat").toLowerCase().includes(q));
  }, [projectChats, chatQuery]);

  const handleWorkspaceNavigate = useCallback(
    (next: SpaceWorkspaceNavigateTarget, opts?: { replace?: boolean }) => {
      const nextShowDeleted = next.showDeleted !== undefined ? next.showDeleted : Boolean(workspace?.showDeleted);
      const patch: ProjectWorkspaceRoute = {};
      if (next.docId) {
        patch.docId = next.docId;
        if (next.versionId) patch.versionId = next.versionId;
        if (next.mode === "edit") patch.mode = "edit";
        if (typeof next.chunk === "number") patch.chunk = next.chunk;
        if (typeof next.page === "number") patch.page = next.page;
        if (next.panel) patch.panel = next.panel;
      } else if (next.folderId) {
        patch.folderId = next.folderId;
      }
      if (nextShowDeleted) {
        patch.showDeleted = true;
      }

      if (next.spaceId && effectiveSpaceId && next.spaceId !== effectiveSpaceId) {
        const otherProject =
          projects?.find((p) => p.space_id === next.spaceId) ??
          archivedProjects?.find((p) => p.space_id === next.spaceId) ??
          null;
        if (otherProject && onNavigateProjectWorkspace) {
          onNavigateProjectWorkspace(otherProject.id, patch, opts);
          return;
        }
        if (onNavigateSpace) {
          onNavigateSpace({ spaceId: next.spaceId, ...patch }, opts);
          return;
        }
      }

      onNavigateWorkspace(patch, opts);
    },
    [
      archivedProjects,
      effectiveSpaceId,
      onNavigateProjectWorkspace,
      onNavigateSpace,
      onNavigateWorkspace,
      projects,
      workspace?.showDeleted,
    ],
  );

  if (projects === null) {
    return (
      <div className="flex min-h-0 min-w-0 flex-1 flex-col bg-background">
        <div
          {...titleBarDragDeep}
          className={`flex ${TOP_ROW} shrink-0 items-center justify-between gap-3 px-3 sm:px-4 ${CAPTION_BUTTONS_INSET}`}
        >
          <Skeleton className="h-4 w-36" />
        </div>
        {activeTab === "workspace" ? (
          <SpaceWorkspaceSkeleton surface="project" hasOpenDoc={Boolean(workspace?.docId)} />
        ) : (
          <div className="mx-auto w-full max-w-5xl px-4 py-6 sm:px-8 sm:py-8">
            <SkeletonRows rows={4} className="[&>div]:h-10 [&>div]:px-2" />
          </div>
        )}
      </div>
    );
  }

  if (!project) {
    return (
      <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-6 text-center">
        <p className="text-sm text-muted-foreground">This project is unavailable.</p>
        {onBackToProjects && (
          <Button variant="outline" size="sm" onClick={onBackToProjects}>
            Back to Projects
          </Button>
        )}
      </div>
    );
  }

  const isCloudOnly = !project.machine_id;
  const machine = project.machine_id ? machines?.find((m) => m.machine_id === project.machine_id) : undefined;
  const machineLabel = project.machine_id ? (machine?.name ?? project.machine_label) : null;
  const pickedProject: PickedProject = {
    id: project.id,
    name: project.name,
    machine_label: project.machine_label,
    folder: project.folder || undefined,
  };

  return (
    <div className="relative flex min-h-0 min-w-0 flex-1 flex-col bg-background">
      {/* Unified full-width Project top bar shared identically across Chats & Workspace */}
      <div
        {...titleBarDragDeep}
        className={`${activeTab === "chats" ? "guild-liquid-glass-header" : "relative z-10 bg-background"} flex ${TOP_ROW} shrink-0 items-center justify-between gap-3 px-3 sm:px-4 ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 flex-1 items-center gap-2">
          {onBackToProjects && (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="-ml-1 size-7 shrink-0 text-muted-foreground hover:text-foreground"
              onClick={onBackToProjects}
              aria-label="Back to Projects"
              title="Back to Projects"
            >
              <Icon icon={ArrowLeft01Icon} className="size-4" aria-hidden="true" />
            </Button>
          )}
          <Icon icon={Folder01Icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
          <FadeText as="h1" className="max-w-56 text-sm font-semibold text-foreground" fadeWidth={16}>
            {project.name}
          </FadeText>
          {isCloudOnly ? (
            <span className="inline-flex shrink-0 items-center gap-1 text-sm text-muted-foreground">
              <Icon icon={CloudIcon} className="size-3.5 shrink-0" aria-hidden="true" />
              <span>Cloud</span>
            </span>
          ) : (
            (machineLabel || project.folder) && (
              <span
                className="hidden min-w-0 items-center gap-2.5 text-sm text-muted-foreground md:flex"
                title={project.folder || machineLabel || undefined}
              >
                {machineLabel && (
                  <span className="inline-flex shrink-0 items-center gap-1.5">
                    {machines && (
                      <span
                        role="img"
                        aria-label={machine?.connected ? "Online" : "Offline"}
                        className={`size-1.5 shrink-0 rounded-full ${machine?.connected ? "bg-emerald-500" : "bg-muted-foreground/40"}`}
                      />
                    )}
                    <span>{machineLabel}</span>
                  </span>
                )}
                {project.folder && (
                  <FadeText className="max-w-64 font-mono text-sm" fadeWidth={14}>
                    {project.folder}
                  </FadeText>
                )}
              </span>
            )
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2">
          <div
            role="tablist"
            aria-label="Project view"
            className="inline-flex items-center rounded-lg bg-secondary/70 p-0.5 text-sm"
          >
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === "chats"}
              aria-current={activeTab === "chats" ? "page" : undefined}
              onClick={() => {
                if (activeTab !== "chats") onOpenChats(project.id);
              }}
              className={`inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 font-medium transition-colors ${
                activeTab === "chats"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <Icon icon={BubbleChatIcon} className="size-3.5" aria-hidden="true" />
              <span>Chats</span>
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === "workspace"}
              aria-current={activeTab === "workspace" ? "page" : undefined}
              onClick={() => {
                if (activeTab !== "workspace") onOpenWorkspace(project.id);
              }}
              className={`inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 font-medium transition-colors ${
                activeTab === "workspace"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <Icon icon={Layers01Icon} className="size-3.5" aria-hidden="true" />
              <span>Workspace</span>
            </button>
          </div>

          {!isArchived && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="h-7 gap-1 px-2.5 text-sm"
              onClick={() => onNewChat(pickedProject)}
            >
              <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
              <span className="hidden sm:inline">New chat</span>
            </Button>
          )}
        </div>
      </div>

      {/* Main full-width content surface */}
      {activeTab === "chats" ? (
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
          <div className="mx-auto w-full max-w-5xl px-4 pb-8 pt-20 sm:px-8">
            {projectChats.length > 0 && (
              <div className="mb-4 flex items-center gap-2 border-b border-border/60 pb-2">
                <Icon icon={Search01Icon} className="size-3.5 shrink-0 text-muted-foreground/70" aria-hidden="true" />
                <input
                  type="text"
                  value={chatQuery}
                  onChange={(e) => setChatQuery(e.target.value)}
                  placeholder="Filter project chats…"
                  aria-label="Filter project chats"
                  className="guild-plain-input min-w-0 flex-1 bg-transparent text-sm text-foreground placeholder:text-muted-foreground/60"
                />
                {chatQuery && (
                  <button
                    type="button"
                    onClick={() => setChatQuery("")}
                    aria-label="Clear filter"
                    className="inline-flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
                  >
                    <Icon icon={Cancel01Icon} className="size-3.5" />
                  </button>
                )}
              </div>
            )}

            {chats === null ? (
              <SkeletonRows rows={4} className="[&>div]:h-10 [&>div]:px-2" />
            ) : filteredChats.length > 0 ? (
              <div className="space-y-1">
                {filteredChats.map((chat) => {
                  const sharedInbox = chat.shared_agent_inbox === true;
                  return (
                    <ChatListItem
                      key={chat.id}
                      title={chat.title ?? ""}
                      routine={chat.routine?.name}
                      scheduledTask={chat.type === "routine"}
                      lastActivity={chat.last_activity_at ?? chat.created_at}
                      active={chat.id === chatId}
                      status={{
                        generating: !!chat.generating,
                        working: !!chat.working,
                        unread: !!chat.unread && !chat.archived,
                        blocked: !!chat.blocked,
                      }}
                      pinned={!!chat.pinned_at}
                      onPin={
                        !isArchived && !chat.archived && !sharedInbox
                          ? () => pinChat(chat.id, !chat.pinned_at)
                          : undefined
                      }
                      onClick={() => onOpenChat(chat.id)}
                      onRename={!chat.archived && !sharedInbox ? (title) => void renameChat(chat.id, title) : undefined}
                      archiveLabel={chat.archived ? "Unarchive" : undefined}
                      onArchive={
                        sharedInbox
                          ? undefined
                          : chat.archived
                            ? () => void unarchiveChat(chat.id)
                            : () => void archiveChat(chat.id)
                      }
                      onDelete={
                        !sharedInbox ? () => setDeleteTarget({ id: chat.id, title: chat.title ?? "" }) : undefined
                      }
                    />
                  );
                })}
              </div>
            ) : projectChats.length > 0 ? (
              <p className="py-12 text-center text-sm text-muted-foreground">No chats matching “{chatQuery}”.</p>
            ) : (
              <div className="flex flex-col items-center justify-center rounded-2xl border border-dashed border-border/80 bg-muted/15 px-6 py-16 text-center">
                <div className="mb-3 flex size-10 items-center justify-center rounded-xl border border-border bg-background text-muted-foreground">
                  <Icon icon={BubbleChatIcon} className="size-4" aria-hidden="true" />
                </div>
                <p className="text-sm font-medium text-foreground">No chats in {project.name} yet</p>
                <p className="mt-1 max-w-md text-sm text-muted-foreground">
                  {isCloudOnly
                    ? "Start a conversation here — agents automatically search and can write to this project's workspace."
                    : "Start a conversation bound to this folder and project workspace."}
                </p>
                {!isArchived && (
                  <Button type="button" size="sm" className="mt-4 gap-1.5" onClick={() => onNewChat(pickedProject)}>
                    <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                    New chat
                  </Button>
                )}
              </div>
            )}
          </div>
        </div>
      ) : (
        <div className="flex min-h-0 min-w-0 flex-1 flex-col">
          {effectiveSpaceId ? (
            <SpaceWorkspace
              surface="project"
              spaceId={effectiveSpaceId}
              projectTitle={project.name}
              folderId={workspace?.folderId ?? null}
              docId={workspace?.docId ?? null}
              versionId={workspace?.versionId ?? null}
              mode={workspace?.mode}
              chunk={workspace?.chunk}
              page={workspace?.page}
              panel={workspace?.panel}
              showDeleted={Boolean(workspace?.showDeleted)}
              onNavigate={handleWorkspaceNavigate}
            />
          ) : provisionError ? (
            <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-6 text-center">
              <p className="text-sm text-destructive">{provisionError}</p>
              <Button variant="outline" size="sm" onClick={() => setRetryToken((n) => n + 1)}>
                Retry
              </Button>
            </div>
          ) : (
            <SpaceWorkspaceSkeleton surface="project" hasOpenDoc={Boolean(workspace?.docId)} />
          )}
        </div>
      )}

      <AlertDialog open={deleteTarget !== null} onOpenChange={(next) => !next && setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete chat?</AlertDialogTitle>
            <AlertDialogDescription>
              {deleteTarget?.title
                ? `“${deleteTarget.title}” and its messages will be permanently removed.`
                : "This chat and its messages will be permanently removed."}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              onClick={() => {
                if (!deleteTarget) return;
                const id = deleteTarget.id;
                setDeleteTarget(null);
                void deleteChat(id);
                if (chatId === id) onOpenChatDeleted?.();
              }}
            >
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
