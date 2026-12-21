// Project Workspace view (`/project/<id>/workspace[/folder/<fid>|/doc/<did>]`):
// pairs a whisper-quiet project chrome header (project identity, Chats | Workspace
// tab switcher, quick + New chat action) with the shared `<SpaceWorkspace />`
// component backed by the project's linked Space.
import { useCallback, useEffect, useState } from "react";
import { BookOpen, ChevronLeft, Cloud, Folder, MessageSquare, Plus } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
import { ensureProjectSpace } from "../../lib/api/projects";
import { useMachines } from "../../lib/machines-store";
import { SpaceWorkspace } from "../spaces/SpacesPage";
import { archivedProjectsStore, projectsStore } from "../thread/chat-stores";
import type { ProjectWorkspaceRoute } from "../thread/route";
import type { PickedProject } from "./projects";

export interface ProjectWorkspaceViewProps {
  projectId: string;
  workspace: ProjectWorkspaceRoute;
  onNavigate: (next: ProjectWorkspaceRoute, opts?: { replace?: boolean }) => void;
  onOpenChats: (projectId: string) => void;
  onNewChat: (project: PickedProject) => void;
  onBackToProjects?: () => void;
}

export function ProjectWorkspaceView({
  projectId,
  workspace,
  onNavigate,
  onOpenChats,
  onNewChat,
  onBackToProjects,
}: ProjectWorkspaceViewProps) {
  const projects = projectsStore.use();
  const archivedProjects = archivedProjectsStore.use();
  const machines = useMachines();

  const activeProject = projects?.find((p) => p.id === projectId);
  const archivedProject = archivedProjects?.find((p) => p.id === projectId);
  const project = activeProject ?? archivedProject ?? null;
  const isArchived = Boolean(archivedProject && !activeProject);

  const [provisionedSpaceId, setProvisionedSpaceId] = useState<string | null>(null);
  const [provisioning, setProvisioning] = useState(false);
  const [provisionError, setProvisionError] = useState<string | null>(null);
  const [retryToken, setRetryToken] = useState(0);

  // Reset local provisioning state when switching projects.
  useEffect(() => {
    setProvisionedSpaceId(null);
    setProvisioning(false);
    setProvisionError(null);
  }, [projectId]);

  const effectiveSpaceId = project?.space_id || provisionedSpaceId;

  // Older paired-machine projects created before project workspaces may not yet
  // have a linked Space; provision it automatically on first open.
  useEffect(() => {
    if (!project || effectiveSpaceId) return;
    let cancelled = false;
    setProvisioning(true);
    setProvisionError(null);
    void ensureProjectSpace(project.id)
      .then((res) => {
        if (cancelled) return;
        setProvisionedSpaceId(res.space_id);
      })
      .catch((err) => {
        if (cancelled) return;
        setProvisionError(err instanceof Error ? err.message : "Could not initialize project workspace");
      })
      .finally(() => {
        if (!cancelled) setProvisioning(false);
      });
    return () => {
      cancelled = true;
    };
  }, [project?.id, effectiveSpaceId, retryToken]);

  const handleWorkspaceNavigate = useCallback(
    (
      next: {
        folderId?: string | null;
        docId?: string | null;
        versionId?: string | null;
        mode?: "view" | "edit";
        chunk?: number | null;
        page?: number | null;
      },
      opts?: { replace?: boolean },
    ) => {
      const patch: ProjectWorkspaceRoute = {};
      if (next.docId) {
        patch.docId = next.docId;
        if (next.versionId) patch.versionId = next.versionId;
        if (next.mode === "edit") patch.mode = "edit";
        if (typeof next.chunk === "number") patch.chunk = next.chunk;
        if (typeof next.page === "number") patch.page = next.page;
      } else if (next.folderId) {
        patch.folderId = next.folderId;
      }
      onNavigate(patch, opts);
    },
    [onNavigate],
  );

  if (projects === null) {
    return (
      <div className="flex min-h-0 flex-1 items-center justify-center gap-2 text-sm text-muted-foreground">
        <Spinner className="size-4" />
        <span>Loading project…</span>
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

  return (
    <div className="flex min-h-0 min-w-0 flex-1 flex-col bg-background">
      <div className="flex h-11 shrink-0 items-center justify-between gap-3 border-b border-border px-3 sm:px-4">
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
              <ChevronLeft className="size-4" aria-hidden="true" />
            </Button>
          )}
          <Folder className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
          <FadeText as="h1" className="max-w-56 text-sm font-semibold text-foreground" fadeWidth={16}>
            {project.name}
          </FadeText>
          {isCloudOnly ? (
            <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-secondary px-2 py-0.5 text-2xs font-medium text-muted-foreground">
              <Cloud className="size-3 shrink-0" aria-hidden="true" />
              <span>Cloud</span>
            </span>
          ) : (
            (machineLabel || project.folder) && (
              <span
                className="hidden min-w-0 items-center gap-1.5 text-xs text-muted-foreground md:flex"
                title={project.folder || machineLabel || undefined}
              >
                {machineLabel && (
                  <span className="inline-flex shrink-0 items-center gap-1">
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
                {machineLabel && project.folder && <span aria-hidden="true">·</span>}
                {project.folder && (
                  <FadeText className="max-w-48 font-mono text-2xs" fadeWidth={14}>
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
            className="inline-flex items-center rounded-lg bg-secondary/70 p-0.5 text-xs"
          >
            <button
              type="button"
              role="tab"
              aria-selected="false"
              onClick={() => onOpenChats(project.id)}
              className="inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 font-medium text-muted-foreground transition-colors hover:text-foreground"
            >
              <MessageSquare className="size-3.5" aria-hidden="true" />
              <span>Chats</span>
            </button>
            <button
              type="button"
              role="tab"
              aria-selected="true"
              aria-current="page"
              className="inline-flex items-center gap-1.5 rounded-md bg-background px-2.5 py-1 font-medium text-foreground shadow-xs"
            >
              <BookOpen className="size-3.5" aria-hidden="true" />
              <span>Workspace</span>
            </button>
          </div>

          {!isArchived && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="h-7 gap-1 px-2.5 text-xs"
              onClick={() =>
                onNewChat({
                  id: project.id,
                  name: project.name,
                  machine_label: project.machine_label,
                  folder: project.folder || undefined,
                })
              }
            >
              <Plus className="size-3.5" aria-hidden="true" />
              <span className="hidden sm:inline">New chat</span>
            </Button>
          )}
        </div>
      </div>

      <div className="flex min-h-0 min-w-0 flex-1 flex-col">
        {effectiveSpaceId ? (
          <SpaceWorkspace
            surface="project"
            spaceId={effectiveSpaceId}
            projectTitle={project.name}
            folderId={workspace.folderId ?? null}
            docId={workspace.docId ?? null}
            versionId={workspace.versionId ?? null}
            mode={workspace.mode}
            chunk={workspace.chunk}
            page={workspace.page}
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
          <div className="flex min-h-0 flex-1 items-center justify-center gap-2 text-sm text-muted-foreground">
            <Spinner className="size-4" />
            <span>{provisioning ? "Setting up project workspace…" : "Loading workspace…"}</span>
          </div>
        )}
      </div>
    </div>
  );
}
