// The open thread's header: the mobile drawer button, the title (or a child
// thread's back link), and the chat menu with its rename
// and delete dialogs.
import { useState } from "react";
import {
  Archive02Icon,
  ArrowDown01Icon,
  Delete02Icon,
  Folder01Icon,
  Link01Icon,
  PencilEdit01Icon,
  RotateCcwIcon,
  SidebarLeftIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@guild/ui/components/dialog";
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
import {
  type ContextMenuPoint,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  PointerContextMenu,
} from "@guild/ui/components/dropdown-menu";
import { CAPTION_BUTTONS_INSET, OVERLAY_TITLE_BAR, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { ChildThreadHeader } from "../agents/ChildThreadHeader";
import type { ThreadLinkedBoard, ThreadLinkedSwarm, ThreadLinkedTask, ThreadProvenance } from "./provenance";
import { shareableUrl } from "../../lib/session";
import { FadeTitle } from "../sidebar/chrome";
import { ThreadTitle } from "./blocks";
import { MobileShellHeaderLeading, useMobileShell } from "./surfaces/mobile-shell-context";
import { MoveToProjectDialog } from "../projects/CreateProjectDialog";
import type { PickedProject } from "../projects/projects";
import type { Project } from "../../lib/api/projects";

export function ThreadHeader({
  onOpenDrawer,
  chatId,
  title,
  titleLoading,
  quiet = false,
  previewOpen = false,
  project,
  machineLabel,
  machineOnline,
  onOpenDevices,
  onOpenProject,
  provenance,
  onOpenBoard,
  onOpenTask,
  onOpenSwarm,
  showMenu,
  foreign,
  archived,
  renameSeed,
  onOpenChat,
  onRename,
  onArchiveToggle,
  onDelete,
  projects,
  onMoveToProject,
}: {
  onOpenDrawer?: () => void;
  chatId: string | null;
  title: string;
  titleLoading: boolean;
  /** Empty new-thread surface: keep drag clearance without printing a redundant title. */
  quiet?: boolean;
  /** Right-side preview pane reaches the window edge, so it reserves Windows caption buttons. */
  previewOpen?: boolean;
  project?: PickedProject | null;
  machineLabel?: string | null;
  machineOnline?: boolean;
  onOpenDevices?: () => void;
  onOpenProject?: (id: string) => void;
  provenance?: ThreadProvenance | null;
  onOpenBoard?: (board: ThreadLinkedBoard) => void;
  onOpenTask?: (task: ThreadLinkedTask) => void;
  onOpenSwarm?: (swarm: ThreadLinkedSwarm) => void;
  /** The chat menu: a user thread that still exists. */
  showMenu: boolean;
  /** Another member's chat: every write is the owner's. */
  foreign: boolean;
  archived: boolean;
  /** The rename field's starting text. */
  renameSeed: string;
  onOpenChat: (chatId: string) => void;
  onRename: (title: string) => Promise<void>;
  onArchiveToggle: () => Promise<void>;
  onDelete: () => Promise<void>;
  projects?: readonly Project[];
  onMoveToProject?: (projectId: string | null) => Promise<void>;
}) {
  // The menu's rename: a popup dialog around the sidebar's rename
  // transport. Enter or Save commits, Esc/cancel discards.
  const [renameOpen, setRenameOpen] = useState(false);
  const [renameValue, setRenameValue] = useState("");
  const commitRename = async () => {
    setRenameOpen(false);
    await onRename(renameValue.trim());
  };
  // Deletion is not archiving: a confirmation gates the click.
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [moveOpen, setMoveOpen] = useState(false);
  const [contextPoint, setContextPoint] = useState<ContextMenuPoint | null>(null);
  const mobileShell = useMobileShell();
  const hasShellContext = mobileShell.openDrawer !== undefined || mobileShell.collapsedTrafficInset !== undefined;
  const hasHeaderMenu = Boolean(showMenu);

  const headerMenuItems = (
    <>
      {showMenu && !foreign && (
        <>
          <DropdownMenuItem
            onSelect={() => {
              setRenameValue(renameSeed);
              setRenameOpen(true);
            }}
          >
            <Icon icon={PencilEdit01Icon} className="size-4" />
            Rename
          </DropdownMenuItem>
          {onMoveToProject && !archived && (
            <DropdownMenuItem onSelect={() => setMoveOpen(true)}>
              <Icon icon={Folder01Icon} className="size-4" />
              {project ? "Move to project…" : "Move to project"}
            </DropdownMenuItem>
          )}
          <DropdownMenuItem onSelect={() => void onArchiveToggle()}>
            {archived ? (
              <Icon icon={RotateCcwIcon} className="size-4" />
            ) : (
              <Icon icon={Archive02Icon} className="size-4" />
            )}
            {archived ? "Unarchive" : "Archive"}
          </DropdownMenuItem>
          <DropdownMenuSeparator />
        </>
      )}
      <DropdownMenuItem
        onSelect={() => void navigator.clipboard?.writeText(shareableUrl()).then(() => toast("Thread URL copied"))}
      >
        <Icon icon={Link01Icon} className="size-4" />
        Copy thread URL
      </DropdownMenuItem>
      {showMenu && !foreign && (
        <>
          <DropdownMenuSeparator />
          <DropdownMenuItem className="text-destructive focus:text-destructive" onSelect={() => setDeleteOpen(true)}>
            <Icon icon={Delete02Icon} className="size-4" />
            Delete
          </DropdownMenuItem>
        </>
      )}
    </>
  );

  return (
    <header
      {...titleBarDragDeep}
      onContextMenu={
        hasHeaderMenu
          ? (event) => {
              event.preventDefault();
              setContextPoint({ x: event.clientX, y: event.clientY });
            }
          : undefined
      }
      className={`${quiet ? "absolute inset-x-0 top-0 z-20 bg-transparent" : "guild-liquid-glass-header [--guild-header-glass-bg:var(--chat-background,var(--background))]"} flex shrink-0 items-center gap-2 px-3 ${TOP_ROW} h-[calc(var(--spacing)*11+env(safe-area-inset-top))] pt-[env(safe-area-inset-top)] text-sm ${hasHeaderMenu ? "select-none [-webkit-touch-callout:none]" : ""} ${previewOpen ? "" : CAPTION_BUTTONS_INSET}`}
    >
      {hasShellContext ? (
        <MobileShellHeaderLeading />
      ) : (
        onOpenDrawer && (
          <>
            {OVERLAY_TITLE_BAR && (
              <span aria-hidden="true" data-traffic-inset="" className="shrink-0 pl-[72px] md:hidden" />
            )}
            <Button
              variant="ghost"
              size="icon"
              className="-ml-1.5 size-9 pointer-coarse:size-10"
              onClick={onOpenDrawer}
              aria-label="Open sidebar"
              title="Open sidebar"
            >
              <Icon icon={SidebarLeftIcon} />
            </Button>
          </>
        )
      )}
      {quiet ? null : provenance &&
        (provenance.ancestors.length > 0 ||
          provenance.task !== null ||
          Boolean(provenance.board) ||
          Boolean(provenance.swarm)) ? (
        <ChildThreadHeader
          provenance={provenance}
          onOpenChat={onOpenChat}
          onOpenBoard={onOpenBoard}
          onOpenTask={onOpenTask}
          onOpenSwarm={onOpenSwarm}
        />
      ) : (
        <div className="flex min-w-0 items-center gap-2">
          {project && (
            <>
              {machineLabel && (
                <button
                  type="button"
                  onClick={onOpenDevices}
                  title={
                    machineOnline === false
                      ? `${machineLabel} is offline. Tools can run once it reconnects. Open Devices.`
                      : `Open Devices for ${machineLabel}`
                  }
                  className="flex min-w-0 max-w-44 items-center gap-1.5 rounded-sm text-muted-foreground hover:text-foreground focus-visible:ring-1 focus-visible:ring-ring"
                >
                  {machineOnline !== undefined && (
                    <span
                      role="img"
                      aria-label={machineOnline ? "Online" : "Offline"}
                      className={`size-2 shrink-0 rounded-full ${machineOnline ? "bg-emerald-500" : "bg-muted-foreground/60"}`}
                    />
                  )}
                  <FadeTitle text={machineLabel} />
                </button>
              )}
              {machineLabel && (
                <span aria-hidden="true" className="shrink-0 text-muted-foreground">
                  /
                </span>
              )}
              <a
                href={`/project/${encodeURIComponent(project.id)}`}
                title={project.name}
                className="flex min-w-0 max-w-56 rounded-sm text-muted-foreground hover:text-foreground hover:underline focus-visible:ring-1 focus-visible:ring-ring"
                onClick={(event) => {
                  if (
                    !onOpenProject ||
                    event.button !== 0 ||
                    event.metaKey ||
                    event.ctrlKey ||
                    event.shiftKey ||
                    event.altKey
                  )
                    return;
                  event.preventDefault();
                  onOpenProject(project.id);
                }}
              >
                <FadeTitle text={project.name} />
              </a>
              <span aria-hidden="true" className="shrink-0 text-muted-foreground">
                /
              </span>
            </>
          )}
          <ThreadTitle chatId={chatId} title={title} loading={titleLoading} />
        </div>
      )}
      {hasHeaderMenu && (
        <>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button
                variant="ghost"
                size="icon"
                className="-ml-1 size-8 shrink-0 text-muted-foreground pointer-coarse:size-10"
                title="Chat options"
                aria-label="Chat options"
              >
                <Icon icon={ArrowDown01Icon} aria-hidden="true" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="min-w-44">
              {headerMenuItems}
            </DropdownMenuContent>
          </DropdownMenu>
          <PointerContextMenu point={contextPoint} onClose={() => setContextPoint(null)} className="min-w-44">
            {headerMenuItems}
          </PointerContextMenu>
        </>
      )}
      <AlertDialog open={deleteOpen} onOpenChange={setDeleteOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete this thread?</AlertDialogTitle>
            <AlertDialogDescription>
              The thread leaves your lists and its runs stop. Its transcript is kept. This cannot be undone in the app.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              onClick={() => {
                setDeleteOpen(false);
                void onDelete();
              }}
            >
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
      <Dialog open={renameOpen} onOpenChange={setRenameOpen}>
        <DialogContent className="max-w-sm">
          <DialogHeader>
            <DialogTitle>Rename chat</DialogTitle>
          </DialogHeader>
          <input
            autoFocus
            value={renameValue}
            onChange={(e) => setRenameValue(e.target.value)}
            onFocus={(e) => e.currentTarget.select()}
            onKeyDown={(e) => {
              if (e.key === "Enter") void commitRename();
            }}
            className="min-w-0 w-full rounded border border-border bg-background px-2 py-1.5 text-sm outline-none"
          />
          <div className="flex justify-end gap-2">
            <Button variant="ghost" size="sm" onClick={() => setRenameOpen(false)}>
              Cancel
            </Button>
            <Button size="sm" onClick={() => void commitRename()}>
              Save
            </Button>
          </div>
        </DialogContent>
      </Dialog>
      {onMoveToProject && (
        <MoveToProjectDialog
          open={moveOpen}
          onOpenChange={setMoveOpen}
          chatTitle={renameSeed}
          currentProjectId={project?.id ?? null}
          projects={projects ?? []}
          onSelect={onMoveToProject}
        />
      )}
    </header>
  );
}
