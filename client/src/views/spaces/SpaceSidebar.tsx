// Minimal, borderless Notion/Guild-native workspace sidebar for Spaces:
//   - Unified top bar aligned with the window chrome and DocumentViewer: [←] Title   🔍  ⋯  «
//   - Collapsible hairline search strip (toggled via 🔍, never clutters default view)
//   - Quiet header ghost icons (+, ↑, 📁+, ↕) matching Guild's rail.
//   - Full drag-and-drop for BOTH folders and documents: reorder before/after
//     siblings, nest folders into folders (with cycle protection), auto-expand
//     hovered folders, and drop onto root.

import {
  type DragEvent,
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  Add01Icon,
  ArrowDown01Icon,
  ArrowLeft02Icon,
  ArrowLeftDoubleIcon,
  ArrowRight01Icon,
  Cancel01Icon,
  Csv01Icon,
  Delete02Icon,
  Doc01Icon,
  Download01Icon,
  File01Icon,
  FileAddIcon,
  FileAudioIcon,
  FileCodeIcon,
  FileEmpty01Icon,
  FileImageIcon,
  FileVideoIcon,
  FileZipIcon,
  Folder01Icon,
  FolderAddIcon,
  FolderLibraryIcon,
  FolderOpenIcon,
  MoreHorizontalIcon,
  Pdf01Icon,
  PencilEdit01Icon,
  Ppt01Icon,
  RotateCcwIcon,
  Search01Icon,
  Share08Icon,
  Tick02Icon,
  Txt01Icon,
  UnfoldMoreIcon,
  Upload01Icon,
  Xls01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
import {
  CAPTION_BUTTONS_INSET_MOBILE,
  RAIL_TRAFFIC_LIGHTS_INSET,
  TOP_ROW,
  titleBarDragDeep,
} from "../../lib/titlebar";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import {
  type ContextMenuPoint,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  PointerContextMenu,
} from "@guild/ui/components/dropdown-menu";
import {
  downloadSpaceOriginal,
  type SpaceDocument,
  type SpaceFolder,
  type SpaceSearchHit,
  type SpaceSummary,
} from "../../lib/api/spaces";
import { classifyDocument, isDelimitedFile, isIndexingStatus, normalizedExt, stripSnippetHtml } from "./file-helpers";
import type { SpaceWorkspaceNavigateTarget } from "./SpacesPage";

export const INTERNAL_DOC_DRAG_MIME = "application/x-guild-space-doc";

type SpaceWorkspaceSyncListener = (spaceId: string) => void;
const spaceWorkspaceSyncListeners = new Set<SpaceWorkspaceSyncListener>();

/** Notifies mounted SpaceWorkspace / ActiveSpaceSidebarPanel instances that the
 *  cached SpaceDetail for `spaceId` changed locally (optimistic reorder or API mutation). */
export function notifySpaceWorkspaceChanged(spaceId: string): void {
  for (const listener of spaceWorkspaceSyncListeners) {
    listener(spaceId);
  }
}

export function subscribeSpaceWorkspaceChanged(listener: SpaceWorkspaceSyncListener): () => void {
  spaceWorkspaceSyncListeners.add(listener);
  return () => {
    spaceWorkspaceSyncListeners.delete(listener);
  };
}
const SIDEBAR_WIDTH_STORAGE_KEY = "guild.spaceSidebarWidth";
const SIDEBAR_MIN_WIDTH = 220;
const SIDEBAR_MAX_WIDTH = 480;
const SIDEBAR_DEFAULT_WIDTH = 264;

type DragItem = { kind: "folder" | "document"; id: string };
export type MoveTarget = { kind: "folder" | "document"; id: string; label: string; currentParentId: string | null };
type SidebarContextMenu =
  | { kind: "space"; point: ContextMenuPoint }
  | { kind: "tree"; point: ContextMenuPoint }
  | { kind: "folder"; folder: SpaceFolder; point: ContextMenuPoint }
  | { kind: "document"; doc: SpaceDocument; point: ContextMenuPoint }
  | { kind: "deleted-document"; doc: SpaceDocument; point: ContextMenuPoint };
type DropPosition = "before" | "inside" | "after";
type DropIndicator =
  | { targetType: "root" }
  | { targetType: "folder" | "document"; targetId: string; position: DropPosition };

function loadStoredSidebarWidth(): number {
  if (typeof window === "undefined") return SIDEBAR_DEFAULT_WIDTH;
  try {
    const raw = window.localStorage.getItem(SIDEBAR_WIDTH_STORAGE_KEY);
    if (!raw) return SIDEBAR_DEFAULT_WIDTH;
    const parsed = Number.parseInt(raw, 10);
    if (Number.isFinite(parsed)) {
      return Math.max(SIDEBAR_MIN_WIDTH, Math.min(SIDEBAR_MAX_WIDTH, parsed));
    }
  } catch {
    // Ignore storage failures.
  }
  return SIDEBAR_DEFAULT_WIDTH;
}

const DOC_EXTS = new Set(["doc", "docx", "odt", "rtf"]);
const PPT_EXTS = new Set(["ppt", "pptx", "odp", "key"]);
const AUDIO_EXTS = new Set(["mp3", "wav", "m4a", "aac", "ogg", "opus", "flac"]);
const VIDEO_EXTS = new Set(["mp4", "mov", "webm", "mkv", "avi", "m4v"]);
const ARCHIVE_EXTS = new Set(["zip", "tar", "gz", "tgz", "bz2", "xz", "7z", "rar"]);
const TXT_EXTS = new Set(["txt", "log"]);

export function FileTypeIcon({
  filename,
  contentType = "",
  fileExt = "",
  isMarkdown = false,
  className = "size-3.5",
}: {
  filename: string;
  contentType?: string;
  fileExt?: string;
  isMarkdown?: boolean;
  className?: string;
}) {
  const cls = `${className} shrink-0 text-muted-foreground`;
  const doc = { filename, content_type: contentType, file_ext: fileExt, is_markdown: isMarkdown };
  const ext = normalizedExt(doc);
  const ct = contentType.split(";", 1)[0].trim().toLowerCase();
  const kind = classifyDocument(doc);

  if (kind === "markdown") return <Icon icon={File01Icon} className={cls} aria-hidden="true" />;
  if (kind === "pdf") return <Icon icon={Pdf01Icon} className={cls} aria-hidden="true" />;
  if (kind === "image") return <Icon icon={FileImageIcon} className={cls} aria-hidden="true" />;
  if (kind === "tabular") {
    return isDelimitedFile(doc) ? (
      <Icon icon={Csv01Icon} className={cls} aria-hidden="true" />
    ) : (
      <Icon icon={Xls01Icon} className={cls} aria-hidden="true" />
    );
  }
  if (
    DOC_EXTS.has(ext) ||
    ct === "application/msword" ||
    ct === "application/vnd.openxmlformats-officedocument.wordprocessingml.document" ||
    ct === "application/vnd.oasis.opendocument.text" ||
    ct === "application/rtf"
  ) {
    return <Icon icon={Doc01Icon} className={cls} aria-hidden="true" />;
  }
  if (
    PPT_EXTS.has(ext) ||
    ct === "application/vnd.ms-powerpoint" ||
    ct === "application/vnd.openxmlformats-officedocument.presentationml.presentation" ||
    ct === "application/vnd.oasis.opendocument.presentation"
  ) {
    return <Icon icon={Ppt01Icon} className={cls} aria-hidden="true" />;
  }
  if (AUDIO_EXTS.has(ext) || ct.startsWith("audio/"))
    return <Icon icon={FileAudioIcon} className={cls} aria-hidden="true" />;
  if (VIDEO_EXTS.has(ext) || ct.startsWith("video/"))
    return <Icon icon={FileVideoIcon} className={cls} aria-hidden="true" />;
  if (ARCHIVE_EXTS.has(ext) || ct === "application/zip" || ct === "application/gzip" || ct === "application/x-tar") {
    return <Icon icon={FileZipIcon} className={cls} aria-hidden="true" />;
  }
  if (TXT_EXTS.has(ext) || ct === "text/plain") return <Icon icon={Txt01Icon} className={cls} aria-hidden="true" />;
  if (kind === "code") return <Icon icon={FileCodeIcon} className={cls} aria-hidden="true" />;
  return <Icon icon={FileEmpty01Icon} className={cls} aria-hidden="true" />;
}

export function DocTypeIcon({ doc, className = "size-3.5" }: { doc: SpaceDocument; className?: string }) {
  return (
    <FileTypeIcon
      filename={doc.filename}
      contentType={doc.content_type}
      fileExt={doc.file_ext}
      isMarkdown={doc.is_markdown}
      className={className}
    />
  );
}

export function DocStatusDot({ status }: { status: SpaceDocument["status"] }) {
  if (status === "ready") return null;
  if (isIndexingStatus(status)) {
    return (
      <span
        className="size-1.5 shrink-0 animate-pulse rounded-full bg-amber-500"
        title="Indexing in progress"
        aria-label="Indexing"
      />
    );
  }
  if (status === "failed") {
    return (
      <span className="size-1.5 shrink-0 rounded-full bg-destructive" title="Indexing failed" aria-label="Failed" />
    );
  }
  return null;
}

export function MoveToFolderDialog({
  target,
  spaceName,
  folders,
  isDescendantFolder,
  onClose,
  onMove,
}: {
  target: MoveTarget | null;
  spaceName: string;
  folders: SpaceFolder[];
  isDescendantFolder: (ancestorId: string, candidateId: string | null) => boolean;
  onClose: () => void;
  onMove: (targetParentId: string | null) => void;
}) {
  const [query, setQuery] = useState("");
  const [selectedParentId, setSelectedParentId] = useState<string | null>(null);
  const [expanded, setExpanded] = useState<Record<string, boolean>>({});

  useEffect(() => {
    if (!target) return;
    setQuery("");
    setSelectedParentId(target.currentParentId);
    // Expand ancestors of current location so user immediately sees where the item lives.
    const byId = new Map<string, SpaceFolder>();
    for (const f of folders) byId.set(f.id, f);
    const nextExpanded: Record<string, boolean> = {};
    let cur = target.currentParentId;
    const seen = new Set<string>();
    while (cur && !seen.has(cur)) {
      seen.add(cur);
      const parent = byId.get(cur)?.parent_id ?? null;
      if (parent) nextExpanded[parent] = true;
      cur = parent;
    }
    setExpanded(nextExpanded);
  }, [target, folders]);

  const byParent = useMemo(() => {
    const map = new Map<string | null, SpaceFolder[]>();
    const sorted = [...folders].sort(
      (a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0) || a.name.localeCompare(b.name),
    );
    for (const f of sorted) {
      const key = f.parent_id ?? null;
      const list = map.get(key) ?? [];
      list.push(f);
      map.set(key, list);
    }
    return map;
  }, [folders]);

  const needle = query.trim().toLowerCase();

  const visibleFolderIds = useMemo(() => {
    if (!needle) return null;
    const byId = new Map<string, SpaceFolder>();
    for (const f of folders) byId.set(f.id, f);
    const set = new Set<string>();
    for (const f of folders) {
      if (f.name.toLowerCase().includes(needle)) {
        let cur: string | null = f.id;
        while (cur && !set.has(cur)) {
          set.add(cur);
          cur = byId.get(cur)?.parent_id ?? null;
        }
      }
    }
    return set;
  }, [folders, needle]);

  const isDisabledFolder = (folderId: string): boolean =>
    Boolean(target && target.kind === "folder" && isDescendantFolder(target.id, folderId));

  const confirmMove = (destId: string | null) => {
    if (!target) return;
    if (destId === target.currentParentId) {
      onClose();
      return;
    }
    onMove(destId);
    onClose();
  };

  const renderBranch = (parentId: string | null, depth = 0) => {
    const children = (byParent.get(parentId) ?? []).filter((f) => !visibleFolderIds || visibleFolderIds.has(f.id));
    if (children.length === 0) return null;

    return (
      <div className={depth > 0 ? "ml-4 space-y-0.5 border-l border-border/60 pl-1.5" : "space-y-0.5"}>
        {children.map((folder) => {
          const disabled = isDisabledFolder(folder.id);
          const subKids = (byParent.get(folder.id) ?? []).filter(
            (f) => !visibleFolderIds || visibleFolderIds.has(f.id),
          );
          const hasKids = subKids.length > 0;
          const isOpen = Boolean(needle) || Boolean(expanded[folder.id]);
          const isSelected = selectedParentId === folder.id;
          const isCurrent = target?.currentParentId === folder.id;

          return (
            <div key={folder.id}>
              <div
                className={`flex items-center gap-0.5 rounded-md px-1 py-1 text-sm transition-colors ${
                  disabled
                    ? "cursor-not-allowed opacity-40"
                    : isSelected
                      ? "bg-accent font-medium text-accent-foreground"
                      : "text-foreground/85 hover:bg-muted/70 hover:text-foreground"
                }`}
              >
                {hasKids ? (
                  <button
                    type="button"
                    aria-label={isOpen ? "Collapse folder" : "Expand folder"}
                    onClick={() => setExpanded((prev) => ({ ...prev, [folder.id]: !prev[folder.id] }))}
                    className="flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:text-foreground"
                  >
                    {isOpen ? (
                      <Icon icon={ArrowDown01Icon} className="size-3.5" />
                    ) : (
                      <Icon icon={ArrowRight01Icon} className="size-3.5" />
                    )}
                  </button>
                ) : (
                  <span className="size-5 shrink-0" aria-hidden="true" />
                )}
                <button
                  type="button"
                  disabled={disabled}
                  onClick={() => setSelectedParentId(folder.id)}
                  onDoubleClick={() => {
                    if (!disabled) confirmMove(folder.id);
                  }}
                  className="flex min-w-0 flex-1 items-center gap-2 py-0.5 pr-1.5 text-left"
                >
                  {isOpen && hasKids ? (
                    <Icon icon={FolderOpenIcon} className="size-3.5 shrink-0 text-muted-foreground" />
                  ) : (
                    <Icon icon={Folder01Icon} className="size-3.5 shrink-0 text-muted-foreground" />
                  )}
                  <FadeText className="flex-1" fadeWidth={14}>
                    {folder.name}
                  </FadeText>
                  {isCurrent && <span className="shrink-0 text-sm text-muted-foreground">Current</span>}
                  {isSelected && <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" />}
                </button>
              </div>
              {hasKids && isOpen && renderBranch(folder.id, depth + 1)}
            </div>
          );
        })}
      </div>
    );
  };

  const unchanged = !target || selectedParentId === target.currentParentId;
  const rootMatches = !needle || `${spaceName} root`.toLowerCase().includes(needle);

  return (
    <Dialog open={target !== null} onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="w-[calc(100vw-2rem)] max-w-md gap-0 overflow-hidden p-0">
        <DialogHeader className="border-b border-border/70 px-5 py-4 pr-11">
          <DialogTitle className="min-w-0 text-base font-semibold">
            <FadeText>{`Move “${target?.label ?? ""}”`}</FadeText>
          </DialogTitle>
          <DialogDescription className="text-sm">Choose a destination folder in {spaceName}.</DialogDescription>
        </DialogHeader>

        {/* Hairline filter strip */}
        <div className="flex items-center gap-2 border-b border-border/70 px-4 py-2">
          <Icon icon={Search01Icon} className="size-3.5 shrink-0 text-muted-foreground/80" />
          <input
            type="text"
            role="searchbox"
            autoComplete="off"
            autoFocus
            aria-label="Filter destination folders"
            placeholder="Filter folders…"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            className="guild-plain-input min-w-0 flex-1 border-0 bg-transparent text-sm text-foreground outline-none focus:outline-none focus-visible:outline-none focus-visible:ring-0 placeholder:text-muted-foreground/70"
          />
          {query && (
            <button
              type="button"
              aria-label="Clear folder filter"
              onClick={() => setQuery("")}
              className="inline-flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
            >
              <Icon icon={Cancel01Icon} className="size-3.5" />
            </button>
          )}
        </div>

        {/* Hierarchical folder tree */}
        <div data-scrollable className="max-h-72 min-h-40 overflow-y-auto overscroll-none px-3 py-2.5">
          {rootMatches && (
            <button
              type="button"
              onClick={() => setSelectedParentId(null)}
              onDoubleClick={() => confirmMove(null)}
              className={`mb-1 flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-sm transition-colors ${
                selectedParentId === null
                  ? "bg-accent font-medium text-accent-foreground"
                  : "text-foreground/85 hover:bg-muted/70 hover:text-foreground"
              }`}
            >
              <Icon icon={Folder01Icon} className="size-3.5 shrink-0 text-muted-foreground" />
              <FadeText className="flex-1" fadeWidth={14}>
                {`${spaceName} (root)`}
              </FadeText>
              {target?.currentParentId === null && (
                <span className="shrink-0 text-sm text-muted-foreground">Current</span>
              )}
              {selectedParentId === null && <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" />}
            </button>
          )}

          {renderBranch(null)}

          {visibleFolderIds && visibleFolderIds.size === 0 && !rootMatches && (
            <p className="py-8 text-center text-sm text-muted-foreground">No folders match “{query.trim()}”.</p>
          )}
        </div>

        <DialogFooter className="border-t border-border/70 px-4 py-3">
          <Button type="button" variant="ghost" size="sm" onClick={onClose}>
            Cancel
          </Button>
          <Button type="button" size="sm" disabled={unchanged} onClick={() => confirmMove(selectedParentId)}>
            Move here
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export interface SpaceSidebarProps {
  space: SpaceSummary;
  displayTitle?: string;
  surface?: "space" | "project";
  /** When true, mounts directly inside ThreadSidebar's contextual column without
   *  creating a second `<aside>`, resize handle, or redundant `←` back button. */
  embedded?: boolean;
  /** Optional trailing controls for the embedded header (e.g. mobile drawer close button). */
  trailingHeaderActions?: ReactNode;
  folders: SpaceFolder[];
  documents: SpaceDocument[];
  selectedFolderId?: string | null;
  selectedDocId?: string | null;
  hasOpenDoc: boolean;
  collapsed: boolean;
  onToggleCollapsed: () => void;
  expandedFolders: Record<string, boolean>;
  onToggleFolderExpanded: (folderId: string) => void;
  onEnsureFolderExpanded: (folderId: string) => void;
  onSetAllFoldersExpanded?: (expanded: boolean) => void;
  filterText: string;
  onFilterTextChange: (value: string) => void;
  debouncedFilter: string;
  inSpaceHits: SpaceSearchHit[] | null;
  inSpaceSearching: boolean;
  childrenFolders: (parentId: string | null) => SpaceFolder[];
  childrenDocs: (folderId: string | null) => SpaceDocument[];
  uploadProgress: { done: number; total: number; current: string } | null;
  creatingPage: boolean;
  onBack?: () => void;
  onNavigate: (next: SpaceWorkspaceNavigateTarget, opts?: { replace?: boolean }) => void;
  onOpenShare?: () => void;
  onOpenEditSpace?: () => void;
  onOpenDeleteSpace?: () => void;
  onCreateInstantPage: (folderId: string | null) => void;
  onTriggerUploadFiles: (folderId: string | null) => void;
  onTriggerUploadFolder: (folderId: string | null) => void;
  onOpenNewFolder: (parentId: string | null) => void;
  onRenameFolder: (folder: SpaceFolder) => void;
  onDeleteFolder: (folder: SpaceFolder) => void;
  onMoveDocument: (docId: string, targetFolderId: string | null) => void;
  onReorderItem?: (payload: {
    kind: "folder" | "document";
    id: string;
    targetParentId: string | null;
    orderedIds: string[];
  }) => void;
  onDeleteDocument?: (doc: SpaceDocument) => void;
  onReplaceDocument?: (doc: SpaceDocument) => void;
  showDeleted?: boolean;
  onToggleShowDeleted?: () => void;
  isAdmin?: boolean;
  onRestoreDocument?: (doc: SpaceDocument) => void;
  onPermanentDeleteDocument?: (doc: SpaceDocument) => void;
  onRestoreSpace?: () => void;
  onPermanentDeleteSpace?: () => void;
}

export function SpaceSidebar({
  space,
  displayTitle,
  surface = "space",
  embedded = false,
  trailingHeaderActions,
  folders,
  documents,
  selectedFolderId,
  selectedDocId,
  hasOpenDoc,
  collapsed,
  onToggleCollapsed,
  expandedFolders,
  onToggleFolderExpanded,
  onEnsureFolderExpanded,
  onSetAllFoldersExpanded,
  filterText,
  onFilterTextChange,
  debouncedFilter,
  inSpaceHits,
  inSpaceSearching,
  childrenFolders,
  childrenDocs,
  uploadProgress,
  creatingPage,
  onBack,
  onNavigate,
  onOpenShare,
  onOpenEditSpace,
  onOpenDeleteSpace,
  onCreateInstantPage,
  onTriggerUploadFiles,
  onTriggerUploadFolder,
  onOpenNewFolder,
  onRenameFolder,
  onDeleteFolder,
  onMoveDocument,
  onReorderItem,
  onDeleteDocument,
  onReplaceDocument,
  showDeleted = false,
  onToggleShowDeleted,
  isAdmin = false,
  onRestoreDocument,
  onPermanentDeleteDocument,
  onRestoreSpace,
  onPermanentDeleteSpace,
}: SpaceSidebarProps) {
  const isProject = surface === "project";
  const sidebarTitle = displayTitle?.trim() || space.name;
  const isSpaceTrashed = Boolean(space.deleted_at);
  const canEdit = Boolean(space.can_edit && !isSpaceTrashed);
  const canPermanentlyDelete = isAdmin || Boolean(space.can_permanently_delete);

  const [sidebarWidth, setSidebarWidth] = useState<number>(loadStoredSidebarWidth);
  const [resizing, setResizing] = useState(false);
  const [searchOpen, setSearchOpen] = useState(false);
  const [deletedSectionOpen, setDeletedSectionOpen] = useState(true);
  const [moveTarget, setMoveTarget] = useState<MoveTarget | null>(null);
  const [contextMenu, setContextMenu] = useState<SidebarContextMenu | null>(null);
  const [draggingItem, setDraggingItem] = useState<DragItem | null>(null);
  const [dropIndicator, setDropIndicator] = useState<DropIndicator | null>(null);

  const widthRef = useRef(sidebarWidth);
  widthRef.current = sidebarWidth;
  const draggingRef = useRef<DragItem | null>(null);
  const hoverExpandTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const hoverExpandFolderRef = useRef<string | null>(null);
  const searchInputRef = useRef<HTMLInputElement | null>(null);

  const isSearchVisible = searchOpen || filterText.length > 0;

  useEffect(() => {
    if (resizing) return;
    try {
      window.localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, String(sidebarWidth));
    } catch {
      // Ignore storage failures.
    }
  }, [sidebarWidth, resizing]);

  const clearHoverExpand = useCallback(() => {
    if (hoverExpandTimerRef.current !== null) {
      clearTimeout(hoverExpandTimerRef.current);
      hoverExpandTimerRef.current = null;
    }
    hoverExpandFolderRef.current = null;
  }, []);

  useEffect(() => clearHoverExpand, [clearHoverExpand]);

  const startResize = (e: ReactPointerEvent<HTMLDivElement>) => {
    e.preventDefault();
    const startX = e.clientX;
    const startWidth = widthRef.current;
    setResizing(true);

    const onMove = (ev: PointerEvent) => {
      const delta = ev.clientX - startX;
      const next = Math.max(SIDEBAR_MIN_WIDTH, Math.min(SIDEBAR_MAX_WIDTH, Math.round(startWidth + delta)));
      setSidebarWidth(next);
    };

    const onUp = () => {
      setResizing(false);
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onUp);
      window.removeEventListener("pointercancel", onUp);
    };

    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", onUp);
    window.addEventListener("pointercancel", onUp);
  };

  const needle = filterText.trim().toLowerCase();
  const activeDocuments = useMemo(() => documents.filter((d) => !d.deleted_at), [documents]);
  const deletedDocuments = useMemo(
    () =>
      documents
        .filter((d) => Boolean(d.deleted_at))
        .filter((d) => !needle || `${d.title} ${d.filename}`.toLowerCase().includes(needle))
        .sort((a, b) => (b.deleted_at ?? "").localeCompare(a.deleted_at ?? "") || a.title.localeCompare(b.title)),
    [documents, needle],
  );
  const activeFolderId =
    selectedFolderId ?? (selectedDocId ? (documents.find((d) => d.id === selectedDocId)?.folder_id ?? null) : null);

  const isDescendantFolder = useCallback(
    (ancestorId: string, candidateId: string | null): boolean => {
      if (!candidateId) return false;
      if (ancestorId === candidateId) return true;
      const byId = new Map<string, SpaceFolder>();
      for (const f of folders) byId.set(f.id, f);
      let cur: string | null = candidateId;
      const seen = new Set<string>();
      while (cur && !seen.has(cur)) {
        if (cur === ancestorId) return true;
        seen.add(cur);
        cur = byId.get(cur)?.parent_id ?? null;
      }
      return false;
    },
    [folders],
  );

  const isInternalDrag = (e: DragEvent): boolean =>
    Boolean(draggingRef.current) || e.dataTransfer.types.includes(INTERNAL_DOC_DRAG_MIME);

  const parseDraggedItem = (e: DragEvent): DragItem | null => {
    if (draggingRef.current) return draggingRef.current;
    const raw = e.dataTransfer.getData(INTERNAL_DOC_DRAG_MIME);
    if (!raw) return null;
    try {
      const parsed = JSON.parse(raw) as Partial<DragItem>;
      if ((parsed.kind === "folder" || parsed.kind === "document") && typeof parsed.id === "string") {
        return { kind: parsed.kind, id: parsed.id };
      }
    } catch {
      return { kind: "document", id: raw };
    }
    return null;
  };

  const handleDragStart = (e: DragEvent, item: DragItem, label: string) => {
    if (!canEdit) return;
    e.stopPropagation();
    draggingRef.current = item;
    setDraggingItem(item);
    e.dataTransfer.effectAllowed = "move";
    e.dataTransfer.setData(INTERNAL_DOC_DRAG_MIME, JSON.stringify(item));
    e.dataTransfer.setData("text/plain", label);
  };

  const handleDragEnd = () => {
    draggingRef.current = null;
    setDraggingItem(null);
    setDropIndicator(null);
    clearHoverExpand();
  };

  const commitReorder = (
    item: DragItem,
    targetParentId: string | null,
    insertBeforeId?: string | null,
    insertAfterId?: string | null,
  ) => {
    if (item.kind === "folder" && isDescendantFolder(item.id, targetParentId)) {
      return;
    }

    const siblings =
      item.kind === "folder"
        ? childrenFolders(targetParentId)
            .map((f) => f.id)
            .filter((id) => id !== item.id)
        : childrenDocs(targetParentId)
            .map((d) => d.id)
            .filter((id) => id !== item.id);

    let ordered: string[];
    if (insertBeforeId) {
      const idx = siblings.indexOf(insertBeforeId);
      ordered = idx >= 0 ? [...siblings.slice(0, idx), item.id, ...siblings.slice(idx)] : [item.id, ...siblings];
    } else if (insertAfterId) {
      const idx = siblings.indexOf(insertAfterId);
      ordered =
        idx >= 0 ? [...siblings.slice(0, idx + 1), item.id, ...siblings.slice(idx + 1)] : [...siblings, item.id];
    } else {
      ordered = [...siblings, item.id];
    }

    if (targetParentId) {
      onEnsureFolderExpanded(targetParentId);
    }

    if (onReorderItem) {
      onReorderItem({
        kind: item.kind,
        id: item.id,
        targetParentId,
        orderedIds: ordered,
      });
    } else if (item.kind === "document") {
      onMoveDocument(item.id, targetParentId);
    }
  };

  const handleFolderDragOver = (e: DragEvent, folder: SpaceFolder) => {
    if (!canEdit || !isInternalDrag(e)) return;
    const item = draggingRef.current;
    if (item?.kind === "folder" && isDescendantFolder(item.id, folder.id)) return;

    e.preventDefault();
    e.stopPropagation();
    e.dataTransfer.dropEffect = "move";

    const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
    const relY = (e.clientY - rect.top) / Math.max(1, rect.height);

    let position: DropPosition = "inside";
    if (item?.kind === "folder") {
      if (relY < 0.25) position = "before";
      else if (relY > 0.75) position = "after";
      else position = "inside";
    }

    if (position === "inside") {
      if (hoverExpandFolderRef.current !== folder.id) {
        clearHoverExpand();
        hoverExpandFolderRef.current = folder.id;
        hoverExpandTimerRef.current = setTimeout(() => {
          onEnsureFolderExpanded(folder.id);
        }, 450);
      }
    } else {
      clearHoverExpand();
    }

    setDropIndicator({ targetType: "folder", targetId: folder.id, position });
  };

  const handleFolderDrop = (e: DragEvent, folder: SpaceFolder) => {
    if (!canEdit || !isInternalDrag(e)) return;
    e.preventDefault();
    e.stopPropagation();

    const item = parseDraggedItem(e);
    const indicator = dropIndicator;
    handleDragEnd();
    if (!item) return;

    const pos = indicator?.targetType === "folder" && indicator.targetId === folder.id ? indicator.position : "inside";

    if (item.kind === "folder" && pos === "before") {
      commitReorder(item, folder.parent_id ?? null, folder.id, null);
    } else if (item.kind === "folder" && pos === "after") {
      commitReorder(item, folder.parent_id ?? null, null, folder.id);
    } else {
      commitReorder(item, folder.id, null, null);
    }
  };

  const handleDocDragOver = (e: DragEvent, doc: SpaceDocument) => {
    if (!canEdit || !isInternalDrag(e)) return;
    const item = draggingRef.current;
    if (item?.kind === "document" && item.id === doc.id) return;
    if (item?.kind === "folder" && isDescendantFolder(item.id, doc.folder_id ?? null)) return;

    e.preventDefault();
    e.stopPropagation();
    e.dataTransfer.dropEffect = "move";
    clearHoverExpand();

    const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
    const relY = (e.clientY - rect.top) / Math.max(1, rect.height);
    const position: DropPosition = relY < 0.5 ? "before" : "after";
    setDropIndicator({ targetType: "document", targetId: doc.id, position });
  };

  const handleDocDrop = (e: DragEvent, doc: SpaceDocument) => {
    if (!canEdit || !isInternalDrag(e)) return;
    e.preventDefault();
    e.stopPropagation();

    const item = parseDraggedItem(e);
    const indicator = dropIndicator;
    handleDragEnd();
    if (!item) return;

    if (item.kind === "document") {
      if (item.id === doc.id) return;
      const pos = indicator?.targetType === "document" && indicator.targetId === doc.id ? indicator.position : "after";
      commitReorder(item, doc.folder_id ?? null, pos === "before" ? doc.id : null, pos === "after" ? doc.id : null);
    } else {
      // Dropping a folder onto a doc places that folder into the doc's parent folder.
      commitReorder(item, doc.folder_id ?? null, null, null);
    }
  };

  const handleRootDragOver = (e: DragEvent) => {
    if (!canEdit || !isInternalDrag(e)) return;
    e.preventDefault();
    e.stopPropagation();
    e.dataTransfer.dropEffect = "move";
    clearHoverExpand();
    setDropIndicator({ targetType: "root" });
  };

  const handleRootDrop = (e: DragEvent) => {
    if (!canEdit || !isInternalDrag(e)) return;
    e.preventDefault();
    e.stopPropagation();
    const item = parseDraggedItem(e);
    handleDragEnd();
    if (!item) return;
    commitReorder(item, null, null, null);
  };

  const anyFolderExpanded = folders.some((f) => Boolean(expandedFolders[f.id]));
  const showShareItem = !isProject && !isSpaceTrashed && Boolean(onOpenShare);
  const showEditSpaceItem = !isProject && canEdit && Boolean(onOpenEditSpace);
  const showDeleteSpaceItem = !isProject && !isSpaceTrashed && space.can_delete && Boolean(onOpenDeleteSpace);
  const showRestoreSpaceItem = !isProject && isSpaceTrashed && Boolean(space.can_manage && onRestoreSpace);
  const showPermanentDeleteSpaceItem =
    !isProject && isSpaceTrashed && canPermanentlyDelete && Boolean(onPermanentDeleteSpace);
  const hasHeaderMenu =
    showShareItem ||
    showEditSpaceItem ||
    canEdit ||
    Boolean(onToggleShowDeleted) ||
    showDeleteSpaceItem ||
    showRestoreSpaceItem ||
    showPermanentDeleteSpaceItem;

  const renderSpaceMenuItems = () => (
    <>
      {showShareItem && onOpenShare && (
        <DropdownMenuItem onSelect={onOpenShare} className="text-sm">
          <Icon icon={Share08Icon} className="size-3.5" />
          Share &amp; settings
        </DropdownMenuItem>
      )}
      {showEditSpaceItem && onOpenEditSpace && (
        <DropdownMenuItem onSelect={onOpenEditSpace} className="text-sm">
          <Icon icon={PencilEdit01Icon} className="size-3.5" />
          Rename &amp; description
        </DropdownMenuItem>
      )}
      {canEdit && (
        <>
          {(showShareItem || showEditSpaceItem) && <DropdownMenuSeparator />}
          <DropdownMenuItem onSelect={() => onOpenNewFolder(activeFolderId)} className="text-sm">
            <Icon icon={FolderAddIcon} className="size-3.5" />
            New folder
          </DropdownMenuItem>
          <DropdownMenuItem onSelect={() => onTriggerUploadFiles(activeFolderId)} className="text-sm">
            <Icon icon={Upload01Icon} className="size-3.5" />
            Upload files
          </DropdownMenuItem>
          <DropdownMenuItem onSelect={() => onTriggerUploadFolder(activeFolderId)} className="text-sm">
            <Icon icon={FolderLibraryIcon} className="size-3.5" />
            Upload folder
          </DropdownMenuItem>
        </>
      )}
      {onToggleShowDeleted && (
        <>
          {(showShareItem || showEditSpaceItem || canEdit) && <DropdownMenuSeparator />}
          <DropdownMenuItem onSelect={onToggleShowDeleted} className="text-sm">
            <Icon icon={Delete02Icon} className="size-3.5" />
            <span>Show deleted</span>
            {showDeleted && <Icon icon={Tick02Icon} className="ml-auto size-3.5" />}
          </DropdownMenuItem>
        </>
      )}
      {showRestoreSpaceItem && onRestoreSpace && (
        <>
          <DropdownMenuSeparator />
          <DropdownMenuItem onSelect={onRestoreSpace} className="text-sm">
            <Icon icon={RotateCcwIcon} className="size-3.5" />
            Restore space
          </DropdownMenuItem>
        </>
      )}
      {showPermanentDeleteSpaceItem && onPermanentDeleteSpace && (
        <>
          {!showRestoreSpaceItem && <DropdownMenuSeparator />}
          <DropdownMenuItem
            onSelect={onPermanentDeleteSpace}
            className="text-sm text-destructive focus:text-destructive"
          >
            <Icon icon={Delete02Icon} className="size-3.5" />
            Delete permanently
          </DropdownMenuItem>
        </>
      )}
      {showDeleteSpaceItem && onOpenDeleteSpace && (
        <>
          <DropdownMenuSeparator />
          <DropdownMenuItem onSelect={onOpenDeleteSpace} className="text-sm text-destructive focus:text-destructive">
            <Icon icon={Delete02Icon} className="size-3.5" />
            Move to trash
          </DropdownMenuItem>
        </>
      )}
    </>
  );

  const renderFolderMenuItems = (folder: SpaceFolder, includeCreate = false) => (
    <>
      {includeCreate && (
        <>
          <DropdownMenuItem onSelect={() => onCreateInstantPage(folder.id)} className="text-sm">
            <Icon icon={FileAddIcon} className="size-3.5" />
            New page
          </DropdownMenuItem>
          <DropdownMenuItem onSelect={() => onTriggerUploadFiles(folder.id)} className="text-sm">
            <Icon icon={Upload01Icon} className="size-3.5" />
            Upload files
          </DropdownMenuItem>
        </>
      )}
      <DropdownMenuItem onSelect={() => onOpenNewFolder(folder.id)} className="text-sm">
        <Icon icon={FolderAddIcon} className="size-3.5" />
        New subfolder
      </DropdownMenuItem>
      {includeCreate && <DropdownMenuSeparator />}
      <DropdownMenuItem onSelect={() => onRenameFolder(folder)} className="text-sm">
        <Icon icon={PencilEdit01Icon} className="size-3.5" />
        Rename
      </DropdownMenuItem>
      {(folders.length > 1 || Boolean(folder.parent_id)) && (
        <DropdownMenuItem
          onSelect={() =>
            setMoveTarget({
              kind: "folder",
              id: folder.id,
              label: folder.name,
              currentParentId: folder.parent_id ?? null,
            })
          }
          className="text-sm"
        >
          <Icon icon={FolderAddIcon} className="size-3.5" />
          Move to…
        </DropdownMenuItem>
      )}
      <DropdownMenuSeparator />
      <DropdownMenuItem
        onSelect={() => onDeleteFolder(folder)}
        className="text-sm text-destructive focus:text-destructive"
      >
        <Icon icon={Delete02Icon} className="size-3.5" />
        Delete folder
      </DropdownMenuItem>
    </>
  );

  const renderDocMenuItems = (doc: SpaceDocument) => (
    <>
      {classifyDocument(doc) === "markdown" ? (
        canEdit && (
          <DropdownMenuItem
            onSelect={() => onNavigate({ spaceId: space.id, docId: doc.id, folderId: null, mode: "edit" })}
            className="text-sm"
          >
            <Icon icon={PencilEdit01Icon} className="size-3.5" />
            Edit
          </DropdownMenuItem>
        )
      ) : (
        <>
          <DropdownMenuItem
            onSelect={() =>
              void downloadSpaceOriginal(doc.id, doc.filename, {
                includeDeleted: Boolean(space.deleted_at || doc.deleted_at),
              })
            }
            className="text-sm"
          >
            <Icon icon={Download01Icon} className="size-3.5" />
            Download
          </DropdownMenuItem>
          {canEdit && onReplaceDocument && (
            <DropdownMenuItem onSelect={() => onReplaceDocument(doc)} className="text-sm">
              <Icon icon={Upload01Icon} className="size-3.5" />
              Replace file
            </DropdownMenuItem>
          )}
        </>
      )}
      {canEdit && folders.length > 0 && (
        <DropdownMenuItem
          onSelect={() =>
            setMoveTarget({
              kind: "document",
              id: doc.id,
              label: doc.title,
              currentParentId: doc.folder_id ?? null,
            })
          }
          className="text-sm"
        >
          <Icon icon={FolderAddIcon} className="size-3.5" />
          Move to…
        </DropdownMenuItem>
      )}
      {canEdit && onDeleteDocument && (
        <>
          <DropdownMenuSeparator />
          <DropdownMenuItem
            onSelect={() => onDeleteDocument(doc)}
            className="text-sm text-destructive focus:text-destructive"
          >
            <Icon icon={Delete02Icon} className="size-3.5" />
            Move to trash
          </DropdownMenuItem>
        </>
      )}
    </>
  );

  const renderDeletedDocMenuItems = (doc: SpaceDocument) => {
    const canRestoreDoc = Boolean(space.can_edit && !isSpaceTrashed && onRestoreDocument);
    const canPermDeleteDoc = Boolean(canPermanentlyDelete && onPermanentDeleteDocument);
    return (
      <>
        <DropdownMenuItem
          onSelect={() => onNavigate({ spaceId: space.id, docId: doc.id, folderId: null, showDeleted: true })}
          className="text-sm"
        >
          <DocTypeIcon doc={doc} className="size-3.5" />
          Open
        </DropdownMenuItem>
        {canRestoreDoc && onRestoreDocument && (
          <DropdownMenuItem onSelect={() => onRestoreDocument(doc)} className="text-sm">
            <Icon icon={RotateCcwIcon} className="size-3.5" />
            Restore
          </DropdownMenuItem>
        )}
        {canPermDeleteDoc && onPermanentDeleteDocument && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem
              onSelect={() => onPermanentDeleteDocument(doc)}
              className="text-sm text-destructive focus:text-destructive"
            >
              <Icon icon={Delete02Icon} className="size-3.5" />
              Delete permanently
            </DropdownMenuItem>
          </>
        )}
      </>
    );
  };

  const renderTree = (parentId: string | null, depth = 0) => {
    const subFolders = childrenFolders(parentId);
    const docs = childrenDocs(parentId).filter((d) => !d.deleted_at);

    return (
      <div className={depth > 0 ? "ml-3 space-y-0.5 border-l border-border/50 pl-1.5" : "space-y-0.5"}>
        {subFolders.map((folder) => {
          const isExpanded = Boolean(needle) || Boolean(expandedFolders[folder.id]);
          const isSelected = selectedFolderId === folder.id && !selectedDocId;
          const isDraggingThis = draggingItem?.kind === "folder" && draggingItem.id === folder.id;
          const dropPos =
            dropIndicator?.targetType === "folder" && dropIndicator.targetId === folder.id
              ? dropIndicator.position
              : null;
          const directCount =
            childrenFolders(folder.id).length + childrenDocs(folder.id).filter((d) => !d.deleted_at).length;

          return (
            <div key={folder.id} className="relative">
              {dropPos === "before" && (
                <div
                  aria-hidden="true"
                  className="pointer-events-none absolute -top-0.5 right-1 left-2 z-20 h-0.5 rounded-full bg-primary"
                />
              )}

              <div
                draggable={
                  canEdit &&
                  !(
                    typeof window !== "undefined" &&
                    typeof window.matchMedia === "function" &&
                    window.matchMedia("(pointer: coarse)").matches
                  )
                }
                onDragStart={(e) => handleDragStart(e, { kind: "folder", id: folder.id }, folder.name)}
                onDragEnd={handleDragEnd}
                onDragOver={(e) => handleFolderDragOver(e, folder)}
                onDrop={(e) => handleFolderDrop(e, folder)}
                onContextMenu={
                  canEdit
                    ? (e) => {
                        e.preventDefault();
                        e.stopPropagation();
                        setContextMenu({ kind: "folder", folder, point: { x: e.clientX, y: e.clientY } });
                      }
                    : undefined
                }
                className={`group relative flex items-center gap-0.5 rounded-md py-1 pl-1 pr-1 text-sm transition-colors ${
                  isDraggingThis ? "opacity-40" : ""
                } ${
                  dropPos === "inside"
                    ? "bg-primary/12 text-foreground ring-1 ring-primary/60"
                    : isSelected
                      ? "bg-sidebar-accent font-medium text-foreground"
                      : "text-foreground/85 hover:bg-sidebar-accent/60 hover:text-foreground"
                }`}
              >
                <button
                  type="button"
                  aria-label={isExpanded ? "Collapse folder" : "Expand folder"}
                  onClick={() => onToggleFolderExpanded(folder.id)}
                  className="flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:text-foreground"
                >
                  {isExpanded ? (
                    <Icon icon={ArrowDown01Icon} className="size-3.5" />
                  ) : (
                    <Icon icon={ArrowRight01Icon} className="size-3.5" />
                  )}
                </button>
                <button
                  type="button"
                  onClick={() => {
                    onEnsureFolderExpanded(folder.id);
                    onNavigate({ spaceId: space.id, folderId: folder.id, docId: null });
                  }}
                  className="flex min-w-0 flex-1 items-center gap-1.5 py-0.5 text-left"
                >
                  {isExpanded ? (
                    <Icon icon={FolderOpenIcon} className="size-3.5 shrink-0 text-muted-foreground" />
                  ) : (
                    <Icon icon={Folder01Icon} className="size-3.5 shrink-0 text-muted-foreground" />
                  )}
                  <FadeText className="flex-1 text-sm" fadeWidth={12}>
                    {folder.name}
                  </FadeText>
                </button>

                {!isExpanded && directCount > 0 && (
                  <span
                    className={`shrink-0 px-1 text-sm tabular-nums text-muted-foreground/70 transition-opacity ${
                      canEdit
                        ? "md:group-hover:opacity-0 md:group-focus-within:opacity-0 md:group-has-[[data-state=open]]:opacity-0"
                        : ""
                    }`}
                  >
                    {directCount}
                  </span>
                )}

                {canEdit && (
                  <div className="flex shrink-0 items-center gap-0.5 transition-opacity md:pointer-events-none md:absolute md:right-1 md:top-1/2 md:-translate-y-1/2 md:rounded-md md:bg-sidebar-accent/95 md:px-0.5 md:opacity-0 md:group-hover:pointer-events-auto md:group-hover:opacity-100 md:group-focus-within:pointer-events-auto md:group-focus-within:opacity-100 md:has-[[data-state=open]]:pointer-events-auto md:has-[[data-state=open]]:opacity-100 pointer-coarse:pointer-events-auto pointer-coarse:opacity-100">
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <button
                          type="button"
                          aria-label={`Add to ${folder.name}`}
                          title={`Add to ${folder.name}`}
                          className="flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground pointer-coarse:size-8"
                        >
                          <Icon icon={Add01Icon} className="size-3.5" />
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end">
                        <DropdownMenuItem onSelect={() => onCreateInstantPage(folder.id)} className="text-sm">
                          <Icon icon={FileAddIcon} className="size-3.5" />
                          New page
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => onTriggerUploadFiles(folder.id)} className="text-sm">
                          <Icon icon={Upload01Icon} className="size-3.5" />
                          Upload files
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => onOpenNewFolder(folder.id)} className="text-sm">
                          <Icon icon={FolderAddIcon} className="size-3.5" />
                          New subfolder
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>

                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <button
                          type="button"
                          aria-label={`Folder actions for ${folder.name}`}
                          className="flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground pointer-coarse:size-8"
                        >
                          <Icon icon={MoreHorizontalIcon} className="size-3.5" />
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end">{renderFolderMenuItems(folder)}</DropdownMenuContent>
                    </DropdownMenu>
                  </div>
                )}
              </div>

              {dropPos === "after" && (
                <div
                  aria-hidden="true"
                  className="pointer-events-none absolute -bottom-0.5 right-1 left-2 z-20 h-0.5 rounded-full bg-primary"
                />
              )}

              {isExpanded && renderTree(folder.id, depth + 1)}
            </div>
          );
        })}

        {docs.map((doc) => {
          const isSelected = selectedDocId === doc.id;
          const isDraggingThis = draggingItem?.kind === "document" && draggingItem.id === doc.id;
          const dropPos =
            dropIndicator?.targetType === "document" && dropIndicator.targetId === doc.id
              ? dropIndicator.position
              : null;

          return (
            <div
              key={doc.id}
              onDragOver={(e) => handleDocDragOver(e, doc)}
              onDrop={(e) => handleDocDrop(e, doc)}
              className="relative"
            >
              {dropPos === "before" && (
                <div
                  aria-hidden="true"
                  className="pointer-events-none absolute -top-0.5 right-1 left-2 z-20 h-0.5 rounded-full bg-primary"
                />
              )}

              <div
                onContextMenu={
                  canEdit || classifyDocument(doc) !== "markdown"
                    ? (e) => {
                        e.preventDefault();
                        e.stopPropagation();
                        setContextMenu({ kind: "document", doc, point: { x: e.clientX, y: e.clientY } });
                      }
                    : undefined
                }
                className={`group relative flex items-center gap-0.5 rounded-md pr-1 transition-colors ${
                  isDraggingThis ? "opacity-40" : ""
                } ${
                  isSelected
                    ? "bg-sidebar-accent font-medium text-foreground"
                    : "text-foreground/85 hover:bg-sidebar-accent/60 hover:text-foreground"
                }`}
              >
                <button
                  type="button"
                  draggable={
                    canEdit &&
                    !(
                      typeof window !== "undefined" &&
                      typeof window.matchMedia === "function" &&
                      window.matchMedia("(pointer: coarse)").matches
                    )
                  }
                  onDragStart={(e) => handleDragStart(e, { kind: "document", id: doc.id }, doc.title)}
                  onDragEnd={handleDragEnd}
                  onClick={() => onNavigate({ spaceId: space.id, docId: doc.id, folderId: null })}
                  className="flex min-w-0 flex-1 items-center gap-2 py-1.5 pl-2 pr-1 text-left text-sm"
                >
                  <DocTypeIcon doc={doc} />
                  <FadeText className="flex-1 text-sm" fadeWidth={12}>
                    {doc.title}
                  </FadeText>
                  <DocStatusDot status={doc.status} />
                </button>

                {(canEdit || classifyDocument(doc) !== "markdown") && (
                  <div className="flex shrink-0 items-center transition-opacity md:pointer-events-none md:absolute md:right-1 md:top-1/2 md:-translate-y-1/2 md:rounded-md md:bg-sidebar-accent/95 md:opacity-0 md:group-hover:pointer-events-auto md:group-hover:opacity-100 md:group-focus-within:pointer-events-auto md:group-focus-within:opacity-100 md:has-[[data-state=open]]:pointer-events-auto md:has-[[data-state=open]]:opacity-100 pointer-coarse:pointer-events-auto pointer-coarse:opacity-100">
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <button
                          type="button"
                          aria-label={`Actions for ${doc.title}`}
                          className="flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground pointer-coarse:size-8"
                        >
                          <Icon icon={MoreHorizontalIcon} className="size-3.5" />
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end" className="w-48">
                        {renderDocMenuItems(doc)}
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </div>
                )}
              </div>

              {dropPos === "after" && (
                <div
                  aria-hidden="true"
                  className="pointer-events-none absolute -bottom-0.5 right-1 left-2 z-20 h-0.5 rounded-full bg-primary"
                />
              )}
            </div>
          );
        })}
      </div>
    );
  };

  // Visibility classes:
  // - Mobile (< md): full-width when !hasOpenDoc, hidden when hasOpenDoc.
  // - Desktop (md+): hidden when collapsed, fixed resizable width when expanded.
  const asideClass = hasOpenDoc
    ? collapsed
      ? "hidden"
      : "relative hidden min-h-0 shrink-0 flex-col border-r border-border bg-sidebar/40 md:flex"
    : collapsed
      ? "flex min-h-0 w-full flex-col bg-sidebar/40 md:hidden"
      : "relative flex min-h-0 w-full flex-col bg-sidebar/40 md:shrink-0 md:border-r md:border-border";

  const content = (
    <>
      {/* Unified Top Bar (pixel-aligned with WorkspaceRail & main pane; draggable on desktop) */}
      <div
        {...titleBarDragDeep}
        onDragOver={handleRootDragOver}
        onDrop={handleRootDrop}
        onContextMenu={
          hasHeaderMenu
            ? (e) => {
                e.preventDefault();
                setContextMenu({ kind: "space", point: { x: e.clientX, y: e.clientY } });
              }
            : undefined
        }
        className={`flex shrink-0 items-center justify-between gap-1 ${
          embedded
            ? `border-b border-border/40 px-2.5 ${RAIL_TRAFFIC_LIGHTS_INSET}`
            : `border-b border-border/70 px-2 ${!hasOpenDoc ? CAPTION_BUTTONS_INSET_MOBILE : ""}`
        } transition-colors ${TOP_ROW} ${
          dropIndicator?.targetType === "root" ? "bg-primary/10 ring-1 ring-inset ring-primary/50" : ""
        }`}
      >
        <div className="flex min-w-0 flex-1 items-center gap-0.5">
          {embedded ? (
            <>
              {onBack && (
                <>
                  <button
                    type="button"
                    onClick={onBack}
                    className="shrink-0 rounded-md px-1 py-0.5 text-sm font-medium text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground"
                  >
                    Spaces
                  </button>
                  <span aria-hidden="true" className="shrink-0 px-0.5 text-xs text-muted-foreground/60">
                    /
                  </span>
                </>
              )}
              <button
                type="button"
                onClick={() => onNavigate({ spaceId: space.id, folderId: null, docId: null })}
                title={space.description ? `${sidebarTitle} — ${space.description}` : sidebarTitle}
                className="min-w-0 rounded-md px-1 py-0.5 text-left text-sm font-semibold tracking-tight text-sidebar-foreground transition-colors hover:bg-sidebar-accent/70"
              >
                <FadeText fadeWidth={12}>{sidebarTitle}</FadeText>
              </button>
            </>
          ) : (
            <>
              {onBack && (
                <button
                  type="button"
                  onClick={onBack}
                  title={isProject ? `Back to ${sidebarTitle}` : "All spaces"}
                  aria-label={isProject ? `Back to ${sidebarTitle}` : "Back to all spaces"}
                  className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-foreground pointer-coarse:size-9"
                >
                  <Icon icon={ArrowLeft02Icon} className="size-4" />
                </button>
              )}

              <button
                type="button"
                onClick={() => onNavigate({ spaceId: space.id, folderId: null, docId: null })}
                title={!isProject && space.description ? `${sidebarTitle} — ${space.description}` : sidebarTitle}
                className="min-w-0 rounded-md px-1.5 py-1 text-left font-semibold tracking-tight text-foreground transition-colors hover:bg-sidebar-accent/70"
              >
                <FadeText fadeWidth={14}>{isProject ? "Workspace" : sidebarTitle}</FadeText>
              </button>
            </>
          )}

          {hasHeaderMenu && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  aria-label={isProject ? "Workspace options" : "Space options"}
                  className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-foreground pointer-coarse:size-9"
                >
                  <Icon icon={ArrowDown01Icon} className="size-4" />
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start">{renderSpaceMenuItems()}</DropdownMenuContent>
            </DropdownMenu>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-0.5">
          <button
            type="button"
            onClick={() => {
              if (isSearchVisible) {
                onFilterTextChange("");
                setSearchOpen(false);
              } else {
                setSearchOpen(true);
                requestAnimationFrame(() => searchInputRef.current?.focus());
              }
            }}
            title={isSearchVisible ? "Close search" : isProject ? "Search this workspace" : "Search this space"}
            aria-label={isSearchVisible ? "Close search" : isProject ? "Search this workspace" : "Search this space"}
            aria-pressed={isSearchVisible}
            className={`inline-flex size-7 items-center justify-center rounded-md transition-colors pointer-coarse:size-9 ${
              isSearchVisible
                ? "bg-sidebar-accent text-foreground"
                : "text-muted-foreground hover:bg-sidebar-accent hover:text-foreground"
            }`}
          >
            <Icon icon={Search01Icon} className="size-4" />
          </button>

          {!embedded && (
            <button
              type="button"
              onClick={onToggleCollapsed}
              title={isProject ? "Hide workspace tree" : "Hide space tree"}
              aria-label={isProject ? "Hide workspace tree" : "Hide space tree"}
              className="hidden size-7 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-foreground md:inline-flex"
            >
              <Icon icon={ArrowLeftDoubleIcon} className="size-4" />
            </button>
          )}
          {embedded && trailingHeaderActions}
        </div>
      </div>

      {/* Collapsible Sleek Hairline Search Strip (hidden by default so tree breathes) */}
      {isSearchVisible && (
        <div className="flex shrink-0 items-center gap-2 border-b border-border/70 px-3 py-1.5">
          <Icon icon={Search01Icon} className="size-3.5 shrink-0 text-muted-foreground/80" />
          <input
            ref={searchInputRef}
            type="text"
            role="searchbox"
            autoComplete="off"
            autoFocus
            aria-label={isProject ? "Filter or search workspace" : "Filter or search space"}
            placeholder={isProject ? "Search workspace…" : "Search space…"}
            value={filterText}
            onChange={(e) => onFilterTextChange(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Escape") {
                e.preventDefault();
                onFilterTextChange("");
                setSearchOpen(false);
              }
            }}
            className="guild-plain-input min-w-0 flex-1 border-0 bg-transparent text-sm text-foreground outline-none focus:outline-none focus-visible:outline-none focus-visible:ring-0 placeholder:text-muted-foreground/70"
          />
          {inSpaceSearching && <Spinner className="size-3.5 shrink-0 text-muted-foreground" />}
          <button
            type="button"
            aria-label="Clear filter"
            onClick={() => {
              onFilterTextChange("");
              setSearchOpen(false);
            }}
            className="inline-flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-foreground"
          >
            <Icon icon={Cancel01Icon} className="size-3.5" />
          </button>
        </div>
      )}

      {/* Upload Progress Banner */}
      {uploadProgress && (
        <div className="mx-2.5 mt-2 shrink-0 rounded-md bg-muted/50 px-2.5 py-1.5 text-sm">
          <div className="flex items-center justify-between gap-2 text-foreground">
            <span className="flex min-w-0 flex-1 items-center gap-1.5">
              <Spinner className="size-3 shrink-0" />
              <FadeText className="flex-1" fadeWidth={12}>
                {uploadProgress.current}
              </FadeText>
            </span>
            <span className="shrink-0 tabular-nums text-muted-foreground">
              {uploadProgress.done + 1}/{uploadProgress.total}
            </span>
          </div>
        </div>
      )}

      {/* Clean Tree Surface — straight into content, zero chunky boxes */}
      <div
        data-scrollable
        onDragOver={(e) => {
          if (e.target === e.currentTarget) handleRootDragOver(e);
        }}
        onDrop={(e) => {
          if (e.target === e.currentTarget) handleRootDrop(e);
        }}
        onContextMenu={
          canEdit
            ? (e) => {
                e.preventDefault();
                setContextMenu({ kind: "tree", point: { x: e.clientX, y: e.clientY } });
              }
            : undefined
        }
        className="min-h-0 flex-1 overflow-y-auto overscroll-none px-2 py-2"
      >
        <div className="mb-1 flex items-center justify-between gap-1 px-1.5">
          <span className="text-sm font-medium text-muted-foreground/75">Pages</span>
          <div className="flex items-center gap-0.5">
            {canEdit && (
              <>
                <button
                  type="button"
                  disabled={creatingPage}
                  onClick={() => onCreateInstantPage(activeFolderId)}
                  title="New page"
                  aria-label="New page"
                  className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground/80 transition-colors hover:bg-sidebar-accent hover:text-foreground disabled:opacity-50 pointer-coarse:size-8"
                >
                  {creatingPage ? <Spinner className="size-3.5" /> : <Icon icon={Add01Icon} className="size-3.5" />}
                </button>

                <button
                  type="button"
                  onClick={() => onOpenNewFolder(activeFolderId)}
                  title="New folder"
                  aria-label="New folder"
                  className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground/80 transition-colors hover:bg-sidebar-accent hover:text-foreground pointer-coarse:size-8"
                >
                  <Icon icon={FolderAddIcon} className="size-3.5" />
                </button>

                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      title="Upload files or folder"
                      aria-label="Upload files or folder"
                      className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground/80 transition-colors hover:bg-sidebar-accent hover:text-foreground pointer-coarse:size-8"
                    >
                      <Icon icon={Upload01Icon} className="size-3.5" />
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="end">
                    <DropdownMenuItem onSelect={() => onTriggerUploadFiles(activeFolderId)} className="text-sm">
                      <Icon icon={Upload01Icon} className="size-3.5" />
                      Upload files
                    </DropdownMenuItem>
                    <DropdownMenuItem onSelect={() => onTriggerUploadFolder(activeFolderId)} className="text-sm">
                      <Icon icon={FolderLibraryIcon} className="size-3.5" />
                      Upload folder
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              </>
            )}

            {folders.length > 0 && onSetAllFoldersExpanded && (
              <button
                type="button"
                onClick={() => onSetAllFoldersExpanded(!anyFolderExpanded)}
                title={anyFolderExpanded ? "Collapse all folders" : "Expand all folders"}
                aria-label={anyFolderExpanded ? "Collapse all folders" : "Expand all folders"}
                className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground/80 transition-colors hover:bg-sidebar-accent hover:text-foreground pointer-coarse:size-8"
              >
                <Icon icon={UnfoldMoreIcon} className="size-3.5" />
              </button>
            )}
          </div>
        </div>

        {folders.length === 0 && activeDocuments.length === 0 ? (
          <div className="px-3 py-8 text-center text-sm text-muted-foreground">
            {isProject
              ? "Empty workspace. Drop files here or use + above to add a page."
              : "Empty space. Drop files here or use + above to add a page."}
          </div>
        ) : (
          renderTree(null)
        )}

        {/* Deleted Documents Section (shown when Show deleted is toggled on) */}
        {showDeleted && (
          <section aria-label="Deleted pages" className="mt-4 border-t border-border/70 pt-3">
            <button
              type="button"
              onClick={() => setDeletedSectionOpen((open) => !open)}
              aria-expanded={deletedSectionOpen}
              className="mb-1 flex w-full items-center justify-between gap-1 rounded-md px-1.5 py-1 text-left text-sm font-medium text-muted-foreground transition-colors hover:bg-sidebar-accent/60 hover:text-foreground"
            >
              <span className="flex min-w-0 items-center gap-1.5">
                {deletedSectionOpen ? (
                  <Icon icon={ArrowDown01Icon} className="size-3.5 shrink-0" />
                ) : (
                  <Icon icon={ArrowRight01Icon} className="size-3.5 shrink-0" />
                )}
                <Icon icon={Delete02Icon} className="size-3.5 shrink-0" />
                <FadeText>Deleted</FadeText>
              </span>
              <span className="shrink-0 tabular-nums text-sm text-muted-foreground/75">{deletedDocuments.length}</span>
            </button>

            {deletedSectionOpen &&
              (deletedDocuments.length === 0 ? (
                <p className="px-2 py-2 text-sm text-muted-foreground/75">No deleted pages.</p>
              ) : (
                <div className="space-y-0.5">
                  {deletedDocuments.map((doc) => {
                    const isSelected = selectedDocId === doc.id;
                    return (
                      <div
                        key={doc.id}
                        onContextMenu={(e) => {
                          e.preventDefault();
                          e.stopPropagation();
                          setContextMenu({ kind: "deleted-document", doc, point: { x: e.clientX, y: e.clientY } });
                        }}
                        className={`group relative flex items-center gap-0.5 rounded-md pr-1 transition-colors ${
                          isSelected
                            ? "bg-sidebar-accent font-medium text-foreground"
                            : "text-muted-foreground hover:bg-sidebar-accent/60 hover:text-foreground"
                        }`}
                      >
                        <button
                          type="button"
                          onClick={() =>
                            onNavigate({ spaceId: space.id, docId: doc.id, folderId: null, showDeleted: true })
                          }
                          className="flex min-w-0 flex-1 items-center gap-2 py-1.5 pl-6 pr-1 text-left text-sm"
                        >
                          <Icon icon={Delete02Icon} className="size-3.5 shrink-0 text-muted-foreground/80" />
                          <FadeText
                            className="flex-1 text-sm line-through decoration-muted-foreground/45"
                            fadeWidth={12}
                          >
                            {doc.title}
                          </FadeText>
                        </button>

                        <div className="flex shrink-0 items-center transition-opacity md:pointer-events-none md:absolute md:right-1 md:top-1/2 md:-translate-y-1/2 md:rounded-md md:bg-sidebar-accent/95 md:opacity-0 md:group-hover:pointer-events-auto md:group-hover:opacity-100 md:group-focus-within:pointer-events-auto md:group-focus-within:opacity-100 md:has-[[data-state=open]]:pointer-events-auto md:has-[[data-state=open]]:opacity-100 pointer-coarse:pointer-events-auto pointer-coarse:opacity-100">
                          <DropdownMenu>
                            <DropdownMenuTrigger asChild>
                              <button
                                type="button"
                                aria-label={`Deleted actions for ${doc.title}`}
                                className="flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground pointer-coarse:size-8"
                              >
                                <Icon icon={MoreHorizontalIcon} className="size-3.5" />
                              </button>
                            </DropdownMenuTrigger>
                            <DropdownMenuContent align="end" className="w-48">
                              {renderDeletedDocMenuItems(doc)}
                            </DropdownMenuContent>
                          </DropdownMenu>
                        </div>
                      </div>
                    );
                  })}
                </div>
              ))}
          </section>
        )}

        {/* In-Space Semantic/Keyword Passages */}
        {debouncedFilter.length >= 2 && (
          <div className="mt-4 border-t border-border/70 pt-3">
            <div className="mb-1.5 flex items-center justify-between px-2 text-sm font-medium text-muted-foreground/80">
              <span>Content matches</span>
              {inSpaceSearching && <Spinner className="size-3" />}
            </div>
            {inSpaceHits && inSpaceHits.length > 0 ? (
              <div className="space-y-0.5">
                {inSpaceHits.map((hit) => (
                  <button
                    key={hit.chunk_id}
                    type="button"
                    onClick={() =>
                      onNavigate({
                        spaceId: space.id,
                        docId: hit.document_id,
                        folderId: null,
                        chunk: hit.chunk_index,
                        ...(hit.page_number !== null ? { page: hit.page_number } : {}),
                      })
                    }
                    className="w-full rounded-md px-2 py-1.5 text-left transition-colors hover:bg-sidebar-accent"
                  >
                    <div className="flex items-center justify-between gap-1 text-sm font-medium text-foreground">
                      <FadeText className="flex-1" fadeWidth={12}>
                        {hit.title || hit.filename}
                      </FadeText>
                      {hit.page_number !== null && (
                        <span className="shrink-0 tabular-nums text-muted-foreground">p. {hit.page_number}</span>
                      )}
                    </div>
                    <p className="mt-0.5 line-clamp-2 text-sm text-muted-foreground">
                      {stripSnippetHtml(hit.snippet || hit.content)}
                    </p>
                  </button>
                ))}
              </div>
            ) : !inSpaceSearching ? (
              <p className="px-2 text-sm text-muted-foreground">No content matches.</p>
            ) : null}
          </div>
        )}
      </div>

      {/* Desktop Pointer-Drag Resize Handle (only for standalone aside mode) */}
      {!embedded && (
        <div
          role="separator"
          aria-orientation="vertical"
          aria-label={isProject ? "Resize workspace sidebar" : "Resize space sidebar"}
          onPointerDown={startResize}
          className={`absolute inset-y-0 -right-0.5 z-20 hidden w-1.5 cursor-col-resize transition-colors hover:bg-primary/30 md:block ${
            resizing ? "bg-primary/40" : ""
          }`}
        />
      )}

      <PointerContextMenu point={contextMenu?.point ?? null} onClose={() => setContextMenu(null)} className="min-w-52">
        {contextMenu?.kind === "space" ? (
          renderSpaceMenuItems()
        ) : contextMenu?.kind === "folder" ? (
          renderFolderMenuItems(contextMenu.folder, true)
        ) : contextMenu?.kind === "document" ? (
          renderDocMenuItems(contextMenu.doc)
        ) : contextMenu?.kind === "deleted-document" ? (
          renderDeletedDocMenuItems(contextMenu.doc)
        ) : contextMenu?.kind === "tree" ? (
          <>
            <DropdownMenuItem onSelect={() => onCreateInstantPage(activeFolderId)} className="text-sm">
              <Icon icon={FileAddIcon} className="size-3.5" />
              New page
            </DropdownMenuItem>
            <DropdownMenuItem onSelect={() => onOpenNewFolder(activeFolderId)} className="text-sm">
              <Icon icon={FolderAddIcon} className="size-3.5" />
              New folder
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem onSelect={() => onTriggerUploadFiles(activeFolderId)} className="text-sm">
              <Icon icon={Upload01Icon} className="size-3.5" />
              Upload files
            </DropdownMenuItem>
            <DropdownMenuItem onSelect={() => onTriggerUploadFolder(activeFolderId)} className="text-sm">
              <Icon icon={FolderLibraryIcon} className="size-3.5" />
              Upload folder
            </DropdownMenuItem>
          </>
        ) : null}
      </PointerContextMenu>

      <MoveToFolderDialog
        target={moveTarget}
        spaceName={sidebarTitle}
        folders={folders}
        isDescendantFolder={isDescendantFolder}
        onClose={() => setMoveTarget(null)}
        onMove={(destParentId) => {
          if (!moveTarget) return;
          commitReorder({ kind: moveTarget.kind, id: moveTarget.id }, destParentId, null, null);
        }}
      />
    </>
  );

  if (embedded) {
    return <div className="flex min-h-0 flex-1 flex-col">{content}</div>;
  }

  return (
    <aside
      style={{ ["--sidebar-w" as string]: `${sidebarWidth}px` }}
      className={`${asideClass} md:w-[var(--sidebar-w)]`}
    >
      {content}
    </aside>
  );
}
