import { useRef, useState, type HTMLAttributes } from "react";
import { FadeTitle } from "./chrome";
import {
  Archive,
  ArchiveRestore,
  Layers,
  CalendarClock,
  Cloud,
  Folder,
  FolderOpen,
  EllipsisVertical,
  Loader2,
  MessageCircle,
  Pencil,
  Pin,
  Plus,
  Repeat,
  Trash2,
} from "lucide-react";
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
const PIN_INDICATOR =
  "size-3 shrink-0 text-muted-foreground group-hover/row:hidden group-focus-within/row:hidden group-has-[[data-state=open]]/row:hidden pointer-coarse:hidden";

const ROW_BUTTON =
  "flex h-6 w-5 shrink-0 items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-sidebar-accent hover:text-foreground focus-visible:bg-accent focus-visible:text-foreground data-[state=open]:bg-sidebar-accent";
const ROW_ACTIONS =
  "flex max-w-0 shrink-0 items-center overflow-hidden group-hover/row:max-w-none group-focus-within/row:max-w-none group-has-[[data-state=open]]/row:max-w-none pointer-coarse:max-w-none";

function PinButton({ pinned, onPin }: { pinned?: boolean; onPin?: () => void }) {
  if (!onPin) return null;
  const label = pinned ? "Unpin" : "Pin";
  return (
    <button
      type="button"
      className={`${ROW_BUTTON}${pinned ? "" : " max-md:hidden pointer-coarse:hidden"}`}
      aria-label={label}
      title={label}
      onClick={onPin}
    >
      <Pin aria-hidden="true" className="size-3.5 fill-current" />
    </button>
  );
}

function RowActions({
  onOpenWorkspace,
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
  onRename?: () => void;
  onArchive?: () => void;
  onDelete?: () => void;
  pinned?: boolean;
  onPin?: () => void;
  archiveLabel?: string;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
}) {
  if (!onOpenWorkspace && !onRename && !onArchive && !onDelete && !onPin) return null;
  return (
    <DropdownMenu modal={false} open={open} onOpenChange={onOpenChange}>
      <DropdownMenuTrigger asChild>
        <button type="button" aria-label="Row actions" title="Row actions" className={ROW_BUTTON}>
          <EllipsisVertical aria-hidden="true" className="size-4" />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="min-w-36">
        {onOpenWorkspace && (
          <DropdownMenuItem onSelect={onOpenWorkspace}>
            <Layers className="size-4" />
            Workspace
          </DropdownMenuItem>
        )}
        {onPin && (
          <DropdownMenuItem onSelect={onPin}>
            <Pin aria-hidden="true" className="size-4 fill-current" />
            {pinned ? "Unpin" : "Pin"}
          </DropdownMenuItem>
        )}
        {onRename && (
          <DropdownMenuItem onSelect={() => onRename()}>
            <Pencil className="size-4" />
            Rename
          </DropdownMenuItem>
        )}
        {onArchive && (
          <DropdownMenuItem onSelect={() => onArchive()}>
            {archiveLabel === "Unarchive" ? <ArchiveRestore className="size-4" /> : <Archive className="size-4" />}
            {archiveLabel ?? "Archive"}
          </DropdownMenuItem>
        )}
        {onDelete && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem className="text-destructive focus:text-destructive" onSelect={() => onDelete()}>
              <Trash2 className="size-4" />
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
        <Loader2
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

export function ChatListItem({
  title,
  active,
  status,
  onClick,
  onRename,
  onArchive,
  onDelete,
  pinned,
  showPinIndicator = true,
  dragProps,
  onPin,
  archiveLabel,
  showChatIcon,
  routine,
  scheduledTask,
  project,
  lastActivity,
}: {
  title: string;
  active: boolean;
  status: RowState;
  showChatIcon?: boolean;
  /** The scheduled task that produced this chat, when known. */
  routine?: string;
  scheduledTask?: boolean;
  project?: boolean;
  lastActivity?: string;
  onClick: () => void;
  onRename?: (title: string) => void;
  onArchive?: () => void;
  onDelete?: () => void;
  pinned?: boolean;
  /** Show the resting pin icon next to the title. Omitted inside the Pinned
   *  section itself, where membership already communicates pinned state. */
  showPinIndicator?: boolean;
  dragProps?: Pick<HTMLAttributes<HTMLButtonElement>, "draggable" | "onDragStart" | "onDragEnd">;
  onPin?: () => void;
  /** Row-menu label for the archive action ("Unarchive" in the Archived
   * section); defaults to "Archive". */
  archiveLabel?: string;
}) {
  const [editing, setEditing] = useState(false);
  const [menuOpen, setMenuOpen] = useState(false);
  const hasActions = Boolean(onRename || onArchive || onDelete || onPin);
  const displayTitle = stripMarkdown(title);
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
      onContextMenu={
        hasActions
          ? (event) => {
              event.preventDefault();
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
        onClick={onClick}
        title={displayTitle}
        aria-current={active ? "page" : undefined}
        type="button"
        className="flex h-8 min-w-0 flex-1 items-center gap-1.5 pl-2 text-left outline-none"
      >
        {showChatIcon && <MessageCircle aria-hidden="true" className="mr-0.5 size-4 shrink-0 text-muted-foreground" />}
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
            <CalendarClock aria-label="Scheduled task run" className="size-3.5 shrink-0 text-muted-foreground" />
          )
        )}
        {onPin && pinned && showPinIndicator && <Pin aria-label="Pinned" className={`${PIN_INDICATOR} fill-current`} />}
        {lastActivity && (
          <time dateTime={lastActivity} className="shrink-0 whitespace-nowrap text-muted-foreground">
            {new Date(lastActivity).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}
          </time>
        )}
      </button>
      {hasActions && (
        <div className={ROW_ACTIONS}>
          <PinButton pinned={pinned} onPin={onPin} />
          <RowActions
            open={menuOpen}
            onOpenChange={setMenuOpen}
            onRename={onRename ? () => setEditing(true) : undefined}
            onArchive={onArchive}
            onDelete={onDelete}
            archiveLabel={archiveLabel}
            pinned={pinned}
            onPin={onPin}
          />
        </div>
      )}
    </div>
  );
}

/** Expandable project row with independent controls for its actions. */
export function ProjectHeader({
  name,
  folder,
  createdAt,
  machine,
  status,
  open,
  onToggle,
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
  folder: string;
  createdAt?: string;
  /** Machine and presence displayed on the standalone Projects page. */
  machine?: { name: string | null; online: boolean | undefined };
  /** Aggregate over the project's chats: the same status treatment the
   * chat rows use (generating spinner wins over the unread dot). */
  status: RowState;
  open?: boolean;
  onToggle: () => void;
  onRename: (name: string) => void;
  onArchive: () => void;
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
  const isCloudOnly = !folder && !machine?.name;
  const machineLabel =
    standalone &&
    (machine?.name ? (
      <span
        title={machine.name}
        className="flex w-32 min-w-0 max-w-[42%] shrink-0 items-center gap-1.5 text-sm text-muted-foreground"
      >
        {machine.online !== undefined && (
          <span
            role="img"
            aria-label={machine.online ? "Online" : "Offline"}
            className={`size-2 shrink-0 rounded-full ${machine.online ? "bg-emerald-500" : "bg-muted-foreground/40"}`}
          />
        )}
        <FadeTitle text={machine.name} fadeWidth={10} />
      </span>
    ) : isCloudOnly ? (
      <span
        title="Cloud project"
        className="flex w-32 min-w-0 max-w-[42%] shrink-0 items-center gap-1.5 text-sm text-muted-foreground"
      >
        <Cloud aria-hidden="true" className="size-3.5 shrink-0" />
        <FadeTitle text="Cloud" fadeWidth={10} />
      </span>
    ) : null);
  const workspaceButton = onOpenWorkspace && (
    <button
      type="button"
      title="Open project workspace"
      aria-label="Open project workspace"
      className={ROW_BUTTON}
      onClick={onOpenWorkspace}
    >
      <Layers aria-hidden="true" className="size-3.5" />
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
            if (v) onRename(v);
          }}
        />
      </div>
    );
  }
  return (
    <div
      className={`${ROW_FOCUS} group/row relative flex w-full items-center overflow-hidden rounded-lg text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-foreground ${standalone ? "pr-2" : "pr-1"}`}
      onContextMenu={(event) => {
        event.preventDefault();
        setMenuOpen(true);
      }}
    >
      <button
        {...dragProps}
        type="button"
        onClick={onToggle}
        aria-expanded={open}
        title={folder || "Cloud project"}
        className="flex h-9 min-w-0 flex-1 items-center gap-2 pl-2 text-left outline-none"
      >
        {standalone ? (
          machineLabel
        ) : open ? (
          <FolderOpen aria-hidden="true" className="size-4 shrink-0" />
        ) : (
          <Folder aria-hidden="true" className="size-4 shrink-0" />
        )}
        <span className="flex min-w-10 flex-1">
          <FadeTitle text={name} fadeWidth={10} />
        </span>
        {standalone && onPin && pinned && <Pin aria-label="Pinned" className={`${PIN_INDICATOR} fill-current`} />}
        <RowStatus status={status} />
        {standalone && createdAt && (
          <time dateTime={createdAt} className="shrink-0 whitespace-nowrap text-muted-foreground">
            {new Date(createdAt).toLocaleDateString(undefined, { dateStyle: "medium" })}
          </time>
        )}
      </button>
      {!standalone && newChatButton}
      {!standalone && pinned && <PinButton pinned onPin={onPin} />}
      <div className={ROW_ACTIONS}>
        {workspaceButton}
        {standalone && newChatButton}
        {standalone && <PinButton pinned={pinned} onPin={onPin} />}
        <RowActions
          open={menuOpen}
          onOpenChange={setMenuOpen}
          onOpenWorkspace={onOpenWorkspace}
          onRename={() => setEditing(true)}
          onArchive={onArchive}
          archiveLabel={archiveLabel}
          pinned={pinned}
          onPin={onPin}
        />
      </div>
    </div>
  );
}
