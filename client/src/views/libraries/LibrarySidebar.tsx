// Notion/Confluence-inspired resizable collapsible workspace sidebar for Libraries:
//   - Persisted desktop width in localStorage (220–480px, default 272px) with smooth
//     pointer-drag resize handle.
//   - Mobile-first full-width master list when no document is open.
//   - Clean header (← Libraries, title, clickable access pill, ••• menu).
//   - Instant `+ New page` + `Upload` actions, filter/in-library RAG search,
//     interactive folder tree with hover `+` and `•••`, and HTML5 drag-and-drop
//     to move documents into folders or Library Root.

import { type DragEvent, type PointerEvent as ReactPointerEvent, useEffect, useRef, useState } from "react";
import {
  ArrowLeft,
  ChevronDown,
  ChevronRight,
  FileCode2,
  FileImage,
  FilePlus2,
  FileSpreadsheet,
  FileText,
  Folder,
  FolderOpen,
  FolderPlus,
  FolderUp,
  Loader2,
  MoreHorizontal,
  PanelLeftClose,
  Pencil,
  Plus,
  Search,
  Share2,
  Trash2,
  Upload,
  X,
} from "lucide-react";
import { Button } from "@guild/ui/components/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { Input } from "@guild/ui/components/input";
import type { LibraryDocument, LibraryFolder, LibrarySummary, SearchHit } from "../../lib/api/libraries";
import { classifyDocument, isIndexingStatus } from "./file-helpers";
import { LIBRARIES_HOME, type LibrariesRoute } from "./libraries-route";

export const INTERNAL_DOC_DRAG_MIME = "application/x-guild-library-doc";
const SIDEBAR_WIDTH_STORAGE_KEY = "guild.librarySidebarWidth";
const SIDEBAR_MIN_WIDTH = 220;
const SIDEBAR_MAX_WIDTH = 480;
const SIDEBAR_DEFAULT_WIDTH = 272;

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
    // Ignore storage access failures.
  }
  return SIDEBAR_DEFAULT_WIDTH;
}

export function DocTypeIcon({ doc, className = "size-3.5" }: { doc: LibraryDocument; className?: string }) {
  const kind = classifyDocument(doc);
  switch (kind) {
    case "image":
      return <FileImage className={`${className} shrink-0 text-muted-foreground`} />;
    case "tabular":
      return <FileSpreadsheet className={`${className} shrink-0 text-muted-foreground`} />;
    case "code":
      return <FileCode2 className={`${className} shrink-0 text-muted-foreground`} />;
    default:
      return <FileText className={`${className} shrink-0 text-muted-foreground`} />;
  }
}

export function DocStatusDot({ status }: { status: LibraryDocument["status"] }) {
  if (isIndexingStatus(status)) {
    return <span title="Indexing in progress" className="size-1.5 shrink-0 animate-pulse rounded-full bg-amber-500" />;
  }
  if (status === "failed") {
    return <span title="Indexing failed" className="size-1.5 shrink-0 rounded-full bg-destructive" />;
  }
  return null;
}

export interface LibrarySidebarProps {
  library: LibrarySummary;
  folders: LibraryFolder[];
  documents: LibraryDocument[];
  route: LibrariesRoute;
  hasOpenDoc: boolean;
  collapsed: boolean;
  onToggleCollapsed: () => void;
  expandedFolders: Record<string, boolean>;
  onToggleFolderExpanded: (folderId: string) => void;
  onEnsureFolderExpanded: (folderId: string) => void;
  filterText: string;
  onFilterTextChange: (value: string) => void;
  debouncedFilter: string;
  inLibHits: SearchHit[] | null;
  inLibSearching: boolean;
  childrenFolders: (parentId: string | null) => LibraryFolder[];
  childrenDocs: (folderId: string | null) => LibraryDocument[];
  uploadProgress: { done: number; total: number; current: string } | null;
  creatingPage: boolean;
  onNavigate: (next: LibrariesRoute, opts?: { replace?: boolean }) => void;
  onOpenShare: () => void;
  onOpenEditLibrary: () => void;
  onOpenDeleteLibrary: () => void;
  onCreateInstantPage: (folderId: string | null) => void;
  onTriggerUploadFiles: (folderId: string | null) => void;
  onTriggerUploadFolder: (folderId: string | null) => void;
  onOpenNewFolder: (parentId: string | null) => void;
  onRenameFolder: (folder: LibraryFolder) => void;
  onDeleteFolder: (folder: LibraryFolder) => void;
  onMoveDocument: (docId: string, targetFolderId: string | null) => void;
}

export function LibrarySidebar({
  library,
  folders,
  documents,
  route,
  hasOpenDoc,
  collapsed,
  onToggleCollapsed,
  expandedFolders,
  onToggleFolderExpanded,
  onEnsureFolderExpanded,
  filterText,
  onFilterTextChange,
  debouncedFilter,
  inLibHits,
  inLibSearching,
  childrenFolders,
  childrenDocs,
  uploadProgress,
  creatingPage,
  onNavigate,
  onOpenShare,
  onOpenEditLibrary,
  onOpenDeleteLibrary,
  onCreateInstantPage,
  onTriggerUploadFiles,
  onTriggerUploadFolder,
  onOpenNewFolder,
  onRenameFolder,
  onDeleteFolder,
  onMoveDocument,
}: LibrarySidebarProps) {
  const [sidebarWidth, setSidebarWidth] = useState<number>(loadStoredSidebarWidth);
  const [resizing, setResizing] = useState(false);
  const [draggingDocId, setDraggingDocId] = useState<string | null>(null);
  const [dropTargetId, setDropTargetId] = useState<string | "root" | null>(null);

  const widthRef = useRef(sidebarWidth);
  widthRef.current = sidebarWidth;

  useEffect(() => {
    if (resizing) return;
    try {
      window.localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, String(sidebarWidth));
    } catch {
      // Ignore storage failures.
    }
  }, [sidebarWidth, resizing]);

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
  const activeFolderId =
    route.folderId ?? (route.docId ? (documents.find((d) => d.id === route.docId)?.folder_id ?? null) : null);

  const isInternalDocDrag = (e: DragEvent): boolean =>
    Boolean(draggingDocId) || e.dataTransfer.types.includes(INTERNAL_DOC_DRAG_MIME);

  const handleDocDragStart = (e: DragEvent<HTMLButtonElement>, doc: LibraryDocument) => {
    if (!library.can_edit) return;
    setDraggingDocId(doc.id);
    e.dataTransfer.effectAllowed = "move";
    e.dataTransfer.setData(INTERNAL_DOC_DRAG_MIME, doc.id);
    e.dataTransfer.setData("text/plain", doc.title);
  };

  const handleDocDragEnd = () => {
    setDraggingDocId(null);
    setDropTargetId(null);
  };

  const handleTargetDragOver = (e: DragEvent, target: string | "root") => {
    if (!library.can_edit || !isInternalDocDrag(e)) return;
    e.preventDefault();
    e.stopPropagation();
    e.dataTransfer.dropEffect = "move";
    if (dropTargetId !== target) setDropTargetId(target);
  };

  const handleTargetDragLeave = (e: DragEvent, target: string | "root") => {
    if (!isInternalDocDrag(e)) return;
    e.stopPropagation();
    if (dropTargetId === target) setDropTargetId(null);
  };

  const handleTargetDrop = (e: DragEvent, targetFolderId: string | null) => {
    if (!library.can_edit || !isInternalDocDrag(e)) return;
    e.preventDefault();
    e.stopPropagation();
    const docId = e.dataTransfer.getData(INTERNAL_DOC_DRAG_MIME) || draggingDocId;
    setDraggingDocId(null);
    setDropTargetId(null);
    if (!docId) return;
    const doc = documents.find((d) => d.id === docId);
    if (!doc || (doc.folder_id ?? null) === targetFolderId) return;
    if (targetFolderId) onEnsureFolderExpanded(targetFolderId);
    onMoveDocument(docId, targetFolderId);
  };

  const renderTree = (parentId: string | null, depth = 0) => {
    const subFolders = childrenFolders(parentId);
    const docs = childrenDocs(parentId);

    return (
      <div className="space-y-0.5">
        {subFolders.map((folder) => {
          const isExpanded = Boolean(needle) || Boolean(expandedFolders[folder.id]);
          const isSelected = route.folderId === folder.id && !route.docId;
          const isDropHere = dropTargetId === folder.id;
          return (
            <div key={folder.id}>
              <div
                style={{ paddingLeft: `${depth * 14 + 6}px` }}
                onDragOver={(e) => handleTargetDragOver(e, folder.id)}
                onDragLeave={(e) => handleTargetDragLeave(e, folder.id)}
                onDrop={(e) => handleTargetDrop(e, folder.id)}
                className={`group flex items-center gap-0.5 rounded-md py-1 pr-1 text-sm transition-colors ${
                  isDropHere
                    ? "bg-primary/10 text-foreground ring-2 ring-primary/50"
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
                  {isExpanded ? <ChevronDown className="size-3.5" /> : <ChevronRight className="size-3.5" />}
                </button>
                <button
                  type="button"
                  onClick={() => {
                    onEnsureFolderExpanded(folder.id);
                    onNavigate({ libraryId: library.id, folderId: folder.id });
                  }}
                  className="flex min-w-0 flex-1 items-center gap-1.5 py-0.5 text-left"
                >
                  {isExpanded ? (
                    <FolderOpen className="size-3.5 shrink-0 text-muted-foreground" />
                  ) : (
                    <Folder className="size-3.5 shrink-0 text-muted-foreground" />
                  )}
                  <span className="truncate text-sm">{folder.name}</span>
                </button>

                {library.can_edit && (
                  <div className="flex shrink-0 items-center gap-0.5 opacity-100 transition-opacity md:opacity-0 md:group-hover:opacity-100 md:focus-within:opacity-100">
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <button
                          type="button"
                          aria-label={`Add to ${folder.name}`}
                          title={`Add to ${folder.name}`}
                          className="flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground pointer-coarse:size-8"
                        >
                          <Plus className="size-3.5" />
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end">
                        <DropdownMenuItem onSelect={() => onCreateInstantPage(folder.id)} className="text-sm">
                          <FilePlus2 className="size-3.5" />
                          New page
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => onTriggerUploadFiles(folder.id)} className="text-sm">
                          <Upload className="size-3.5" />
                          Upload files
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => onOpenNewFolder(folder.id)} className="text-sm">
                          <FolderPlus className="size-3.5" />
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
                          <MoreHorizontal className="size-3.5" />
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end">
                        <DropdownMenuItem onSelect={() => onOpenNewFolder(folder.id)} className="text-sm">
                          <FolderPlus className="size-3.5" />
                          New subfolder
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => onRenameFolder(folder)} className="text-sm">
                          <Pencil className="size-3.5" />
                          Rename
                        </DropdownMenuItem>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          onSelect={() => onDeleteFolder(folder)}
                          className="text-sm text-destructive focus:text-destructive"
                        >
                          <Trash2 className="size-3.5" />
                          Delete folder
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </div>
                )}
              </div>

              {isExpanded && renderTree(folder.id, depth + 1)}
            </div>
          );
        })}

        {docs.map((doc) => {
          const isSelected = route.docId === doc.id;
          const isBeingDragged = draggingDocId === doc.id;
          return (
            <button
              key={doc.id}
              type="button"
              draggable={library.can_edit}
              onDragStart={(e) => handleDocDragStart(e, doc)}
              onDragEnd={handleDocDragEnd}
              style={{ paddingLeft: `${depth * 14 + 26}px` }}
              onClick={() => onNavigate({ libraryId: library.id, docId: doc.id })}
              className={`flex w-full items-center gap-2 rounded-md py-1.5 pr-2.5 text-left text-sm transition-colors ${
                isBeingDragged ? "opacity-45" : ""
              } ${
                isSelected
                  ? "bg-sidebar-accent font-medium text-foreground"
                  : "text-foreground/85 hover:bg-sidebar-accent/60 hover:text-foreground"
              }`}
            >
              <DocTypeIcon doc={doc} />
              <span className="min-w-0 flex-1 truncate text-sm">{doc.title}</span>
              <DocStatusDot status={doc.status} />
            </button>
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

  return (
    <aside
      style={{ ["--sidebar-w" as string]: `${sidebarWidth}px` }}
      className={`${asideClass} md:w-[var(--sidebar-w)]`}
    >
      {/* Unified h-12 Header Bar (pixel-aligned with the document top bar) */}
      <div
        onDragOver={(e) => handleTargetDragOver(e, "root")}
        onDragLeave={(e) => handleTargetDragLeave(e, "root")}
        onDrop={(e) => handleTargetDrop(e, null)}
        className={`flex h-12 shrink-0 items-center justify-between gap-1 border-b border-border/70 px-2.5 transition-colors ${
          dropTargetId === "root" ? "bg-primary/10 ring-2 ring-inset ring-primary/50" : ""
        }`}
      >
        <div className="flex min-w-0 flex-1 items-center gap-1">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            onClick={() => onNavigate(LIBRARIES_HOME)}
            title="All libraries"
            aria-label="Back to all libraries"
            className="size-7 shrink-0 text-muted-foreground hover:text-foreground pointer-coarse:size-9"
          >
            <ArrowLeft className="size-4" />
          </Button>

          <button
            type="button"
            onClick={() => onNavigate({ libraryId: library.id })}
            title={library.description ? `${library.name} — ${library.description}` : library.name}
            className="min-w-0 flex-1 truncate rounded-md px-1.5 py-1 text-left font-semibold tracking-tight text-foreground transition-colors hover:bg-sidebar-accent/70"
          >
            {library.name}
          </button>
        </div>

        <div className="flex shrink-0 items-center gap-0.5">
          {(library.can_edit || library.can_delete) && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="size-7 text-muted-foreground hover:text-foreground pointer-coarse:size-9"
                  aria-label="Library options"
                >
                  <MoreHorizontal className="size-4" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem onSelect={onOpenShare} className="text-sm">
                  <Share2 className="size-3.5" />
                  Share &amp; settings
                </DropdownMenuItem>
                {library.can_edit && (
                  <>
                    <DropdownMenuItem onSelect={onOpenEditLibrary} className="text-sm">
                      <Pencil className="size-3.5" />
                      Rename &amp; description
                    </DropdownMenuItem>
                    <DropdownMenuSeparator />
                    <DropdownMenuItem onSelect={() => onOpenNewFolder(activeFolderId)} className="text-sm">
                      <FolderPlus className="size-3.5" />
                      New folder
                    </DropdownMenuItem>
                    <DropdownMenuItem onSelect={() => onTriggerUploadFiles(activeFolderId)} className="text-sm">
                      <Upload className="size-3.5" />
                      Upload files
                    </DropdownMenuItem>
                    <DropdownMenuItem onSelect={() => onTriggerUploadFolder(activeFolderId)} className="text-sm">
                      <FolderUp className="size-3.5" />
                      Upload folder
                    </DropdownMenuItem>
                  </>
                )}
                {library.can_delete && (
                  <>
                    <DropdownMenuSeparator />
                    <DropdownMenuItem
                      onSelect={onOpenDeleteLibrary}
                      className="text-sm text-destructive focus:text-destructive"
                    >
                      <Trash2 className="size-3.5" />
                      Delete library
                    </DropdownMenuItem>
                  </>
                )}
              </DropdownMenuContent>
            </DropdownMenu>
          )}

          <Button
            type="button"
            variant="ghost"
            size="icon"
            onClick={onToggleCollapsed}
            title="Collapse sidebar"
            aria-label="Collapse sidebar"
            className="hidden size-7 text-muted-foreground hover:text-foreground md:inline-flex"
          >
            <PanelLeftClose className="size-4" />
          </Button>
        </div>
      </div>

      {/* Quiet Search Input & Upload Progress */}
      <div className="shrink-0 space-y-2 px-2.5 pt-2.5 pb-1">
        <div className="relative">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground/80" />
          <Input
            type="search"
            aria-label="Filter or search library"
            placeholder="Search…"
            value={filterText}
            onChange={(e) => onFilterTextChange(e.target.value)}
            className="h-8 border-transparent bg-muted/45 pl-8 pr-7 shadow-none transition-colors focus-visible:border-border focus-visible:bg-background"
          />
          {filterText && (
            <button
              type="button"
              aria-label="Clear filter"
              onClick={() => onFilterTextChange("")}
              className="absolute right-2 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
            >
              <X className="size-3.5" />
            </button>
          )}
        </div>

        {/* Upload Progress Banner */}
        {uploadProgress && (
          <div className="rounded-md border border-border/80 bg-background px-2.5 py-1.5 text-xs">
            <div className="flex items-center justify-between gap-2 text-foreground">
              <span className="flex items-center gap-1.5 truncate">
                <Loader2 className="size-3 shrink-0 animate-spin" />
                <span className="truncate">{uploadProgress.current}</span>
              </span>
              <span className="shrink-0 tabular-nums text-muted-foreground">
                {uploadProgress.done + 1}/{uploadProgress.total}
              </span>
            </div>
          </div>
        )}
      </div>

      {/* Quiet Section Header + Tree */}
      <div
        data-scrollable
        onDragOver={(e) => {
          if (e.target === e.currentTarget) handleTargetDragOver(e, "root");
        }}
        onDragLeave={(e) => {
          if (e.target === e.currentTarget) handleTargetDragLeave(e, "root");
        }}
        onDrop={(e) => {
          if (e.target === e.currentTarget) handleTargetDrop(e, null);
        }}
        className="min-h-0 flex-1 overflow-y-auto px-2 py-2"
      >
        <div className="mb-1 flex items-center justify-between gap-1 px-1.5">
          <span className="text-xs font-medium text-muted-foreground/80">Pages</span>
          {library.can_edit && (
            <div className="flex items-center gap-0.5">
              <button
                type="button"
                disabled={creatingPage}
                onClick={() => onCreateInstantPage(activeFolderId)}
                title="New page"
                aria-label="New page"
                className="flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-foreground disabled:opacity-50 pointer-coarse:size-8"
              >
                {creatingPage ? <Loader2 className="size-3.5 animate-spin" /> : <Plus className="size-3.5" />}
              </button>

              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <button
                    type="button"
                    title="Upload files or folder"
                    aria-label="Upload files or folder"
                    className="flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-foreground pointer-coarse:size-8"
                  >
                    <Upload className="size-3.5" />
                  </button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem onSelect={() => onTriggerUploadFiles(activeFolderId)} className="text-sm">
                    <Upload className="size-3.5" />
                    Upload files
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => onTriggerUploadFolder(activeFolderId)} className="text-sm">
                    <FolderUp className="size-3.5" />
                    Upload folder
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>

              <button
                type="button"
                onClick={() => onOpenNewFolder(activeFolderId)}
                title="New folder"
                aria-label="New folder"
                className="flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-foreground pointer-coarse:size-8"
              >
                <FolderPlus className="size-3.5" />
              </button>
            </div>
          )}
        </div>

        {folders.length === 0 && documents.length === 0 ? (
          <div className="px-3 py-8 text-center text-xs text-muted-foreground">
            No pages or files yet. Click <span className="font-medium text-foreground">+</span> above or drop files
            here.
          </div>
        ) : (
          <>
            {renderTree(null)}
            {library.can_edit && !needle && (
              <button
                type="button"
                disabled={creatingPage}
                onClick={() => onCreateInstantPage(activeFolderId)}
                className="mt-1 flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-muted-foreground/80 transition-colors hover:bg-sidebar-accent/60 hover:text-foreground disabled:opacity-50"
              >
                <Plus className="size-3.5 shrink-0" />
                <span>New page</span>
              </button>
            )}
          </>
        )}

        {/* In-Library Semantic/Keyword Passages */}
        {debouncedFilter.length >= 2 && (
          <div className="mt-4 border-t border-border/80 pt-3">
            <div className="mb-2 flex items-center justify-between px-2 text-2xs font-medium uppercase tracking-wide text-muted-foreground">
              <span>Content matches</span>
              {inLibSearching && <Loader2 className="size-3 animate-spin" />}
            </div>
            {inLibHits && inLibHits.length > 0 ? (
              <div className="space-y-1">
                {inLibHits.map((hit) => (
                  <button
                    key={hit.chunk_id}
                    type="button"
                    onClick={() =>
                      onNavigate({
                        libraryId: library.id,
                        docId: hit.document_id,
                        chunk: hit.chunk_index,
                        ...(hit.page_number !== null ? { page: hit.page_number } : {}),
                      })
                    }
                    className="w-full rounded-md px-2 py-1.5 text-left transition-colors hover:bg-sidebar-accent"
                  >
                    <div className="flex items-center justify-between gap-1 text-xs font-medium text-foreground">
                      <span className="truncate">{hit.title || hit.filename}</span>
                      {hit.page_number !== null && (
                        <span className="shrink-0 text-2xs tabular-nums text-muted-foreground">
                          p. {hit.page_number}
                        </span>
                      )}
                    </div>
                    <p className="mt-0.5 line-clamp-2 text-2xs text-muted-foreground">{hit.snippet || hit.content}</p>
                  </button>
                ))}
              </div>
            ) : !inLibSearching ? (
              <p className="px-2 text-xs text-muted-foreground">No content matches.</p>
            ) : null}
          </div>
        )}
      </div>

      {/* Desktop Pointer-Drag Resize Handle */}
      <div
        role="separator"
        aria-orientation="vertical"
        aria-label="Resize library sidebar"
        onPointerDown={startResize}
        className={`absolute inset-y-0 -right-0.5 z-20 hidden w-1.5 cursor-col-resize transition-colors hover:bg-primary/30 md:block ${
          resizing ? "bg-primary/40" : ""
        }`}
      />
    </aside>
  );
}
