// Redesigned `/projects` directory page: centered on `--work-column-width`,
// borderless liquid-glass top bar, inline filter + plain underline tabs
// (All / Shared / Archived), and editorial two-line rows grouped into Pinned
// and Active. Responsive across desktop and mobile.
import { useMemo, useState } from "react";
import {
  Add01Icon,
  Archive02Icon,
  Delete02Icon,
  Folder01Icon,
  Link01Icon,
  MoreHorizontalIcon,
  PencilEdit01Icon,
  PinIcon,
  RotateCcwIcon,
  Search01Icon,
  UserMultiple02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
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
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
import {
  type ContextMenuPoint,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  PointerContextMenu,
} from "@guild/ui/components/dropdown-menu";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { deleteProject, type Project } from "../../lib/api/projects";
import { relativeTime } from "../../lib/relative-time";
import { shareableUrl } from "../../lib/session";
import { CAPTION_BUTTONS_INSET, titleBarDragDeep } from "../../lib/titlebar";
import { archivedProjectsStore, projectsStore, useSidebarRows } from "../thread/chat-stores";
import { useChatActions } from "../thread/hooks/use-chat-actions";
import type { ProjectsDirectoryTab } from "../thread/route";
import { byRecentActivity, type PickedProject } from "./projects";

export interface ProjectsDirectoryViewProps {
  tab?: ProjectsDirectoryTab;
  onTabChange?: (tab: ProjectsDirectoryTab) => void;
  onOpenProject: (id: string) => void;
  onNewProject: () => void;
  onNewChatInProject?: (project: PickedProject) => void;
}

function ProjectDirectoryRow({
  project,
  archived,
  chatCount,
  lastActivity,
  onOpen,
  onNewChat,
  onPin,
  onRename,
  onArchiveToggle,
  onDelete,
}: {
  project: Project;
  archived: boolean;
  chatCount: number;
  lastActivity: string;
  onOpen: () => void;
  onNewChat?: () => void;
  onPin?: () => void;
  onRename?: () => void;
  onArchiveToggle?: () => void;
  onDelete?: () => void;
}) {
  const [contextPoint, setContextPoint] = useState<ContextMenuPoint | null>(null);
  const subtitle = project.description?.trim() || project.instructions?.trim().split("\n")[0] || "";
  const linkedSpaces = project.linked_space_count ?? 0;

  const menuItems = (
    <>
      {!archived && onNewChat && (
        <DropdownMenuItem onSelect={onNewChat}>
          <Icon icon={Add01Icon} />
          New chat
        </DropdownMenuItem>
      )}
      {!archived && onPin && (
        <DropdownMenuItem onSelect={onPin}>
          <Icon icon={PinIcon} />
          {project.pinned_at ? "Unpin" : "Pin"}
        </DropdownMenuItem>
      )}
      {!archived && onRename && (
        <DropdownMenuItem onSelect={onRename}>
          <Icon icon={PencilEdit01Icon} />
          Rename
        </DropdownMenuItem>
      )}
      <DropdownMenuItem
        onSelect={() => {
          const url = shareableUrl(`/project/${encodeURIComponent(project.id)}`);
          void navigator.clipboard?.writeText(url).then(() => toast("Project URL copied"));
        }}
      >
        <Icon icon={Link01Icon} />
        Copy project URL
      </DropdownMenuItem>
      {(onArchiveToggle || onDelete) && <DropdownMenuSeparator />}
      {onArchiveToggle && (
        <DropdownMenuItem onSelect={onArchiveToggle}>
          {archived ? <Icon icon={RotateCcwIcon} /> : <Icon icon={Archive02Icon} />}
          {archived ? "Unarchive" : "Archive"}
        </DropdownMenuItem>
      )}
      {onDelete && (
        <DropdownMenuItem className="text-destructive focus:text-destructive" onSelect={onDelete}>
          <Icon icon={Delete02Icon} />
          Delete project
        </DropdownMenuItem>
      )}
    </>
  );

  return (
    <div
      onContextMenu={(event) => {
        event.preventDefault();
        setContextPoint({ x: event.clientX, y: event.clientY });
      }}
      className="group/row flex flex-col gap-2 rounded-xl border-b border-foreground/[0.045] px-3 py-3.5 transition-colors last:border-b-0 hover:border-transparent hover:bg-foreground/[0.04] sm:flex-row sm:items-start sm:justify-between sm:gap-5 sm:px-3.5"
    >
      <button type="button" onClick={onOpen} className="flex min-w-0 flex-1 items-start gap-2.5 text-left outline-none">
        <Icon
          icon={Folder01Icon}
          className="mt-0.5 size-4 shrink-0 text-muted-foreground transition-colors group-hover/row:text-foreground"
          aria-hidden="true"
        />
        <div className="min-w-0 flex-1">
          <FadeText className="text-sm font-semibold text-foreground" fadeWidth={14}>
            {project.name}
          </FadeText>
          {subtitle && (
            <FadeText as="p" className="mt-0.5 text-sm leading-relaxed text-muted-foreground" fadeWidth={14}>
              {subtitle}
            </FadeText>
          )}
        </div>
      </button>

      <div className="flex shrink-0 flex-wrap items-center justify-between gap-x-4 gap-y-1 pl-6 text-sm text-muted-foreground sm:flex-nowrap sm:justify-end sm:pl-0 sm:pt-0.5">
        <div className="flex flex-wrap items-center gap-x-3.5 gap-y-1">
          <span>
            {chatCount} {chatCount === 1 ? "chat" : "chats"}
          </span>
          {linkedSpaces > 0 && (
            <span>
              {linkedSpaces} {linkedSpaces === 1 ? "space" : "spaces"}
            </span>
          )}
          {project.shared ? (
            <span
              className="inline-flex items-center gap-1"
              title={project.share_summary ? `Shared with ${project.share_summary}` : "Shared project"}
            >
              <Icon icon={UserMultiple02Icon} className="size-3.5 shrink-0" aria-hidden="true" />
              <FadeText className="max-w-36" fadeWidth={10}>
                {project.share_summary || "Shared"}
              </FadeText>
            </span>
          ) : (
            <span className="text-muted-foreground/75">Private</span>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2">
          <time
            dateTime={lastActivity}
            title={new Date(lastActivity).toLocaleString()}
            className="whitespace-nowrap text-muted-foreground/75 sm:w-16 sm:text-right"
          >
            {relativeTime(lastActivity)}
          </time>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                aria-label={`Project options for ${project.name}`}
                title="Project options"
                className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground opacity-100 transition-opacity hover:bg-foreground/[0.06] hover:text-foreground sm:opacity-0 sm:group-hover/row:opacity-100 sm:group-focus-within/row:opacity-100 data-[state=open]:opacity-100 pointer-coarse:size-8 pointer-coarse:opacity-100"
              >
                <Icon icon={MoreHorizontalIcon} className="size-4" />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="min-w-44">
              {menuItems}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </div>

      <PointerContextMenu point={contextPoint} onClose={() => setContextPoint(null)} className="min-w-44">
        {menuItems}
      </PointerContextMenu>
    </div>
  );
}

export function ProjectsDirectoryView({
  tab = "all",
  onTabChange,
  onOpenProject,
  onNewProject,
  onNewChatInProject,
}: ProjectsDirectoryViewProps) {
  const projects = projectsStore.use();
  const archivedProjects = archivedProjectsStore.use();
  const { grouping, archivedRows } = useSidebarRows();
  const { pinProject, renameProject, archiveProject, unarchiveProject } = useChatActions();

  const [query, setQuery] = useState("");
  const [renameTarget, setRenameTarget] = useState<Project | null>(null);
  const [renameDraft, setRenameDraft] = useState("");
  const [renaming, setRenaming] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<Project | null>(null);

  const metaByProject = useMemo(() => {
    const map = new Map<string, { chatCount: number; lastActivity: string }>();
    const allProjects = [...(projects ?? []), ...(archivedProjects ?? [])];
    for (const p of allProjects) {
      const liveChats = grouping.chatsByProject[p.id] ?? [];
      const archChats = (archivedRows ?? []).filter((c) => c.project_id === p.id);
      const combined = [...liveChats, ...archChats].sort(byRecentActivity);
      const latest = combined[0]?.last_activity_at ?? combined[0]?.created_at ?? p.created_at;
      const activeCount = p.chat_count ?? liveChats.length;
      map.set(p.id, { chatCount: activeCount > 0 ? activeCount : archChats.length, lastActivity: latest });
    }
    return map;
  }, [projects, archivedProjects, grouping.chatsByProject, archivedRows]);

  const sortProjects = (list: Project[]) =>
    [...list].sort((a, b) => {
      const aAct = metaByProject.get(a.id)?.lastActivity ?? a.created_at;
      const bAct = metaByProject.get(b.id)?.lastActivity ?? b.created_at;
      return bAct.localeCompare(aAct);
    });

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    const matches = (p: Project) =>
      !q ||
      p.name.toLowerCase().includes(q) ||
      (p.description ?? "").toLowerCase().includes(q) ||
      (p.share_summary ?? "").toLowerCase().includes(q);

    if (tab === "archived") {
      return {
        pinned: [] as Project[],
        active: sortProjects((archivedProjects ?? []).filter(matches)),
      };
    }
    const base = (projects ?? []).filter((p) => (tab === "shared" ? Boolean(p.shared) : true)).filter(matches);
    const pinned = base
      .filter((p) => Boolean(p.pinned_at))
      .sort((a, b) => (a.pin_rank ?? -1) - (b.pin_rank ?? -1) || (b.pinned_at ?? "").localeCompare(a.pinned_at ?? ""));
    const active = sortProjects(base.filter((p) => !p.pinned_at));
    return { pinned, active };
  }, [projects, archivedProjects, tab, query, metaByProject]);

  const loading = tab === "archived" ? archivedProjects === null : projects === null;
  const isEmpty = !loading && filtered.pinned.length === 0 && filtered.active.length === 0;

  const commitRename = async () => {
    const trimmed = renameDraft.trim();
    if (!renameTarget || !trimmed || renaming) return;
    setRenaming(true);
    try {
      await renameProject(renameTarget.id, trimmed);
      setRenameTarget(null);
    } finally {
      setRenaming(false);
    }
  };

  const confirmDelete = async () => {
    if (!deleteTarget) return;
    const target = deleteTarget;
    setDeleteTarget(null);
    try {
      await deleteProject(target.id);
      toast.success(`Deleted "${target.name}"`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete project");
    }
  };

  const renderRow = (p: Project, archived: boolean) => {
    const meta = metaByProject.get(p.id) ?? { chatCount: 0, lastActivity: p.created_at };
    const isOwner = p.access_level === undefined || p.access_level === "owner";
    const canEdit = isOwner || p.access_level === "edit";
    return (
      <ProjectDirectoryRow
        key={p.id}
        project={p}
        archived={archived}
        chatCount={meta.chatCount}
        lastActivity={meta.lastActivity}
        onOpen={() => onOpenProject(p.id)}
        onNewChat={onNewChatInProject ? () => onNewChatInProject(p) : undefined}
        onPin={isOwner ? () => void pinProject(p.id, !p.pinned_at) : undefined}
        onRename={
          canEdit
            ? () => {
                setRenameTarget(p);
                setRenameDraft(p.name);
              }
            : undefined
        }
        onArchiveToggle={isOwner ? () => void (archived ? unarchiveProject : archiveProject)(p.id) : undefined}
        onDelete={isOwner ? () => setDeleteTarget(p) : undefined}
      />
    );
  };

  return (
    <div className="relative flex min-h-0 min-w-0 flex-1 flex-col bg-background">
      <header {...titleBarDragDeep} className={`shrink-0 pt-6 pb-2 sm:pt-10 sm:pb-3 ${CAPTION_BUTTONS_INSET}`}>
        <div className="work-page-content flex items-center justify-between gap-3">
          <h1 className="text-lg font-bold tracking-tight text-foreground">Projects</h1>
          <button
            type="button"
            onClick={onNewProject}
            className="inline-flex h-8 items-center gap-1.5 rounded-lg border border-foreground/[0.12] bg-foreground/[0.07] px-3 text-sm font-medium text-foreground transition-colors hover:border-foreground/[0.18] hover:bg-foreground/[0.12]"
          >
            <Icon icon={Add01Icon} className="size-4 shrink-0" aria-hidden="true" />
            <span>New project</span>
          </button>
        </div>
      </header>

      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
        <div className="work-page-content pb-14 pt-2 sm:pb-16 sm:pt-3">
          {/* Inline filter + plain underline tabs (zero pills) */}
          <div className="flex flex-col gap-3 border-b border-border/70 pb-2.5 sm:flex-row sm:items-center sm:justify-between">
            <div className="flex min-w-0 flex-1 items-center gap-2">
              <Icon icon={Search01Icon} className="size-4 shrink-0 text-muted-foreground/70" aria-hidden="true" />
              <input
                type="text"
                value={query}
                onChange={(e) => setQuery(e.target.value)}
                placeholder="Filter projects…"
                aria-label="Filter projects"
                className="guild-plain-input min-w-0 flex-1 bg-transparent text-sm text-foreground placeholder:text-muted-foreground/60"
              />
            </div>
            <div role="tablist" aria-label="Project filter" className="flex shrink-0 items-center gap-5 text-sm">
              {(
                [
                  { id: "all", label: "All" },
                  { id: "shared", label: "Shared" },
                  { id: "archived", label: "Archived" },
                ] as const
              ).map((t) => {
                const active = tab === t.id;
                return (
                  <button
                    key={t.id}
                    type="button"
                    role="tab"
                    aria-selected={active}
                    onClick={() => onTabChange?.(t.id)}
                    className={`relative -mb-[11px] pb-2.5 transition-colors ${
                      active
                        ? "border-b-[1.5px] border-foreground font-medium text-foreground"
                        : "text-muted-foreground hover:text-foreground"
                    }`}
                  >
                    {t.label}
                  </button>
                );
              })}
            </div>
          </div>

          <div className="mt-6 space-y-7">
            {loading && <SkeletonRows rows={4} />}

            {!loading && filtered.pinned.length > 0 && (
              <section aria-label="Pinned projects">
                <h2 className="mb-1.5 px-3 text-sm font-medium text-muted-foreground">Pinned</h2>
                <div>{filtered.pinned.map((p) => renderRow(p, false))}</div>
              </section>
            )}

            {!loading && filtered.active.length > 0 && (
              <section aria-label={tab === "archived" ? "Archived projects" : "Active projects"}>
                {tab !== "archived" && filtered.pinned.length > 0 && (
                  <h2 className="mb-1.5 px-3 text-sm font-medium text-muted-foreground">Active</h2>
                )}
                <div>{filtered.active.map((p) => renderRow(p, tab === "archived"))}</div>
              </section>
            )}

            {isEmpty && (
              <div className="rounded-xl border border-foreground/[0.07] bg-card/25 px-5 py-8 text-center">
                <p className="text-sm text-muted-foreground">
                  {query.trim()
                    ? `No projects match “${query.trim()}”.`
                    : tab === "shared"
                      ? "No shared projects yet."
                      : tab === "archived"
                        ? "No archived projects."
                        : "No projects yet. Create one to organize chats, linked spaces, and instructions."}
                </p>
                {tab === "all" && !query.trim() && (
                  <button
                    type="button"
                    onClick={onNewProject}
                    className="mt-3 inline-flex h-8 items-center gap-1.5 rounded-lg border border-foreground/[0.12] bg-foreground/[0.07] px-3 text-sm font-medium text-foreground transition-colors hover:bg-foreground/[0.12]"
                  >
                    <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                    <span>New project</span>
                  </button>
                )}
              </div>
            )}
          </div>
        </div>
      </div>

      {/* Rename project dialog */}
      <Dialog open={renameTarget !== null} onOpenChange={(open) => !open && setRenameTarget(null)}>
        <DialogContent className="max-w-[calc(100vw-2rem)] sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Rename project</DialogTitle>
          </DialogHeader>
          <Input
            autoFocus
            value={renameDraft}
            onChange={(e) => setRenameDraft(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && renameDraft.trim()) {
                e.preventDefault();
                void commitRename();
              }
            }}
            placeholder="Project name"
            className="h-9 text-sm"
          />
          <div className="flex justify-end gap-2">
            <Button variant="ghost" size="sm" onClick={() => setRenameTarget(null)} disabled={renaming}>
              Cancel
            </Button>
            <Button size="sm" onClick={() => void commitRename()} disabled={!renameDraft.trim() || renaming}>
              {renaming ? "Saving…" : "Save"}
            </Button>
          </div>
        </DialogContent>
      </Dialog>

      {/* Delete project confirmation */}
      <AlertDialog open={deleteTarget !== null} onOpenChange={(open) => !open && setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete “{deleteTarget?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently deletes the project. Linked standalone spaces and existing chats remain intact.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white hover:bg-destructive/90"
              onClick={() => void confirmDelete()}
            >
              Delete project
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
