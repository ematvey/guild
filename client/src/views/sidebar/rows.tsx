import { useEffect, useRef, useState, type HTMLAttributes } from "react";
import { createPortal } from "react-dom";
import { FadeTitle } from "./chrome";
import {
  Archive,
  ArrowCounterClockwise,
  CaretRight,
  Stack,
  CalendarDot,
  Folder,
  FolderOpen,
  DotsThreeVertical,
  SpinnerGap,
  ChatCircle,
  PencilSimple,
  PushPin,
  Plus,
  Repeat,
  Trash,
  Users,
} from "@phosphor-icons/react";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { FadeText } from "@guild/ui/components/fade-text";

/** Inline rename field: Enter or blur commits, Esc cancels; `onDone(null)`
 * means "no change". */
function RenameInput({ initial, onDone }: { initial: string; onDone: (value: string | null) => void }) {
  const ref = useRef<HTMLInputElement>(null);
  const settled = useRef(false);
  const finish = (commit: boolean) => {
    if (settled.current) return;
    settled.current = true;
    const v = ref.current?.value.trim();
    onDone(commit && v && v !== initial ? v : null);
  };
  return (
    <input
      ref={ref}
      autoFocus
      defaultValue={initial}
      onFocus={(e) => e.currentTarget.select()}
      onBlur={() => finish(true)}
      onKeyDown={(e) => {
        e.stopPropagation();
        if (e.key === "Enter") finish(true);
        else if (e.key === "Escape") {
          e.preventDefault();
          finish(false);
        }
      }}
      onClick={(e) => e.stopPropagation()}
      className="min-w-0 flex-1 rounded border border-border bg-background px-1 py-0.5 text-sm outline-none"
    />
  );
}

const ROW_FOCUS = "has-[>button:focus-visible]:bg-sidebar-accent";

const ROW_BUTTON =
  "flex h-6 w-5 shrink-0 items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-sidebar-accent hover:text-foreground focus-visible:bg-accent focus-visible:text-foreground data-[state=open]:bg-sidebar-accent";
const ROW_ACTIONS =
  "flex max-w-0 shrink-0 items-center overflow-hidden group-hover/row:max-w-none group-focus-within/row:max-w-none group-has-[[data-state=open]]/row:max-w-none pointer-coarse:max-w-none";

function RowActions({
  onOpenWorkspace,
  onMoveToProject,
  onRename,
  onArchive,
  onDelete,
  pinned,
  onPin,
  archiveLabel,
  open,
  onOpenChange,
}: {
  onOpenWorkspace?: () => void;
  onMoveToProject?: () => void;
  onRename?: () => void;
  onArchive?: () => void;
  onDelete?: () => void;
  pinned?: boolean;
  onPin?: () => void;
  archiveLabel?: string;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
}) {
  if (!onOpenWorkspace && !onMoveToProject && !onRename && !onArchive && !onDelete && !onPin) return null;
  return (
    <DropdownMenu modal={false} open={open} onOpenChange={onOpenChange}>
      <DropdownMenuTrigger asChild>
        <button type="button" aria-label="Row actions" title="Row actions" className={ROW_BUTTON}>
          <DotsThreeVertical aria-hidden="true" className="size-4" />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="min-w-36">
        {onOpenWorkspace && (
          <DropdownMenuItem onSelect={onOpenWorkspace}>
            <Stack className="size-4" />
            Workspace
          </DropdownMenuItem>
        )}
        {onPin && (
          <DropdownMenuItem onSelect={onPin}>
            <PushPin aria-hidden="true" className="size-4" />
            {pinned ? "Unpin" : "Pin"}
          </DropdownMenuItem>
        )}
        {onMoveToProject && (
          <DropdownMenuItem onSelect={onMoveToProject}>
            <Folder aria-hidden="true" className="size-4" />
            Move to project
          </DropdownMenuItem>
        )}
        {onRename && (
          <DropdownMenuItem onSelect={() => onRename()}>
            <PencilSimple className="size-4" />
            Rename
          </DropdownMenuItem>
        )}
        {onArchive && (
          <DropdownMenuItem onSelect={() => onArchive()}>
            {archiveLabel === "Unarchive" ? (
              <ArrowCounterClockwise className="size-4" />
            ) : (
              <Archive className="size-4" />
            )}
            {archiveLabel ?? "Archive"}
          </DropdownMenuItem>
        )}
        {onDelete && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem className="text-destructive focus:text-destructive" onSelect={() => onDelete()}>
              <Trash className="size-4" />
              Delete
            </DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

type RowState = { generating: boolean; working?: boolean; unread: boolean; blocked?: boolean };

/** The row's one indicator, by priority: an input request (red) beats
 *  the working spinner, which beats the unread dot. */
export function rowIndicator(status: RowState): "blocked" | "working" | "unread" | null {
  if (status.blocked) return "blocked";
  if (status.generating || status.working) return "working";
  if (status.unread) return "unread";
  return null;
}

function RowStatus({ status }: { status: RowState }) {
  switch (rowIndicator(status)) {
    case "blocked":
      return (
        <span
          className="size-2.5 shrink-0 rounded-full bg-red-500 shadow-[0_0_4px_1px_rgba(239,68,68,0.6)]"
          role="img"
          aria-label="Blocked"
          title="Blocked · Waiting for you"
        />
      );
    case "working":
      return (
        <SpinnerGap
          className="size-4 shrink-0 animate-spin text-muted-foreground"
          aria-label={status.generating ? "Generating" : "Working"}
        />
      );
    case "unread":
      return (
        <span
          className="size-2.5 shrink-0 rounded-full bg-amber-400 shadow-[0_0_4px_1px_rgba(251,191,36,0.6)]"
          title="unseen replies"
        />
      );
    default:
      return null;
  }
}

/** Formats a readable date/time stamp for the sidebar thread hover popover
 *  (`Today, 12:08 PM`, `Yesterday, 9:39 PM`, or `Dec 22, 9:39 PM`). */
function formatHoverDateTime(iso?: string): string | null {
  if (!iso) return null;
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return null;
  const now = new Date();
  const time = d.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" });
  if (d.toDateString() === now.toDateString()) return `Today, ${time}`;
  const yesterday = new Date(now);
  yesterday.setDate(now.getDate() - 1);
  if (d.toDateString() === yesterday.toDateString()) return `Yesterday, ${time}`;
  const dateOpts: Intl.DateTimeFormatOptions = { month: "short", day: "numeric" };
  if (d.getFullYear() !== now.getFullYear()) dateOpts.year = "numeric";
  return `${d.toLocaleDateString(undefined, dateOpts)}, ${time}`;
}

export function ChatListItem({
  title,
  active,
  status,
  onClick,
  onRename,
  onArchive,
  onDelete,
  onMoveToProject,
  pinned,
  dragProps,
  onPin,
  archiveLabel,
  showChatIcon,
  routine,
  scheduledTask,
  project,
  projectName,
  lastActivity,
  hoverActivity,
  lastMessagePreview,
  lastMessageRole,
}: {
  title: string;
  active: boolean;
  status: RowState;
  showChatIcon?: boolean;
  /** The scheduled task that produced this chat, when known. */
  routine?: string;
  scheduledTask?: boolean;
  project?: boolean;
  projectName?: string;
  lastActivity?: string;
  /** Timestamp shown inside the frosted hover popover (even when row hides inline time). */
  hoverActivity?: string;
  lastMessagePreview?: string;
  lastMessageRole?: "user" | "assistant";
  onClick: () => void;
  onRename?: (title: string) => void;
  onArchive?: () => void;
  onDelete?: () => void;
  onMoveToProject?: () => void;
  pinned?: boolean;
  dragProps?: Pick<HTMLAttributes<HTMLButtonElement>, "draggable" | "onDragStart" | "onDragEnd">;
  onPin?: () => void;
  /** Row-menu label for the archive action ("Unarchive" in the Archived
   * section); defaults to "Archive". */
  archiveLabel?: string;
}) {
  const [editing, setEditing] = useState(false);
  const [menuOpen, setMenuOpen] = useState(false);
  const [hoverPos, setHoverPos] = useState<{ top: number; left: number } | null>(null);
  const rowRef = useRef<HTMLDivElement | null>(null);
  const hoverTimerRef = useRef<number | null>(null);
  const hasActions = Boolean(onRename || onArchive || onDelete || onPin || onMoveToProject);
  const displayTitle = stripMarkdown(title);
  const previewText = lastMessagePreview ? stripMarkdown(lastMessagePreview) : "";
  const hoverStamp = formatHoverDateTime(hoverActivity ?? lastActivity);
  const canHoverPreview = Boolean(!editing && !menuOpen && (displayTitle || previewText || hoverStamp));

  const clearHover = () => {
    if (hoverTimerRef.current !== null) {
      window.clearTimeout(hoverTimerRef.current);
      hoverTimerRef.current = null;
    }
    setHoverPos(null);
  };

  useEffect(() => {
    if (editing || menuOpen) clearHover();
    return () => {
      if (hoverTimerRef.current !== null) window.clearTimeout(hoverTimerRef.current);
    };
  }, [editing, menuOpen]);

  if (editing) {
    return (
      <div className="flex h-8 w-full items-center gap-2 rounded-md px-2">
        <RenameInput
          initial={title}
          onDone={(v) => {
            setEditing(false);
            if (v) onRename?.(v);
          }}
        />
      </div>
    );
  }
  return (
    <div
      ref={rowRef}
      onPointerEnter={(e) => {
        if (e.pointerType !== "mouse" || !canHoverPreview) return;
        const rect = rowRef.current?.getBoundingClientRect();
        if (!rect) return;
        const left = Math.min(rect.right + 10, window.innerWidth - 304);
        const top = Math.max(12, Math.min(rect.top + rect.height / 2, window.innerHeight - 88));
        if (hoverTimerRef.current !== null) window.clearTimeout(hoverTimerRef.current);
        hoverTimerRef.current = window.setTimeout(() => {
          setHoverPos({ top, left });
        }, 260);
      }}
      onPointerLeave={clearHover}
      onContextMenu={
        hasActions
          ? (event) => {
              event.preventDefault();
              clearHover();
              setMenuOpen(true);
            }
          : undefined
      }
      className={`${ROW_FOCUS} group/row relative z-0 flex w-full items-center overflow-hidden rounded-lg pr-1 transition-colors hover:z-10 has-[[data-state=open]]:z-10 ${
        active
          ? "guild-sidebar-selected bg-sidebar-accent text-sidebar-foreground"
          : "text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground"
      }`}
    >
      <button
        {...dragProps}
        onClick={() => {
          clearHover();
          onClick();
        }}
        aria-current={active ? "page" : undefined}
        type="button"
        className="flex h-8 min-w-0 flex-1 items-center gap-1.5 pl-2 text-left outline-none"
      >
        {showChatIcon && <ChatCircle aria-hidden="true" className="mr-0.5 size-4 shrink-0 text-muted-foreground" />}
        <span className="flex min-w-0 flex-1 items-baseline gap-2">
          <span className="flex min-w-0">
            {displayTitle === "" ? (
              <FadeText data-title-placeholder className="text-muted-foreground">
                New thread
              </FadeText>
            ) : (
              <FadeTitle text={displayTitle} fadeWidth={10} />
            )}
          </span>
        </span>
        <RowStatus status={status} />
        {project && <Folder aria-label="Project chat" className="size-3.5 shrink-0 text-muted-foreground" />}
        {routine !== undefined ? (
          <Repeat
            data-routine-mark
            aria-label={`Scheduled task: ${routine}`}
            className="size-3.5 shrink-0 text-muted-foreground"
          >
            <title>{`Scheduled task: ${routine}`}</title>
          </Repeat>
        ) : (
          scheduledTask && (
            <CalendarDot aria-label="Scheduled task run" className="size-3.5 shrink-0 text-muted-foreground" />
          )
        )}
        {lastActivity && (
          <time dateTime={lastActivity} className="shrink-0 whitespace-nowrap text-muted-foreground">
            {new Date(lastActivity).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}
          </time>
        )}
      </button>
      {hasActions && (
        <div className={ROW_ACTIONS}>
          <RowActions
            open={menuOpen}
            onOpenChange={setMenuOpen}
            onMoveToProject={onMoveToProject}
            onRename={onRename ? () => setEditing(true) : undefined}
            onArchive={onArchive}
            onDelete={onDelete}
            archiveLabel={archiveLabel}
            pinned={pinned}
            onPin={onPin}
          />
        </div>
      )}
      {hoverPos &&
        typeof document !== "undefined" &&
        createPortal(
          <div
            role="tooltip"
            data-sidebar-thread-tooltip
            style={{ top: hoverPos.top, left: hoverPos.left }}
            className="pointer-events-none fixed z-50 w-72 -translate-y-1/2 rounded-xl border border-border/80 bg-popover/95 px-3 py-2.5 shadow-lg backdrop-blur-md"
          >
            <div className="line-clamp-2 text-sm font-medium leading-snug text-foreground">
              {displayTitle || "New thread"}
            </div>
            {(projectName || hoverStamp) && (
              <div className="mt-1 flex items-center justify-between gap-2 text-xs text-muted-foreground">
                {projectName ? (
                  <span className="inline-flex min-w-0 items-center gap-1">
                    <Folder className="size-3 shrink-0" aria-hidden="true" />
                    <FadeText className="min-w-0 flex-1" fadeWidth={10}>
                      {projectName}
                    </FadeText>
                  </span>
                ) : (
                  <span />
                )}
                {hoverStamp && <span className="shrink-0 tabular-nums">{hoverStamp}</span>}
              </div>
            )}
            {previewText && (
              <p className="mt-1.5 line-clamp-3 text-xs leading-relaxed text-muted-foreground">
                {lastMessageRole === "user" && <span className="font-medium text-foreground/80">You: </span>}
                {previewText}
              </p>
            )}
          </div>,
          document.body,
        )}
    </div>
  );
}

/** Expandable project row with independent controls for its actions. */
export function ProjectHeader({
  name,
  createdAt,
  shared,
  shareSummary,
  docCount,
  status,
  open,
  active,
  onToggle,
  onOpenProject,
  onRename,
  onArchive,
  onNewChat,
  onOpenWorkspace,
  pinned,
  dragProps,
  onPin,
  archiveLabel,
}: {
  name: string;
  folder?: string;
  createdAt?: string;
  /** Deprecated: kept optional for callers. */
  machine?: { name: string | null; online: boolean | undefined };
  shared?: boolean;
  shareSummary?: string;
  docCount?: number;
  /** Aggregate over the project's chats: the same status treatment the
   * chat rows use (generating spinner wins over the unread dot). */
  status: RowState;
  open?: boolean;
  active?: boolean;
  onToggle: () => void;
  onOpenProject?: () => void;
  onRename?: (name: string) => void;
  onArchive?: () => void;
  /** Row-menu label for the archive action ("Unarchive" in the Archived
   *  section); defaults to "Archive". */
  archiveLabel?: string;
  onNewChat?: () => void;
  onOpenWorkspace?: () => void;
  pinned?: boolean;
  dragProps?: Pick<HTMLAttributes<HTMLButtonElement>, "draggable" | "onDragStart" | "onDragEnd">;
  onPin?: () => void;
}) {
  const [editing, setEditing] = useState(false);
  const [menuOpen, setMenuOpen] = useState(false);
  const standalone = open === undefined;
  const workspaceButton = onOpenWorkspace && (
    <button
      type="button"
      title="Open project workspace"
      aria-label="Open project workspace"
      className={ROW_BUTTON}
      onClick={onOpenWorkspace}
    >
      <Stack aria-hidden="true" className="size-3.5" />
    </button>
  );
  const newChatButton = onNewChat && (
    <button
      type="button"
      title="New chat in this project"
      aria-label="New chat in this project"
      className={ROW_BUTTON}
      onClick={onNewChat}
    >
      <Plus aria-hidden="true" className="size-4" />
    </button>
  );
  if (editing) {
    return (
      <div className="flex h-8 w-full items-center gap-2 rounded-md px-2">
        <RenameInput
          initial={name}
          onDone={(v) => {
            setEditing(false);
            if (v) onRename?.(v);
          }}
        />
      </div>
    );
  }
  return (
    <div
      className={`${ROW_FOCUS} group/row relative flex w-full items-center overflow-hidden rounded-lg text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground ${active ? "guild-sidebar-selected bg-sidebar-accent text-sidebar-foreground" : ""} ${standalone ? "pr-2" : "pr-1"}`}
      onContextMenu={(event) => {
        event.preventDefault();
        setMenuOpen(true);
      }}
    >
      {!standalone && (
        <button
          type="button"
          onClick={onToggle}
          aria-expanded={open}
          aria-label={open ? `Collapse ${name}` : `Expand ${name}`}
          className="inline-flex h-8 w-6 shrink-0 items-center justify-center pl-1 text-muted-foreground/75 transition-colors hover:text-foreground pointer-coarse:h-10 pointer-coarse:w-7"
        >
          <CaretRight
            aria-hidden="true"
            className={`size-3 shrink-0 transition-transform ${open ? "rotate-90" : ""}`}
          />
        </button>
      )}
      <button
        {...dragProps}
        type="button"
        onClick={onOpenProject ?? onToggle}
        aria-expanded={standalone || onOpenProject ? undefined : open}
        title={name}
        className={`flex min-w-0 flex-1 items-center gap-2 text-left outline-none ${standalone ? "h-9 pl-2" : "h-8 pl-0.5 pointer-coarse:h-10"}`}
      >
        {open ? (
          <FolderOpen data-icon="folder-open" aria-hidden="true" className="size-4 shrink-0 text-muted-foreground" />
        ) : (
          <Folder data-icon="folder" aria-hidden="true" className="size-4 shrink-0 text-muted-foreground" />
        )}
        <span className="flex min-w-10 flex-1 items-center gap-1.5">
          <FadeTitle text={name} fadeWidth={10} />
          {!standalone && shared && (
            <span
              className="ml-auto inline-flex shrink-0 items-center text-muted-foreground/70"
              title={shareSummary ? `Shared with ${shareSummary}` : "Shared project"}
            >
              <Users aria-hidden="true" className="size-3.5 shrink-0" />
            </span>
          )}
          {standalone && shared && (
            <span
              className="hidden shrink-0 items-center gap-1 text-xs text-muted-foreground sm:inline-flex"
              title={shareSummary ? `Shared with ${shareSummary}` : "Shared project"}
            >
              <Users aria-hidden="true" className="size-3.5 shrink-0" />
              <span>{shareSummary || "Shared"}</span>
            </span>
          )}
        </span>
        {standalone && typeof docCount === "number" && docCount > 0 && (
          <span className="hidden shrink-0 text-xs text-muted-foreground md:inline">
            {docCount} {docCount === 1 ? "doc" : "docs"}
          </span>
        )}
        <RowStatus status={status} />
        {standalone && createdAt && (
          <time dateTime={createdAt} className="shrink-0 whitespace-nowrap text-muted-foreground">
            {new Date(createdAt).toLocaleDateString(undefined, { dateStyle: "medium" })}
          </time>
        )}
      </button>
      {!standalone && newChatButton}
      <div className={ROW_ACTIONS}>
        {workspaceButton}
        {standalone && newChatButton}
        <RowActions
          open={menuOpen}
          onOpenChange={setMenuOpen}
          onOpenWorkspace={onOpenWorkspace}
          onRename={onRename ? () => setEditing(true) : undefined}
          onArchive={onArchive}
          archiveLabel={archiveLabel}
          pinned={pinned}
          onPin={onPin}
        />
      </div>
    </div>
  );
}
