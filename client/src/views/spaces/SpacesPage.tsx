// Spaces surface:
//   - Index (/spaces): unified space cards (no Private/Org split),
//     Cmd/Ctrl+K global hybrid RAG search, minimal All | Can edit filter,
//     and clean New Space dialog.
//   - Reusable SpaceWorkspace: resizable collapsible Notion/Confluence sidebar,
//     drag-and-drop doc moves & OS file/folder uploads, instant Markdown page
//     creation, folder README auto-display, and whisper-quiet DocumentViewer.
//     Shared by both standalone Spaces (`/spaces/...`) and Project Workspaces
//     (`/project/<id>/workspace/...`) via the `surface` prop.

import { type DragEvent, type ReactNode, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import {
  Add01Icon,
  AlertCircleIcon,
  ArrowDown01Icon,
  ArrowLeft02Icon,
  ArrowRightDoubleIcon,
  Cancel01Icon,
  Delete02Icon,
  Download01Icon,
  FileAddIcon,
  Folder01Icon,
  FolderAddIcon,
  FolderLibraryIcon,
  Layers01Icon,
  MoreHorizontalIcon,
  PencilEdit01Icon,
  Robot01Icon,
  RotateCcwIcon,
  Search01Icon,
  Share08Icon,
  SparklesIcon,
  Tick02Icon,
  Upload01Icon,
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
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { NavigationProgress, Skeleton, SkeletonRows } from "@guild/ui/components/skeleton";
import { Textarea } from "@guild/ui/components/textarea";
import { Spinner } from "@guild/ui/components/spinner";
import { CAPTION_BUTTONS_INSET, RAIL_TRAFFIC_LIGHTS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import {
  createSpace,
  createSpaceFolder,
  createSpaceMarkdown,
  deleteSpace,
  deleteSpaceDocument,
  deleteSpaceFolder,
  downloadSpaceOriginal,
  getSpace,
  getSpaceDocument,
  getSpaceDocumentMarkdown,
  getSpacePolicy,
  listSpaces,
  reorderSpaceTreeItem,
  replaceSpaceDocument,
  restoreSpace,
  restoreSpaceDocument,
  searchSpaces,
  updateSpace,
  updateSpaceDocument,
  updateSpaceFolder,
  uploadSpaceDocument,
  type SpaceDetail,
  type SpaceDocument,
  type SpaceFolder,
  type SpaceSearchHit,
  type SpaceSearchResponse,
  type SpaceSummary,
} from "../../lib/api/spaces";
import { ApiError } from "../../lib/api/request";
import { count, formatBytes } from "../../lib/format";
import { useMemberProfile } from "../../lib/profile-store";
import { relativeTime } from "../../lib/relative-time";
import { useDebounced } from "../../lib/use-debounced";
import { AccessSummaryPill, resolveAccessSummary } from "./access-pill";
import { DocumentViewer } from "./DocumentViewer";
import { classifyDocument, isReadmeDocument, stripSnippetHtml } from "./file-helpers";
import { ProgressiveMarkdown } from "./ProgressiveMarkdown";
import { SpaceShareDialog } from "./SpaceShareDialog";
import {
  DocStatusDot,
  DocTypeIcon,
  INTERNAL_DOC_DRAG_MIME,
  MoveToFolderDialog,
  type MoveTarget,
  notifySpaceWorkspaceChanged,
  SpaceSidebar,
  subscribeSpaceWorkspaceChanged,
} from "./SpaceSidebar";
import { SPACES_HOME, type SpaceDocPanel, type SpacesFilter, type SpacesRoute } from "./spaces-route";
import {
  applySpaceList,
  getCachedDocumentDetail,
  getCachedDocumentMarkdown,
  getCachedSpaceWorkspace,
  getInFlightDraftFlush,
  getSpacesCacheEpoch,
  invalidateCachedSpaceWorkspace,
  isCachedSpaceWorkspaceFresh,
  mergeSpaceEventWorkspace,
  resolveSpaceEventNavigation,
  setCachedDocumentDetail,
  setCachedDocumentMarkdown,
  setCachedSpaceWorkspace,
  subscribeSpaceEvents,
  useSpaces,
} from "./spaces-store";

type Navigate = (next: SpacesRoute, opts?: { replace?: boolean }) => void;

export interface SpaceWorkspaceNavigateTarget {
  spaceId?: string | null;
  folderId?: string | null;
  docId?: string | null;
  versionId?: string | null;
  mode?: "view" | "edit";
  chunk?: number | null;
  page?: number | null;
  panel?: SpaceDocPanel | null;
  showDeleted?: boolean;
}

export interface SpaceWorkspaceProps {
  spaceId: string;
  folderId?: string | null;
  docId?: string | null;
  versionId?: string | null;
  mode?: "view" | "edit";
  chunk?: number | null;
  page?: number | null;
  panel?: SpaceDocPanel | null;
  showDeleted?: boolean;
  /** "space" (default, standalone Spaces surface) or "project" (embedded inside a Project). */
  surface?: "space" | "project";
  /** Display title override when embedded inside a Project. */
  projectTitle?: string;
  /** Optional right-side header actions (e.g. Project Overview / Share buttons). */
  headerActions?: ReactNode;
  onBack?: () => void;
  onNavigate: (next: SpaceWorkspaceNavigateTarget, opts?: { replace?: boolean }) => void;
}

// --- Folder Drop Extraction (DataTransferItem.webkitGetAsEntry) ---

interface WebkitEntry {
  isFile: boolean;
  isDirectory: boolean;
  name: string;
}

interface WebkitFileEntry extends WebkitEntry {
  isFile: true;
  file(success: (file: File) => void, error?: (err: unknown) => void): void;
}

interface WebkitDirectoryReader {
  readEntries(success: (entries: WebkitEntry[]) => void, error?: (err: unknown) => void): void;
}

interface WebkitDirectoryEntry extends WebkitEntry {
  isDirectory: true;
  createReader(): WebkitDirectoryReader;
}

interface DroppedFileItem {
  file: File;
  relativePath?: string;
}

async function readDirectoryAllEntries(dir: WebkitDirectoryEntry): Promise<WebkitEntry[]> {
  const reader = dir.createReader();
  const out: WebkitEntry[] = [];
  for (;;) {
    const batch = await new Promise<WebkitEntry[]>((resolve, reject) => {
      reader.readEntries(resolve, reject);
    });
    if (batch.length === 0) break;
    out.push(...batch);
  }
  return out;
}

async function collectEntries(entry: WebkitEntry, prefix = ""): Promise<DroppedFileItem[]> {
  if (entry.isFile) {
    const file = await new Promise<File>((resolve, reject) => {
      (entry as WebkitFileEntry).file(resolve, reject);
    });
    const rel = prefix ? `${prefix}/${file.name}` : undefined;
    return [{ file, relativePath: rel }];
  }
  if (entry.isDirectory) {
    const nextPrefix = prefix ? `${prefix}/${entry.name}` : entry.name;
    const children = await readDirectoryAllEntries(entry as WebkitDirectoryEntry);
    const results: DroppedFileItem[] = [];
    for (const child of children) {
      results.push(...(await collectEntries(child, nextPrefix)));
    }
    return results;
  }
  return [];
}

async function extractDroppedFiles(dataTransfer: DataTransfer): Promise<DroppedFileItem[]> {
  const items = Array.from(dataTransfer.items ?? []);
  const entries = items
    .map((item) => {
      const fn = (item as DataTransferItem & { webkitGetAsEntry?: () => WebkitEntry | null }).webkitGetAsEntry;
      return typeof fn === "function" ? fn.call(item) : null;
    })
    .filter((e): e is WebkitEntry => e !== null);

  if (entries.length > 0) {
    const collected: DroppedFileItem[] = [];
    for (const entry of entries) {
      collected.push(...(await collectEntries(entry)));
    }
    if (collected.length > 0) return collected;
  }

  return Array.from(dataTransfer.files ?? []).map((file) => ({
    file,
    relativePath: (file as File & { webkitRelativePath?: string }).webkitRelativePath || undefined,
  }));
}

function isExternalFileDrag(e: DragEvent): boolean {
  const types = Array.from(e.dataTransfer.types ?? []);
  return types.includes("Files") && !types.includes(INTERNAL_DOC_DRAG_MIME);
}

function matchModeLabel(mode: string): string {
  switch (mode) {
    case "hybrid+rerank":
      return "Hybrid · Reranked";
    case "fts+rerank":
      return "Keyword · Reranked";
    case "vector+rerank":
      return "Semantic · Reranked";
    case "hybrid":
      return "Hybrid";
    case "vector":
      return "Semantic";
    case "fts":
      return "Keyword";
    default:
      return "Keyword";
  }
}

// --- Create / Edit Space Modal (Unified: No Private/Org Split) ---

function SpaceFormDialog({
  open,
  onOpenChange,
  initial,
  onSubmit,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  initial?: { name: string; description: string };
  onSubmit: (values: { name: string; description: string; agent_writable?: boolean }) => Promise<void>;
}) {
  const isEditing = Boolean(initial);
  const [name, setName] = useState(initial?.name ?? "");
  const [description, setDescription] = useState(initial?.description ?? "");
  const [agentWritable, setAgentWritable] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!open) return;
    setName(initial?.name ?? "");
    setDescription(initial?.description ?? "");
    setAgentWritable(false);
    setError(null);
  }, [open, initial?.name, initial?.description]);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) {
      setError("Space name is required.");
      return;
    }
    setSaving(true);
    setError(null);
    try {
      await onSubmit({
        name: name.trim(),
        description: description.trim(),
        ...(!isEditing ? { agent_writable: agentWritable } : {}),
      });
      onOpenChange(false);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not save space.");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="w-[calc(100vw-2rem)] max-w-md">
        <DialogHeader>
          <DialogTitle className="text-base font-semibold">
            {isEditing ? "Rename & description" : "New space"}
          </DialogTitle>
          <DialogDescription className="text-sm">
            {isEditing
              ? "Update this space’s name and description."
              : "Create a workspace for pages and files. You can share it with people, teams, or everyone in your organization right after."}
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(e) => void handleSubmit(e)} className="space-y-4">
          <div className="space-y-1.5">
            <label htmlFor="space-name" className="block text-sm font-medium text-foreground">
              Name
            </label>
            <Input
              id="space-name"
              type="text"
              autoFocus
              required
              maxLength={120}
              placeholder="e.g. Engineering Handbook"
              value={name}
              disabled={saving}
              onChange={(e) => setName(e.target.value)}
              className="text-sm"
            />
          </div>

          <div className="space-y-1.5">
            <label htmlFor="space-desc" className="block text-sm font-medium text-foreground">
              Description
            </label>
            <Textarea
              id="space-desc"
              rows={3}
              maxLength={1000}
              placeholder="What kind of knowledge lives here? (optional)"
              value={description}
              disabled={saving}
              onChange={(e) => setDescription(e.target.value)}
              className="text-sm"
            />
          </div>

          {!isEditing && (
            <div className="space-y-2 border-t border-border/70 pt-3">
              <label className="flex cursor-pointer items-start gap-2.5 text-sm">
                <input
                  type="checkbox"
                  checked={agentWritable}
                  disabled={saving}
                  onChange={(e) => setAgentWritable(e.target.checked)}
                  className="mt-0.5 size-4 shrink-0 rounded border-border accent-primary"
                />
                <span className="min-w-0">
                  <span className="block text-sm font-medium text-foreground">Allow agents to write</span>
                  <span className="block text-sm text-muted-foreground">
                    Let agents acting for editors create and update versioned Markdown pages.
                  </span>
                </span>
              </label>
            </div>
          )}

          {error && (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}

          <DialogFooter>
            <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" size="sm" disabled={saving || !name.trim()}>
              {saving && <Spinner className="size-3.5" />}
              {isEditing ? "Save changes" : "Create space"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// --- Folder Create / Rename Modal ---

function FolderDialog({
  open,
  onOpenChange,
  title,
  initialName = "",
  submitLabel,
  onSubmit,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  initialName?: string;
  submitLabel: string;
  onSubmit: (name: string) => Promise<void>;
}) {
  const [name, setName] = useState(initialName);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (open) {
      setName(initialName);
      setError(null);
    }
  }, [open, initialName]);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) return;
    setSaving(true);
    setError(null);
    try {
      await onSubmit(name.trim());
      onOpenChange(false);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not save folder.");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="w-[calc(100vw-2rem)] max-w-sm">
        <DialogHeader>
          <DialogTitle className="text-base font-semibold">{title}</DialogTitle>
        </DialogHeader>
        <form onSubmit={(e) => void submit(e)} className="space-y-4">
          <Input
            type="text"
            autoFocus
            required
            maxLength={160}
            placeholder="Folder name"
            value={name}
            disabled={saving}
            onChange={(e) => setName(e.target.value)}
            className="text-sm"
          />
          {error && (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" size="sm" disabled={saving || !name.trim()}>
              {saving && <Spinner className="size-3.5" />}
              {submitLabel}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// --- Folder README Auto-Display Card ---

function FolderReadmeSection({
  spaceId,
  readmeDoc,
  canEdit,
  includeDeleted = false,
  onOpenDoc,
}: {
  spaceId: string;
  readmeDoc: SpaceDocument;
  canEdit: boolean;
  includeDeleted?: boolean;
  onOpenDoc: (docId: string) => void;
}) {
  const resolveCachedReadme = useCallback(() => {
    const cachedDoc = getCachedDocumentDetail(spaceId, readmeDoc.id, includeDeleted);
    if (cachedDoc && cachedDoc.document.updated_at === readmeDoc.updated_at) {
      return cachedDoc.markdown_content;
    }
    return getCachedDocumentMarkdown(spaceId, readmeDoc.id, readmeDoc.updated_at, includeDeleted);
  }, [spaceId, readmeDoc.id, readmeDoc.updated_at, includeDeleted]);

  const [content, setContent] = useState<string | null>(() => resolveCachedReadme());
  const contentRef = useRef<string | null>(content);
  contentRef.current = content;
  const [loading, setLoading] = useState(() => content === null);
  const [navigating, setNavigating] = useState(false);

  useEffect(() => {
    let dead = false;
    const epoch = getSpacesCacheEpoch();
    const cached = resolveCachedReadme();
    if (cached !== null) {
      setContent(cached);
      setLoading(false);
      setNavigating(false);
      return;
    }
    if (contentRef.current !== null) {
      setNavigating(true);
      setLoading(false);
    } else {
      setLoading(true);
      setNavigating(false);
    }
    getSpaceDocumentMarkdown(spaceId, readmeDoc.id, includeDeleted ? { includeDeleted: true } : undefined)
      .then((text) => {
        if (dead || epoch !== getSpacesCacheEpoch()) return;
        setCachedDocumentMarkdown(spaceId, readmeDoc.id, readmeDoc.updated_at, includeDeleted, text, epoch);
        setContent(text);
      })
      .catch(() => {
        if (!dead) setContent(null);
      })
      .finally(() => {
        if (!dead) {
          setLoading(false);
          setNavigating(false);
        }
      });
    return () => {
      dead = true;
    };
  }, [spaceId, readmeDoc.id, readmeDoc.updated_at, includeDeleted, resolveCachedReadme]);

  return (
    <section className="relative overflow-hidden rounded-2xl border border-border/80 bg-card/40 px-6 py-6 sm:px-8 sm:py-7">
      {navigating && <NavigationProgress label="Loading README" />}
      <div className="mb-4 flex items-center justify-between gap-2 border-b border-border/60 pb-3">
        <button
          type="button"
          onClick={() => onOpenDoc(readmeDoc.id)}
          className="inline-flex min-w-0 items-center gap-1.5 text-sm font-medium text-muted-foreground transition-colors hover:text-foreground"
        >
          <Icon icon={Layers01Icon} className="size-3.5 shrink-0" />
          <FadeText>{readmeDoc.filename || readmeDoc.title}</FadeText>
        </button>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          onClick={() => onOpenDoc(readmeDoc.id)}
          className="h-7 gap-1 px-2 text-sm text-muted-foreground hover:text-foreground"
        >
          <Icon icon={PencilEdit01Icon} className="size-3" />
          {canEdit ? "Edit page" : "Open page"}
        </Button>
      </div>

      {loading ? (
        <div aria-busy="true" className="space-y-2.5 py-2">
          <Skeleton className="h-3 w-4/5 max-w-full" />
          <Skeleton className="h-3 w-3/5 max-w-full" />
          <Skeleton className="h-3 w-4/5 max-w-full" />
          <Skeleton className="h-3 w-2/5 max-w-full" />
        </div>
      ) : content && content.trim() !== "" ? (
        <ProgressiveMarkdown content={content} includeDeleted={includeDeleted} />
      ) : (
        <p className="text-sm text-muted-foreground">This README is empty.</p>
      )}
    </section>
  );
}

// Highlight matching query tokens inside search snippets cleanly without HTML injection.
function HighlightedSnippet({ text, query }: { text: string; query: string }) {
  const clean = stripSnippetHtml(text);
  const terms = query
    .trim()
    .split(/\s+/)
    .filter((t) => t.length >= 2)
    .slice(0, 6);
  if (terms.length === 0) return <>{clean}</>;
  const escaped = terms.map((t) => t.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
  const re = new RegExp(`(${escaped.join("|")})`, "gi");
  const parts = clean.split(re);
  return (
    <>
      {parts.map((part, idx) =>
        idx % 2 === 1 ? (
          <mark key={idx} className="rounded-xs bg-primary/15 px-0.5 font-medium text-foreground">
            {part}
          </mark>
        ) : (
          <span key={idx}>{part}</span>
        ),
      )}
    </>
  );
}

// --- Index View (/spaces) ---

function SpacesIndex({ route, onNavigate }: { route: SpacesRoute; onNavigate: Navigate }) {
  const { spaces, deletedSpaces, ready, canCreate } = useSpaces();
  const me = useMemberProfile();
  const isAdmin = me?.role === "admin";
  const showDeleted = Boolean(route.showDeleted);

  const [createOpen, setCreateOpen] = useState(false);
  const [cardContext, setCardContext] = useState<{ space: SpaceSummary; point: ContextMenuPoint } | null>(null);
  const [sharingSpace, setSharingSpace] = useState<SpaceSummary | null>(null);
  const [editingSpace, setEditingSpace] = useState<SpaceSummary | null>(null);
  const [deletingSpace, setDeletingSpace] = useState<SpaceSummary | null>(null);
  const [deletingSpaceBusy, setDeletingSpaceBusy] = useState(false);
  const [permanentDeleteSpace, setPermanentDeleteSpace] = useState<SpaceSummary | null>(null);
  const [permanentDeleteBusy, setPermanentDeleteBusy] = useState(false);
  const [restoringSpaceId, setRestoringSpaceId] = useState<string | null>(null);
  const [queryInput, setQueryInput] = useState(route.q ?? "");
  const debouncedQuery = useDebounced(queryInput.trim(), 280);
  const [searchResult, setSearchResult] = useState<SpaceSearchResponse | null>(null);
  const [searching, setSearching] = useState(false);
  const [searchError, setSearchError] = useState<string | null>(null);
  const searchInputRef = useRef<HTMLInputElement | null>(null);
  const searchSeqRef = useRef(0);

  const activeFilter: "all" | "editable" = route.filter === "editable" ? "editable" : "all";
  const activeSpaces = useMemo(() => spaces.filter((s) => !s.deleted_at), [spaces]);

  // Seed active + trashed lists and creation policy once via HTTP if the WebSocket hasn't pushed space_list yet.
  // Once connected (and on every reconnect), authoritative `space_list` and `space_event` frames reconcile both lists.
  useEffect(() => {
    if (ready) return;
    let dead = false;
    Promise.all([listSpaces({ includeDeleted: true }), getSpacePolicy().catch(() => null)])
      .then(([rows, policy]) => {
        if (!dead) {
          applySpaceList(
            rows.filter((s) => !s.deleted_at),
            policy?.can_create,
            rows.filter((s) => Boolean(s.deleted_at)),
          );
        }
      })
      .catch(() => {
        // WS will deliver when connected.
      });
    return () => {
      dead = true;
    };
  }, [ready]);

  // Keep input aligned with URL changes (e.g. browser back/forward) without
  // clobbering trailing spaces while the user is actively typing.
  useEffect(() => {
    const nextQ = route.q ?? "";
    setQueryInput((prev) => (prev.trim() === nextQ ? prev : nextQ));
  }, [route.q]);

  // Execute global hybrid RAG search whenever query settles.
  const runSearch = useCallback(async (q: string) => {
    const seq = ++searchSeqRef.current;
    const trimmed = q.trim();
    if (trimmed.length < 2) {
      setSearchResult(null);
      setSearchError(null);
      setSearching(false);
      return;
    }
    setSearching(true);
    setSearchError(null);
    try {
      const res = await searchSpaces({ query: trimmed, limit: 15 });
      if (searchSeqRef.current !== seq) return;
      setSearchResult(res);
    } catch (err: unknown) {
      if (searchSeqRef.current !== seq) return;
      setSearchError(err instanceof Error ? err.message : "Search failed.");
    } finally {
      if (searchSeqRef.current === seq) setSearching(false);
    }
  }, []);

  useEffect(() => {
    void runSearch(debouncedQuery);
  }, [debouncedQuery, runSearch]);

  const updateUrlQuery = useCallback(
    (q: string, filter: SpacesFilter, nextShowDeleted: boolean = showDeleted) => {
      onNavigate(
        {
          spaceId: null,
          ...(q.trim() ? { q: q.trim() } : {}),
          ...(filter !== "all" ? { filter } : {}),
          ...(nextShowDeleted ? { showDeleted: true } : {}),
        },
        { replace: true },
      );
    },
    [onNavigate, showDeleted],
  );

  const toggleShowDeleted = useCallback(() => {
    const next = !showDeleted;
    onNavigate({
      spaceId: null,
      ...(queryInput.trim() ? { q: queryInput.trim() } : {}),
      ...(activeFilter !== "all" ? { filter: activeFilter } : {}),
      ...(next ? { showDeleted: true } : {}),
    });
  }, [onNavigate, showDeleted, queryInput, activeFilter]);

  // Sync settled query to URL without fighting keystrokes.
  useEffect(() => {
    const currentUrlQ = route.q ?? "";
    if (debouncedQuery !== currentUrlQ) {
      updateUrlQuery(debouncedQuery, activeFilter);
    }
  }, [activeFilter, debouncedQuery, route.q, updateUrlQuery]);

  // Only show the All | Can edit filter when the user has both read-only and editable spaces.
  const showEditFilter = useMemo(() => {
    let hasEditable = false;
    let hasReadOnly = false;
    for (const space of activeSpaces) {
      if (space.can_edit) hasEditable = true;
      else hasReadOnly = true;
      if (hasEditable && hasReadOnly) return true;
    }
    return false;
  }, [activeSpaces]);

  const filteredSpaces = useMemo(() => {
    const q = queryInput.trim().toLowerCase();
    return activeSpaces.filter((space) => {
      if (activeFilter === "editable" && !space.can_edit) return false;
      if (q && !`${space.name} ${space.description} ${space.owner_label}`.toLowerCase().includes(q)) {
        return false;
      }
      return true;
    });
  }, [activeSpaces, activeFilter, queryInput]);

  const filteredDeletedSpaces = useMemo(() => {
    const q = queryInput.trim().toLowerCase();
    return deletedSpaces.filter((space) => {
      if (activeFilter === "editable" && !space.can_edit) return false;
      if (q && !`${space.name} ${space.description} ${space.owner_label}`.toLowerCase().includes(q)) {
        return false;
      }
      return true;
    });
  }, [deletedSpaces, activeFilter, queryInput]);

  const handleCreate = async (values: { name: string; description: string; agent_writable?: boolean }) => {
    const created = await createSpace({
      name: values.name,
      description: values.description,
      agent_writable: values.agent_writable,
    });
    // Persist non-default behavior flag via PATCH in case POST ignores it.
    if (values.agent_writable === true) {
      await updateSpace(created.id, {
        agent_writable: true,
      }).catch(() => {
        // Non-fatal if server already applied it or flag is unsupported.
      });
    }
    toast.success("Space created", { description: created.name });
    onNavigate({ spaceId: created.id });
  };

  const refreshSpaceList = async () => {
    try {
      const rows = await listSpaces({ includeDeleted: true });
      applySpaceList(
        rows.filter((s) => !s.deleted_at),
        undefined,
        rows.filter((s) => Boolean(s.deleted_at)),
      );
    } catch {
      // Socket updates will keep list in sync.
    }
  };

  const handleEditIndexSpace = async (values: { name: string; description: string }) => {
    if (!editingSpace) return;
    await updateSpace(editingSpace.id, { name: values.name, description: values.description });
    await refreshSpaceList();
    toast.success("Space updated");
  };

  const handleRestoreIndexSpace = async (space: SpaceSummary) => {
    setRestoringSpaceId(space.id);
    try {
      await restoreSpace(space.id);
      await refreshSpaceList();
      toast.success("Space restored", { description: space.name });
    } catch (err: unknown) {
      toast.error("Could not restore space", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setRestoringSpaceId(null);
    }
  };

  const handleDeleteIndexSpace = async () => {
    if (!deletingSpace) return;
    const target = deletingSpace;
    setDeletingSpaceBusy(true);
    try {
      await deleteSpace(target.id);
      setDeletingSpace(null);
      await refreshSpaceList();
      toast.success("Moved to trash", {
        description: target.name,
        action: {
          label: "Undo",
          onClick: () => void handleRestoreIndexSpace(target),
        },
      });
    } catch (err: unknown) {
      toast.error("Could not move space to trash", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeletingSpaceBusy(false);
    }
  };

  const handlePermanentDeleteIndexSpace = async () => {
    if (!permanentDeleteSpace) return;
    const target = permanentDeleteSpace;
    setPermanentDeleteBusy(true);
    try {
      await deleteSpace(target.id, { permanent: true });
      setPermanentDeleteSpace(null);
      await refreshSpaceList();
      toast.success("Space permanently deleted", { description: target.name });
    } catch (err: unknown) {
      toast.error("Could not permanently delete space", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setPermanentDeleteBusy(false);
    }
  };

  const canPermanentlyDeleteSpace = (space: SpaceSummary) => isAdmin || Boolean(space.can_permanently_delete);

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/70 bg-background px-3 sm:px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-1.5">
          <MobileShellHeaderLeading />
          <h1 className="text-sm font-semibold text-foreground">Spaces</h1>
        </div>
        <div className="flex shrink-0 items-center gap-1">
          {canCreate && (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              aria-label="New space"
              title="New space"
              onClick={() => setCreateOpen(true)}
              className="size-8"
            >
              <Icon icon={Add01Icon} className="size-4" />
            </Button>
          )}
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label="Spaces options"
                title="Spaces options"
                className="size-8 text-muted-foreground hover:text-foreground"
              >
                <Icon icon={MoreHorizontalIcon} className="size-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-48">
              <DropdownMenuItem onSelect={toggleShowDeleted} className="text-sm">
                <Icon icon={Delete02Icon} className="size-3.5" />
                <span>Show deleted</span>
                {showDeleted && <Icon icon={Tick02Icon} className="ml-auto size-3.5" />}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </header>
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
        <div className="work-page-content space-y-6 pt-6 pb-14">
          <p className="text-sm text-muted-foreground">
            Write pages, organize documents, and search shared knowledge with citations.
          </p>
          {/* Prominent Global Hybrid Search Bar (Cmd/Ctrl+K) */}
          <div className="space-y-3">
            <form
              onSubmit={(e) => {
                e.preventDefault();
                updateUrlQuery(queryInput, activeFilter);
                void runSearch(queryInput);
              }}
              className="relative"
            >
              <Icon
                icon={Search01Icon}
                className="pointer-events-none absolute left-3.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground"
              />
              <Input
                ref={searchInputRef}
                type="text"
                role="searchbox"
                autoComplete="off"
                aria-label="Search across all spaces"
                placeholder="Search pages, PDFs, or ask a question across all spaces…"
                value={queryInput}
                onChange={(e) => {
                  setQueryInput(e.target.value);
                }}
                onKeyDown={(e) => {
                  if (e.key === "Escape" && queryInput) {
                    e.preventDefault();
                    setQueryInput("");
                    setSearchResult(null);
                    updateUrlQuery("", activeFilter);
                  }
                }}
                className="h-11 rounded-xl border-border bg-card pl-10 pr-20 text-sm shadow-2xs"
              />
              <div className="absolute right-2.5 top-1/2 flex -translate-y-1/2 items-center gap-1.5">
                {searching && <Spinner className="size-4 text-muted-foreground" />}
                {queryInput && (
                  <button
                    type="button"
                    aria-label="Clear search"
                    onClick={() => {
                      setQueryInput("");
                      setSearchResult(null);
                      updateUrlQuery("", activeFilter);
                      searchInputRef.current?.focus();
                    }}
                    className="rounded-md p-1 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                  >
                    <Icon icon={Cancel01Icon} className="size-4" />
                  </button>
                )}
              </div>
            </form>

            {searchError && (
              <p role="alert" className="text-sm text-destructive">
                {searchError}
              </p>
            )}

            {queryInput.trim().length >= 2 &&
              (searching && !searchResult ? (
                <div className="flex items-center gap-2 rounded-xl border border-border bg-card/60 px-4 py-6 text-sm text-muted-foreground">
                  <Spinner className="size-4" />
                  <span>Searching across spaces…</span>
                </div>
              ) : searchResult ? (
                <section className="overflow-hidden rounded-xl border border-border bg-card">
                  <div className="flex items-center justify-between gap-2 border-b border-border/70 px-4 py-2.5">
                    <div className="flex items-center gap-2 text-sm font-medium text-foreground">
                      <Icon icon={SparklesIcon} className="size-3.5 text-muted-foreground" />
                      <span>
                        {searchResult.hits.length === 0
                          ? "No matching passages"
                          : `${count(searchResult.hits.length, "passage")} found`}
                      </span>
                    </div>
                    <span className="text-sm text-muted-foreground">{matchModeLabel(searchResult.mode)}</span>
                  </div>

                  {searchResult.hits.length === 0 ? (
                    <p className="px-4 py-8 text-center text-sm text-muted-foreground">
                      No passages matched “{searchResult.query}”. Try different keywords or a broader phrase.
                    </p>
                  ) : (
                    <div className="divide-y divide-border/70">
                      {searchResult.hits.map((hit: SpaceSearchHit) => (
                        <button
                          key={hit.chunk_id}
                          type="button"
                          onClick={() =>
                            onNavigate({
                              spaceId: hit.space_id,
                              docId: hit.document_id,
                              chunk: hit.chunk_index,
                              ...(hit.page_number !== null ? { page: hit.page_number } : {}),
                            })
                          }
                          className="group flex w-full min-w-0 flex-col gap-1 px-4 py-3 text-left transition-colors hover:bg-accent/45"
                        >
                          <div className="flex min-w-0 items-baseline justify-between gap-3">
                            <FadeText className="flex-1 font-medium text-foreground group-hover:underline">
                              {hit.title || hit.filename}
                            </FadeText>
                            <FadeText fadeWidth={12} className="max-w-44 shrink-0 text-sm text-muted-foreground">
                              {hit.space_name}
                              {hit.page_number !== null ? ` · p. ${hit.page_number}` : ""}
                            </FadeText>
                          </div>
                          {hit.heading_path && (
                            <FadeText className="text-sm text-muted-foreground/80">{hit.heading_path}</FadeText>
                          )}
                          <p className="line-clamp-2 text-sm leading-relaxed text-muted-foreground">
                            <HighlightedSnippet text={hit.snippet || hit.content} query={searchResult.query} />
                          </p>
                        </button>
                      ))}
                    </div>
                  )}
                </section>
              ) : null)}
          </div>

          {/* Hide empty space grid noise while actively searching document passages */}
          {!(queryInput.trim().length >= 2 && filteredSpaces.length === 0) && (
            <>
              {/* Minimal Filter Bar (All | Can edit — only when user has both) */}
              {(showEditFilter || ready) && (
                <div className="flex flex-wrap items-center justify-between gap-2">
                  {showEditFilter ? (
                    <div className="inline-flex items-center gap-1 rounded-lg border border-border bg-muted/30 p-0.5">
                      {(
                        [
                          { id: "all", label: "All" },
                          { id: "editable", label: "Can edit" },
                        ] as const
                      ).map(({ id, label }) => {
                        const selected = activeFilter === id;
                        return (
                          <button
                            key={id}
                            type="button"
                            onClick={() => updateUrlQuery(queryInput, id)}
                            className={`rounded-md px-3 py-1 text-sm font-medium transition-colors ${
                              selected
                                ? "bg-background text-foreground shadow-2xs"
                                : "text-muted-foreground hover:text-foreground"
                            }`}
                          >
                            {label}
                          </button>
                        );
                      })}
                    </div>
                  ) : (
                    <div />
                  )}
                  {ready && (
                    <span className="shrink-0 text-sm text-muted-foreground">
                      {count(filteredSpaces.length, "space", "spaces")}
                    </span>
                  )}
                </div>
              )}

              {/* Spacious Space Cards */}
              {!ready ? (
                <SkeletonRows rows={4} />
              ) : activeSpaces.length === 0 ? (
                !showDeleted || filteredDeletedSpaces.length === 0 ? (
                  <div className="py-12">
                    <EmptyState
                      icon={Layers01Icon}
                      title="No spaces yet"
                      hint={
                        canCreate
                          ? "Create a space to write pages and upload PDFs, Office docs, and spreadsheets your team and agents can search."
                          : "No spaces available yet. Ask an organization admin to create or share a space."
                      }
                      action={
                        canCreate ? (
                          <Button type="button" size="sm" onClick={() => setCreateOpen(true)} className="text-sm">
                            <Icon icon={Add01Icon} className="size-4" />
                            New space
                          </Button>
                        ) : undefined
                      }
                    />
                  </div>
                ) : null
              ) : filteredSpaces.length === 0 ? (
                <div className="py-10">
                  <EmptyState
                    icon={Layers01Icon}
                    title="No matching spaces"
                    hint={canCreate ? "Try another filter or create a new space." : "Try another search term."}
                  />
                </div>
              ) : (
                <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
                  {filteredSpaces.map((space) => {
                    const accessLabel = resolveAccessSummary(space);
                    return (
                      <button
                        key={space.id}
                        type="button"
                        onClick={() => onNavigate({ spaceId: space.id })}
                        onContextMenu={(e) => {
                          e.preventDefault();
                          setCardContext({ space, point: { x: e.clientX, y: e.clientY } });
                        }}
                        className="group flex min-w-0 flex-col justify-between gap-4 rounded-xl border border-border bg-card p-5 text-left transition-all hover:border-foreground/25 hover:shadow-xs focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                      >
                        <div className="min-w-0 space-y-2.5">
                          <div className="flex items-start justify-between gap-2.5">
                            <div className="flex min-w-0 flex-1 items-center gap-2.5">
                              <span className="flex size-8 shrink-0 items-center justify-center rounded-lg border border-border/80 bg-muted/40 text-foreground">
                                <Icon icon={Layers01Icon} className="size-4" />
                              </span>
                              <FadeText as="h3" className="text-base font-semibold tracking-tight text-foreground">
                                {space.name}
                              </FadeText>
                            </div>
                          </div>

                          {space.description ? (
                            <p className="line-clamp-2 text-sm leading-relaxed text-muted-foreground">
                              {space.description}
                            </p>
                          ) : (
                            <p className="text-sm text-muted-foreground/50">No description</p>
                          )}

                          {/* Subtle Sharing & Behavior Metadata */}
                          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 pt-0.5 text-sm text-muted-foreground">
                            <AccessSummaryPill label={accessLabel} />
                            {space.agent_writable && (
                              <span
                                title="Agents can create and edit Markdown pages"
                                className="inline-flex items-center gap-1"
                              >
                                <Icon icon={Robot01Icon} className="size-3.5" />
                                Agent write
                              </span>
                            )}
                          </div>
                        </div>

                        <div className="space-y-2 pt-1">
                          {(space.indexing_count > 0 || space.failed_count > 0) && (
                            <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
                              {space.indexing_count > 0 && (
                                <span className="inline-flex items-center gap-1.5 font-medium text-amber-700 dark:text-amber-300">
                                  <span className="size-1.5 animate-pulse rounded-full bg-amber-500" />
                                  {space.indexing_count} indexing
                                </span>
                              )}
                              {space.failed_count > 0 && (
                                <span className="inline-flex items-center gap-1 font-medium text-destructive">
                                  <Icon icon={AlertCircleIcon} className="size-3.5" />
                                  {space.failed_count} failed
                                </span>
                              )}
                            </div>
                          )}

                          <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border/60 pt-3 text-sm text-muted-foreground">
                            <span>
                              {count(space.document_count, "doc")} · {formatBytes(space.total_size_bytes)}
                            </span>
                            <span>{relativeTime(space.updated_at)}</span>
                          </div>
                        </div>
                      </button>
                    );
                  })}
                </div>
              )}

              {/* Deleted Spaces Section (shown when Show deleted is toggled on) */}
              {showDeleted && (
                <section aria-label="Deleted spaces" className="space-y-3 border-t border-border/70 pt-6">
                  <div className="flex items-center justify-between gap-2">
                    <h2 className="flex items-center gap-2 text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                      <Icon icon={Delete02Icon} className="size-3.5" />
                      <span>Deleted spaces</span>
                    </h2>
                    {ready && (
                      <span className="text-sm text-muted-foreground">
                        {count(filteredDeletedSpaces.length, "space", "spaces")}
                      </span>
                    )}
                  </div>

                  {!ready && filteredDeletedSpaces.length === 0 ? (
                    <SkeletonRows rows={2} />
                  ) : filteredDeletedSpaces.length === 0 ? (
                    <p className="rounded-xl border border-dashed border-border/80 bg-muted/15 px-4 py-6 text-center text-sm text-muted-foreground">
                      No deleted spaces.
                    </p>
                  ) : (
                    <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
                      {filteredDeletedSpaces.map((space) => {
                        const allowPermDelete = canPermanentlyDeleteSpace(space);
                        const restoringThis = restoringSpaceId === space.id;
                        return (
                          <div
                            key={space.id}
                            role="button"
                            tabIndex={0}
                            onClick={() => onNavigate({ spaceId: space.id, showDeleted: true })}
                            onKeyDown={(e) => {
                              if (e.key === "Enter" || e.key === " ") {
                                e.preventDefault();
                                onNavigate({ spaceId: space.id, showDeleted: true });
                              }
                            }}
                            onContextMenu={(e) => {
                              e.preventDefault();
                              setCardContext({ space, point: { x: e.clientX, y: e.clientY } });
                            }}
                            className="group flex min-w-0 cursor-pointer flex-col justify-between gap-4 rounded-xl border border-dashed border-border/90 bg-muted/20 p-5 text-left transition-all hover:border-foreground/25 hover:bg-muted/30 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                          >
                            <div className="min-w-0 space-y-2.5">
                              <div className="flex items-start justify-between gap-2.5">
                                <div className="flex min-w-0 flex-1 items-center gap-2.5">
                                  <span className="flex size-8 shrink-0 items-center justify-center rounded-lg border border-border/80 bg-background/70 text-muted-foreground">
                                    <Icon icon={Delete02Icon} className="size-4" />
                                  </span>
                                  <FadeText
                                    as="h3"
                                    className="text-base font-semibold tracking-tight text-foreground/85"
                                  >
                                    {space.name}
                                  </FadeText>
                                </div>
                                <span className="shrink-0 text-sm font-medium text-destructive">In trash</span>
                              </div>

                              {space.description ? (
                                <p className="line-clamp-2 text-sm leading-relaxed text-muted-foreground">
                                  {space.description}
                                </p>
                              ) : (
                                <p className="text-sm text-muted-foreground/50">No description</p>
                              )}

                              <p className="text-sm text-muted-foreground">
                                Deleted {space.deleted_at ? relativeTime(space.deleted_at) : "recently"}
                                {space.deleted_by_name ? ` by ${space.deleted_by_name}` : ""}
                              </p>
                            </div>

                            <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border/60 pt-3">
                              <span className="text-sm text-muted-foreground">
                                {count(space.document_count, "doc")}
                              </span>
                              <div
                                className="flex items-center gap-1.5"
                                onClick={(e) => e.stopPropagation()}
                                onKeyDown={(e) => e.stopPropagation()}
                              >
                                {space.can_manage && (
                                  <Button
                                    type="button"
                                    variant="outline"
                                    size="sm"
                                    disabled={restoringThis}
                                    onClick={() => void handleRestoreIndexSpace(space)}
                                    className="h-7 gap-1 px-2.5 text-sm"
                                  >
                                    {restoringThis ? (
                                      <Spinner className="size-3.5" />
                                    ) : (
                                      <Icon icon={RotateCcwIcon} className="size-3.5" />
                                    )}
                                    Restore
                                  </Button>
                                )}
                                {allowPermDelete && (
                                  <Button
                                    type="button"
                                    variant="ghost"
                                    size="sm"
                                    onClick={() => setPermanentDeleteSpace(space)}
                                    className="h-7 gap-1 px-2 text-sm text-destructive hover:bg-destructive/10 hover:text-destructive"
                                  >
                                    <Icon icon={Delete02Icon} className="size-3.5" />
                                    Delete permanently
                                  </Button>
                                )}
                              </div>
                            </div>
                          </div>
                        );
                      })}
                    </div>
                  )}
                </section>
              )}
            </>
          )}
        </div>
      </div>

      <PointerContextMenu point={cardContext?.point ?? null} onClose={() => setCardContext(null)} className="min-w-52">
        {cardContext &&
          (cardContext.space.deleted_at ? (
            <>
              <DropdownMenuItem
                onSelect={() => onNavigate({ spaceId: cardContext.space.id, showDeleted: true })}
                className="text-sm"
              >
                <Icon icon={Layers01Icon} className="size-3.5" />
                Open space
              </DropdownMenuItem>
              {cardContext.space.can_manage && (
                <DropdownMenuItem onSelect={() => void handleRestoreIndexSpace(cardContext.space)} className="text-sm">
                  <Icon icon={RotateCcwIcon} className="size-3.5" />
                  Restore
                </DropdownMenuItem>
              )}
              {canPermanentlyDeleteSpace(cardContext.space) && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    onSelect={() => setPermanentDeleteSpace(cardContext.space)}
                    className="text-sm text-destructive focus:text-destructive"
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" />
                    Delete permanently
                  </DropdownMenuItem>
                </>
              )}
            </>
          ) : (
            <>
              <DropdownMenuItem onSelect={() => onNavigate({ spaceId: cardContext.space.id })} className="text-sm">
                <Icon icon={Layers01Icon} className="size-3.5" />
                Open space
              </DropdownMenuItem>
              {(cardContext.space.can_manage || cardContext.space.can_edit) && (
                <DropdownMenuItem onSelect={() => setSharingSpace(cardContext.space)} className="text-sm">
                  <Icon icon={Share08Icon} className="size-3.5" />
                  Share &amp; settings
                </DropdownMenuItem>
              )}
              {cardContext.space.can_edit && (
                <DropdownMenuItem onSelect={() => setEditingSpace(cardContext.space)} className="text-sm">
                  <Icon icon={PencilEdit01Icon} className="size-3.5" />
                  Rename &amp; description
                </DropdownMenuItem>
              )}
              {cardContext.space.can_delete && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    onSelect={() => setDeletingSpace(cardContext.space)}
                    className="text-sm text-destructive focus:text-destructive"
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" />
                    Move to trash
                  </DropdownMenuItem>
                </>
              )}
            </>
          ))}
      </PointerContextMenu>

      {canCreate && <SpaceFormDialog open={createOpen} onOpenChange={setCreateOpen} onSubmit={handleCreate} />}

      {sharingSpace && (
        <SpaceShareDialog
          open
          onOpenChange={(open) => !open && setSharingSpace(null)}
          spaceId={sharingSpace.id}
          spaceName={sharingSpace.name}
          canManage={sharingSpace.can_manage}
          agentWritable={sharingSpace.agent_writable ?? false}
          accessSummary={resolveAccessSummary(sharingSpace)}
          onSaved={() => void refreshSpaceList()}
        />
      )}

      {editingSpace && (
        <SpaceFormDialog
          open
          onOpenChange={(open) => !open && setEditingSpace(null)}
          initial={{ name: editingSpace.name, description: editingSpace.description }}
          onSubmit={handleEditIndexSpace}
        />
      )}

      <AlertDialog open={deletingSpace !== null} onOpenChange={(open) => !open && setDeletingSpace(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Move “{deletingSpace?.name}” to trash?</AlertDialogTitle>
            <AlertDialogDescription>
              This space will be hidden from members and search. You can restore it anytime from Show deleted. Only
              organization admins can permanently delete it.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingSpaceBusy}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deletingSpaceBusy}
              onClick={() => void handleDeleteIndexSpace()}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deletingSpaceBusy && <Spinner className="size-4" />}
              Move to trash
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={permanentDeleteSpace !== null} onOpenChange={(open) => !open && setPermanentDeleteSpace(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Permanently delete space?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently erases all pages, files, versions, and search indexes and cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={permanentDeleteBusy}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={permanentDeleteBusy}
              onClick={(e) => {
                e.preventDefault();
                void handlePermanentDeleteIndexSpace();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {permanentDeleteBusy && <Spinner className="size-4" />}
              Delete permanently
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

// --- Cold-load Skeleton matching SpaceWorkspace layout ---

export function SpaceWorkspaceSkeleton({
  surface = "space",
  hasOpenDoc = false,
}: {
  surface?: "space" | "project";
  hasOpenDoc?: boolean;
}) {
  const isProject = surface === "project";
  const label = isProject ? "Loading workspace" : "Loading space";
  return (
    <div aria-busy="true" className="relative flex h-full min-h-0 flex-1 overflow-hidden bg-background">
      <NavigationProgress label={label} />
      {isProject && (
        <aside
          aria-hidden="true"
          className={`${
            hasOpenDoc ? "hidden md:flex" : "flex w-full md:flex"
          } min-h-0 shrink-0 flex-col border-r border-border bg-sidebar/40 md:w-[264px]`}
        >
          <div
            {...titleBarDragDeep}
            className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/70 px-3 ${TOP_ROW}`}
          >
            <Skeleton className="h-4 w-32" />
          </div>
          <div className="space-y-3 px-3 py-4">
            <Skeleton className="h-3 w-14" />
            <Skeleton className="h-3.5 w-4/5" />
            <Skeleton className="h-3.5 w-3/5" />
            <Skeleton className="h-3.5 w-2/3" />
            <Skeleton className="h-3.5 w-1/2" />
          </div>
        </aside>
      )}
      <div
        aria-hidden="true"
        className={
          !isProject || hasOpenDoc
            ? "flex min-h-0 min-w-0 flex-1 flex-col bg-background"
            : "hidden min-h-0 min-w-0 flex-col bg-background md:flex md:flex-1"
        }
      >
        <div
          {...(!isProject ? titleBarDragDeep : {})}
          className={`flex shrink-0 items-center gap-1.5 border-b border-border/70 px-3 sm:px-4 ${
            isProject ? "h-11" : `${TOP_ROW} ${CAPTION_BUTTONS_INSET}`
          }`}
        >
          {!isProject && <MobileShellHeaderLeading />}
          <Skeleton className="h-3.5 w-36" />
        </div>
        <div className="min-h-0 flex-1 overflow-hidden">
          <div className="mx-auto w-full max-w-3xl space-y-6 px-6 py-8 sm:px-10 sm:py-10">
            <Skeleton className="h-7 w-2/5" />
            <div className="space-y-2.5">
              <Skeleton className="h-3 w-4/5 max-w-full" />
              <Skeleton className="h-3 w-3/5 max-w-full" />
              <Skeleton className="h-3 w-4/5 max-w-full" />
              <Skeleton className="h-3 w-3/5 max-w-full" />
              <Skeleton className="h-3 w-2/5 max-w-full" />
            </div>
          </div>
        </div>
      </div>
    </div>
  );
}

// --- Reusable Workspace View (/spaces/<spaceId>... and /project/<id>/workspace/...) ---

export function SpaceWorkspace({
  spaceId,
  folderId,
  docId,
  versionId,
  mode,
  chunk,
  page,
  panel,
  showDeleted = false,
  surface = "space",
  projectTitle,
  headerActions,
  onBack,
  onNavigate,
}: SpaceWorkspaceProps) {
  const me = useMemberProfile();
  const isAdmin = me?.role === "admin";
  const isProject = surface === "project";

  const [detail, setDetail] = useState<SpaceDetail | null>(() => getCachedSpaceWorkspace(spaceId, showDeleted));
  const detailRef = useRef<SpaceDetail | null>(detail);
  detailRef.current = detail;
  const [loading, setLoading] = useState(() => detail === null);
  const [navigating, setNavigating] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const workspaceFetchSeqRef = useRef(0);
  const targetDocIdRef = useRef<string | null | undefined>(docId);
  targetDocIdRef.current = docId;

  // Keeps the displayed space's route props steady while a cross-space swap is
  // in flight so DocumentViewer never mounts a competing second loading state.
  const displayedRouteRef = useRef({
    spaceId,
    folderId,
    docId,
    versionId,
    mode,
    chunk,
    page,
    panel,
    showDeleted,
    projectTitle,
  });
  const isSwitchingSpace = detail !== null && detail.space.id !== spaceId;
  if (!isSwitchingSpace && detail !== null) {
    displayedRouteRef.current = {
      spaceId,
      folderId,
      docId,
      versionId,
      mode,
      chunk,
      page,
      panel,
      showDeleted,
      projectTitle,
    };
  }
  const activeRoute = isSwitchingSpace
    ? displayedRouteRef.current
    : { spaceId, folderId, docId, versionId, mode, chunk, page, panel, showDeleted, projectTitle };

  const [sidebarCollapsed, setSidebarCollapsed] = useState(false);
  const [expandedFolders, setExpandedFolders] = useState<Record<string, boolean>>({});
  const [filterText, setFilterText] = useState("");
  const debouncedFilter = useDebounced(filterText.trim(), 300);
  const [inSpaceHits, setInSpaceHits] = useState<SpaceSearchHit[] | null>(null);
  const [inSpaceSearching, setInSpaceSearching] = useState(false);

  // Dialog & action states
  const [shareOpen, setShareOpen] = useState(false);
  const [editSpaceOpen, setEditSpaceOpen] = useState(false);
  const [deleteSpaceOpen, setDeleteSpaceOpen] = useState(false);
  const [deletingSpace, setDeletingSpace] = useState(false);
  const [permanentDeleteSpaceOpen, setPermanentDeleteSpaceOpen] = useState(false);
  const [permanentDeletingSpace, setPermanentDeletingSpace] = useState(false);
  const [restoringSpace, setRestoringSpace] = useState(false);
  const [permanentDeleteDocTarget, setPermanentDeleteDocTarget] = useState<SpaceDocument | null>(null);
  const [permanentDeletingDoc, setPermanentDeletingDoc] = useState(false);
  const [creatingPage, setCreatingPage] = useState(false);
  const [newFolderParentId, setNewFolderParentId] = useState<string | null | undefined>(undefined);
  const [renamingFolder, setRenamingFolder] = useState<SpaceFolder | null>(null);
  const [deletingFolder, setDeletingFolder] = useState<SpaceFolder | null>(null);
  const [deletingFolderBusy, setDeletingFolderBusy] = useState(false);
  const [overviewMoveTarget, setOverviewMoveTarget] = useState<MoveTarget | null>(null);
  const [overviewContext, setOverviewContext] = useState<
    | { kind: "folder"; folder: SpaceFolder; point: ContextMenuPoint }
    | { kind: "document"; doc: SpaceDocument; point: ContextMenuPoint }
    | null
  >(null);

  // Upload & Drag-and-Drop states
  const [isDraggingFiles, setIsDraggingFiles] = useState(false);
  const dragDepthRef = useRef(0);
  const uploadTargetFolderRef = useRef<string | null>(null);
  const [uploadProgress, setUploadProgress] = useState<{ done: number; total: number; current: string } | null>(null);

  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const folderInputRef = useRef<HTMLInputElement | null>(null);
  const replaceDocInputRef = useRef<HTMLInputElement | null>(null);
  const replaceTargetDocRef = useRef<SpaceDocument | null>(null);

  useEffect(() => {
    const el = folderInputRef.current;
    if (el) {
      el.setAttribute("webkitdirectory", "");
      el.setAttribute("directory", "");
    }
  }, []);

  const fetchWorkspace = useCallback(
    async (opts?: { silent?: boolean; resetSearchOnCommit?: boolean; prefetchDocId?: string | null }) => {
      const seq = ++workspaceFetchSeqRef.current;
      const epoch = getSpacesCacheEpoch();
      const prefetchDocId = opts?.prefetchDocId ?? null;
      const prefetchPendingFlush = prefetchDocId ? getInFlightDraftFlush(spaceId, prefetchDocId) : null;
      const shouldPrefetchDoc =
        Boolean(prefetchDocId) &&
        (prefetchPendingFlush !== null || !getCachedDocumentDetail(spaceId, prefetchDocId!, showDeleted));
      const docPrefetch = shouldPrefetchDoc
        ? (async () => {
            if (prefetchPendingFlush) {
              await prefetchPendingFlush;
              if (seq !== workspaceFetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
            }
            const docRes = showDeleted
              ? await getSpaceDocument(spaceId, prefetchDocId!, { includeDeleted: true })
              : await getSpaceDocument(spaceId, prefetchDocId!);
            if (seq !== workspaceFetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
            setCachedDocumentDetail(spaceId, prefetchDocId!, showDeleted, docRes, epoch);
          })().catch(() => {
            // Non-fatal: DocumentViewer handles unavailable document states cleanly.
          })
        : null;
      try {
        const res = showDeleted ? await getSpace(spaceId, { includeDeleted: true }) : await getSpace(spaceId);
        if (docPrefetch) await docPrefetch;
        if (seq !== workspaceFetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
        setCachedSpaceWorkspace(spaceId, showDeleted, res, epoch);
        notifySpaceWorkspaceChanged(spaceId);
        if (opts?.resetSearchOnCommit) {
          setFilterText("");
          setInSpaceHits(null);
        }
        setDetail(res);
        setError(null);
      } catch (err: unknown) {
        if (seq !== workspaceFetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
        const isNotFoundOrForbidden = err instanceof ApiError && (err.status === 404 || err.status === 403);
        if (opts?.silent && !isNotFoundOrForbidden) {
          return;
        }
        if (isNotFoundOrForbidden) {
          invalidateCachedSpaceWorkspace(spaceId);
        }
        setDetail(null);
        setError(
          err instanceof Error ? err.message : isProject ? "Could not load workspace." : "Could not load space.",
        );
      } finally {
        if (seq === workspaceFetchSeqRef.current) {
          setLoading(false);
          setNavigating(false);
        }
      }
    },
    [spaceId, isProject, showDeleted],
  );

  // Close transient dialogs/overlays when navigating to another space.
  useEffect(() => {
    setShareOpen(false);
    setEditSpaceOpen(false);
    setDeleteSpaceOpen(false);
    setPermanentDeleteSpaceOpen(false);
    setPermanentDeleteDocTarget(null);
    setNewFolderParentId(undefined);
    setRenamingFolder(null);
    setDeletingFolder(null);
    setOverviewMoveTarget(null);
    setOverviewContext(null);
    dragDepthRef.current = 0;
    setIsDraggingFiles(false);
  }, [spaceId]);

  // Switch spaces using the thread-switching transition pattern:
  //   - Cache hit: swap immediately (zero skeleton/progress bar) + silent reconcile.
  //   - Warm switch (another space already on screen): keep previous space visible
  //     with one top progress band until target space (and target doc if any) lands.
  //   - Cold load (nothing displayed yet): render SpaceWorkspaceSkeleton.
  useEffect(() => {
    const cached = getCachedSpaceWorkspace(spaceId, showDeleted);
    const switchingSpace = detailRef.current !== null && detailRef.current.space.id !== spaceId;
    if (cached) {
      if (switchingSpace) {
        setFilterText("");
        setInSpaceHits(null);
      }
      setDetail(cached);
      setError(null);
      setLoading(false);
      setNavigating(false);
      if (!isCachedSpaceWorkspaceFresh(spaceId, showDeleted)) {
        void fetchWorkspace({ silent: true });
      }
    } else if (detailRef.current !== null) {
      setError(null);
      setLoading(false);
      setNavigating(true);
      void fetchWorkspace({
        resetSearchOnCommit: switchingSpace,
        prefetchDocId: targetDocIdRef.current ?? null,
      });
    } else {
      setError(null);
      setLoading(true);
      setNavigating(false);
      void fetchWorkspace({
        resetSearchOnCommit: false,
        prefetchDocId: targetDocIdRef.current ?? null,
      });
    }
    return () => {
      workspaceFetchSeqRef.current += 1;
    };
  }, [spaceId, showDeleted, fetchWorkspace]);

  // Apply authoritative WebSocket space_event frames directly without HTTP refetches.
  useEffect(() => {
    return subscribeSpaceEvents((event) => {
      const currentDisplayedSpaceId = detailRef.current?.space.id ?? spaceId;
      if (event.space_id !== currentDisplayedSpaceId) return;

      if (event.kind === "space_deleted") {
        if (activeRoute.showDeleted && event.space?.deleted_at) {
          setDetail((prev) => (prev ? mergeSpaceEventWorkspace(prev, event, { showDeleted: true }) : prev));
          return;
        }
        invalidateCachedSpaceWorkspace(currentDisplayedSpaceId);
        if (currentDisplayedSpaceId !== spaceId) return;
        setDetail(null);
        setError(isProject ? "This workspace was deleted." : "This space was deleted.");
        if (!isProject) {
          if (onBack) onBack();
          else onNavigate({ spaceId: null, folderId: null, docId: null }, { replace: true });
        }
        return;
      }

      setDetail((prev) =>
        prev ? mergeSpaceEventWorkspace(prev, event, { showDeleted: activeRoute.showDeleted }) : prev,
      );

      if (currentDisplayedSpaceId === spaceId) {
        const redirect = resolveSpaceEventNavigation(event, { docId, folderId }, { showDeleted });
        if (redirect) {
          onNavigate({ spaceId, folderId: redirect.folderId, docId: redirect.docId }, { replace: true });
        }
      }
    });
  }, [spaceId, isProject, docId, folderId, showDeleted, activeRoute.showDeleted, onBack, onNavigate]);

  // Keep synchronized when ActiveSpaceSidebarPanel (in ThreadSidebar) mutates the same space.
  useEffect(() => {
    return subscribeSpaceWorkspaceChanged((changedSpaceId) => {
      if (changedSpaceId !== spaceId) return;
      const latest = getCachedSpaceWorkspace(spaceId, showDeleted);
      if (latest) {
        setDetail(latest);
      }
    });
  }, [spaceId, showDeleted]);

  const workspaceFrozen = navigating || isSwitchingSpace;
  const folders = detail?.folders ?? [];
  const documents = detail?.documents ?? [];
  const space = detail?.space ?? null;
  const searchSpaceId = space?.id ?? spaceId;
  const isSpaceTrashed = Boolean(space?.deleted_at);
  const canEditActive = Boolean(space?.can_edit && !isSpaceTrashed && !workspaceFrozen);
  const canPermanentlyDeleteSpace = Boolean(space && !workspaceFrozen && (isAdmin || space.can_permanently_delete));

  // In-space RAG search when sidebar filter has >= 2 characters.
  useEffect(() => {
    if (debouncedFilter.length < 2) {
      setInSpaceHits(null);
      setInSpaceSearching(false);
      return;
    }
    let dead = false;
    setInSpaceSearching(true);
    searchSpaces({ query: debouncedFilter, space_ids: [searchSpaceId], limit: 8 })
      .then((res) => {
        if (!dead) setInSpaceHits(res.hits);
      })
      .catch(() => {
        if (!dead) setInSpaceHits(null);
      })
      .finally(() => {
        if (!dead) setInSpaceSearching(false);
      });
    return () => {
      dead = true;
    };
  }, [debouncedFilter, searchSpaceId]);

  const activeDocuments = useMemo(() => documents.filter((d) => !d.deleted_at), [documents]);

  const folderById = useMemo(() => {
    const map = new Map<string, SpaceFolder>();
    for (const f of folders) map.set(f.id, f);
    return map;
  }, [folders]);

  const activeDoc = useMemo(
    () => (activeRoute.docId ? (documents.find((d) => d.id === activeRoute.docId) ?? null) : null),
    [documents, activeRoute.docId],
  );

  const activeFolderId = activeRoute.folderId ?? activeDoc?.folder_id ?? null;

  const buildFolderPath = useCallback(
    (targetFolderId: string | null): { id: string; name: string }[] => {
      const chain: { id: string; name: string }[] = [];
      let cursor = targetFolderId;
      const seen = new Set<string>();
      while (cursor && !seen.has(cursor)) {
        seen.add(cursor);
        const f = folderById.get(cursor);
        if (!f) break;
        chain.unshift({ id: f.id, name: f.name });
        cursor = f.parent_id;
      }
      return chain;
    },
    [folderById],
  );

  // Auto-expand ancestor folders of the active document or folder.
  useEffect(() => {
    if (!activeFolderId) return;
    const chain = buildFolderPath(activeFolderId);
    if (chain.length === 0) return;
    setExpandedFolders((prev) => {
      let changed = false;
      const next = { ...prev };
      for (const f of chain) {
        if (!next[f.id]) {
          next[f.id] = true;
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  }, [activeFolderId, buildFolderPath]);

  const needle = filterText.trim().toLowerCase();

  const matchingFolderIds = useMemo(() => {
    if (!needle) return null;
    const set = new Set<string>();
    const markAncestors = (fid: string | null) => {
      let cur = fid;
      while (cur && !set.has(cur)) {
        set.add(cur);
        cur = folderById.get(cur)?.parent_id ?? null;
      }
    };
    for (const f of folders) {
      if (f.name.toLowerCase().includes(needle)) markAncestors(f.id);
    }
    for (const d of activeDocuments) {
      if (`${d.title} ${d.filename}`.toLowerCase().includes(needle)) markAncestors(d.folder_id);
    }
    return set;
  }, [needle, folders, activeDocuments, folderById]);

  const childrenFolders = useCallback(
    (parentId: string | null) =>
      folders
        .filter((f) => (f.parent_id ?? null) === parentId)
        .filter((f) => !matchingFolderIds || matchingFolderIds.has(f.id))
        .sort((a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0) || a.name.localeCompare(b.name)),
    [folders, matchingFolderIds],
  );

  const childrenDocs = useCallback(
    (targetFolderId: string | null) =>
      activeDocuments
        .filter((d) => (d.folder_id ?? null) === targetFolderId)
        .filter((d) => !needle || `${d.title} ${d.filename}`.toLowerCase().includes(needle))
        .sort((a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0) || a.title.localeCompare(b.title)),
    [activeDocuments, needle],
  );

  const spaceWikiDocs = useMemo(
    () => activeDocuments.map((d) => ({ id: d.id, title: d.title, filename: d.filename, is_markdown: d.is_markdown })),
    [activeDocuments],
  );

  // Upload batch helper
  const uploadItems = async (items: DroppedFileItem[], targetFolderId: string | null) => {
    if (!canEditActive || workspaceFrozen || items.length === 0) return;
    setUploadProgress({ done: 0, total: items.length, current: items[0].file.name });
    let succeeded = 0;
    let lastDocId: string | null = null;

    for (let i = 0; i < items.length; i++) {
      const item = items[i];
      setUploadProgress({ done: i, total: items.length, current: item.file.name });
      try {
        const uploaded = await uploadSpaceDocument(spaceId, item.file, {
          folderId: targetFolderId,
          relativePath: item.relativePath,
        });
        succeeded++;
        lastDocId = uploaded.id;
      } catch (err: unknown) {
        toast.error(`Failed to upload ${item.file.name}`, {
          description: err instanceof Error ? err.message : String(err),
        });
      }
    }

    setUploadProgress(null);
    await fetchWorkspace();
    if (succeeded > 0) {
      toast.success(`Uploaded ${count(succeeded, "file")}`);
      if (items.length === 1 && lastDocId) {
        onNavigate({ spaceId, docId: lastDocId, folderId: null });
      }
    }
  };

  // External OS file/folder drag-and-drop (strictly ignores internal tree doc drag!)
  const handleDragEnter = (e: DragEvent<HTMLDivElement>) => {
    if (!canEditActive || !isExternalFileDrag(e)) return;
    e.preventDefault();
    dragDepthRef.current++;
    setIsDraggingFiles(true);
  };

  const handleDragOver = (e: DragEvent<HTMLDivElement>) => {
    if (!canEditActive || !isExternalFileDrag(e)) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = "copy";
  };

  const handleDragLeave = (e: DragEvent<HTMLDivElement>) => {
    if (!canEditActive || !isExternalFileDrag(e)) return;
    e.preventDefault();
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
    if (dragDepthRef.current === 0) setIsDraggingFiles(false);
  };

  const handleDrop = async (e: DragEvent<HTMLDivElement>) => {
    if (!canEditActive || !isExternalFileDrag(e)) return;
    e.preventDefault();
    dragDepthRef.current = 0;
    setIsDraggingFiles(false);
    const items = await extractDroppedFiles(e.dataTransfer);
    if (items.length > 0) {
      await uploadItems(items, activeFolderId);
    }
  };

  // Notion-style instant Markdown page creation (no blocking modal!)
  const handleCreateInstantPage = async (targetFolderId: string | null) => {
    if (!canEditActive || workspaceFrozen || creatingPage) return;
    setCreatingPage(true);
    try {
      const created = await createSpaceMarkdown(spaceId, {
        title: "Untitled",
        folder_id: targetFolderId,
        content: "",
      });
      if (targetFolderId) {
        setExpandedFolders((prev) => ({ ...prev, [targetFolderId]: true }));
      }
      await fetchWorkspace();
      onNavigate({ spaceId, docId: created.id, folderId: null, mode: "edit" });
    } catch (err: unknown) {
      toast.error("Could not create page", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setCreatingPage(false);
    }
  };

  const handleMoveDocument = async (targetDocId: string, targetFolderId: string | null) => {
    if (workspaceFrozen) return;
    try {
      await updateSpaceDocument(spaceId, targetDocId, {
        folder_id: targetFolderId,
        move_to_root: targetFolderId === null,
      });
      await fetchWorkspace();
      const rootLabel = (isProject && projectTitle?.trim()) || space?.name;
      const folderName = targetFolderId ? folderById.get(targetFolderId)?.name : rootLabel;
      toast.success(folderName ? `Moved to ${folderName}` : "Document moved");
    } catch (err: unknown) {
      toast.error("Could not move document", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleReorderTreeItem = async (payload: {
    kind: "folder" | "document";
    id: string;
    targetParentId: string | null;
    orderedIds: string[];
  }) => {
    if (workspaceFrozen) return;
    const orderMap = new Map<string, number>();
    payload.orderedIds.forEach((id, idx) => {
      orderMap.set(id, (idx + 1) * 10);
    });

    // Optimistic local state update so drag-and-drop feels instantaneous.
    setDetail((prev) => {
      if (!prev) return prev;
      const next =
        payload.kind === "folder"
          ? {
              ...prev,
              folders: prev.folders.map((f) => {
                const nextParent = f.id === payload.id ? payload.targetParentId : f.parent_id;
                const nextOrder = orderMap.get(f.id);
                if (nextParent === f.parent_id && nextOrder === undefined) return f;
                return { ...f, parent_id: nextParent, sort_order: nextOrder ?? f.sort_order };
              }),
            }
          : {
              ...prev,
              documents: prev.documents.map((d) => {
                const nextFolder = d.id === payload.id ? payload.targetParentId : d.folder_id;
                const nextOrder = orderMap.get(d.id);
                if (nextFolder === d.folder_id && nextOrder === undefined) return d;
                return { ...d, folder_id: nextFolder, sort_order: nextOrder ?? d.sort_order };
              }),
            };
      setCachedSpaceWorkspace(prev.space.id, showDeleted, next);
      notifySpaceWorkspaceChanged(prev.space.id);
      return next;
    });

    try {
      await reorderSpaceTreeItem(spaceId, {
        kind: payload.kind,
        id: payload.id,
        target_parent_id: payload.targetParentId,
        ordered_ids: payload.orderedIds,
      });
      await fetchWorkspace();
    } catch (err: unknown) {
      await fetchWorkspace();
      toast.error("Could not reorder item", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleRestoreDocument = async (doc: SpaceDocument) => {
    if (workspaceFrozen) return;
    try {
      await restoreSpaceDocument(spaceId, doc.id);
      await fetchWorkspace();
      toast.success("Page restored", { description: doc.title });
    } catch (err: unknown) {
      toast.error("Could not restore page", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleDeleteDocument = async (doc: SpaceDocument) => {
    if (workspaceFrozen) return;
    try {
      await deleteSpaceDocument(spaceId, doc.id);
      if (docId === doc.id) {
        onNavigate(
          doc.folder_id ? { spaceId, folderId: doc.folder_id, docId: null } : { spaceId, folderId: null, docId: null },
          { replace: true },
        );
      }
      await fetchWorkspace();
      toast.success("Moved to trash", {
        description: doc.title,
        action: {
          label: "Undo",
          onClick: () => void handleRestoreDocument(doc),
        },
      });
    } catch (err: unknown) {
      toast.error("Could not move page to trash", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handlePermanentDeleteDocument = async () => {
    if (workspaceFrozen || !permanentDeleteDocTarget) return;
    const target = permanentDeleteDocTarget;
    setPermanentDeletingDoc(true);
    try {
      await deleteSpaceDocument(spaceId, target.id, { permanent: true });
      setPermanentDeleteDocTarget(null);
      if (docId === target.id) {
        onNavigate(
          target.folder_id
            ? { spaceId, folderId: target.folder_id, docId: null }
            : { spaceId, folderId: null, docId: null },
          { replace: true },
        );
      }
      await fetchWorkspace();
      toast.success("Permanently deleted", { description: target.title });
    } catch (err: unknown) {
      toast.error("Could not permanently delete page", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setPermanentDeletingDoc(false);
    }
  };

  const handleToggleShowDeleted = () => {
    if (workspaceFrozen) return;
    const nextShowDeleted = !showDeleted;
    if (!nextShowDeleted && isSpaceTrashed) {
      onNavigate({
        spaceId: null,
        folderId: null,
        docId: null,
        showDeleted: false,
      });
      return;
    }
    if (!nextShowDeleted && activeDoc?.deleted_at) {
      onNavigate({
        spaceId,
        folderId: activeDoc.folder_id ?? null,
        docId: null,
        showDeleted: false,
      });
      return;
    }
    onNavigate({
      spaceId,
      folderId: folderId ?? null,
      docId: docId ?? null,
      versionId: versionId ?? null,
      mode,
      chunk: chunk ?? null,
      page: page ?? null,
      panel: panel ?? null,
      showDeleted: nextShowDeleted,
    });
  };

  const handleSetAllFoldersExpanded = (expanded: boolean) => {
    if (!expanded) {
      setExpandedFolders({});
      return;
    }
    const next: Record<string, boolean> = {};
    for (const f of folders) {
      next[f.id] = true;
    }
    setExpandedFolders(next);
  };

  const triggerUploadFiles = (targetFolderId: string | null) => {
    if (workspaceFrozen) return;
    uploadTargetFolderRef.current = targetFolderId;
    fileInputRef.current?.click();
  };

  const triggerUploadFolder = (targetFolderId: string | null) => {
    if (workspaceFrozen) return;
    uploadTargetFolderRef.current = targetFolderId;
    folderInputRef.current?.click();
  };

  const triggerReplaceDocument = (doc: SpaceDocument) => {
    if (workspaceFrozen) return;
    replaceTargetDocRef.current = doc;
    replaceDocInputRef.current?.click();
  };

  const handleReplaceSidebarDocument = async (file: File) => {
    const target = replaceTargetDocRef.current;
    replaceTargetDocRef.current = null;
    if (workspaceFrozen || !target) return;
    try {
      await replaceSpaceDocument(spaceId, target.id, file);
      await fetchWorkspace();
      toast.success(`Replaced "${target.title}"`, { description: "Re-indexing in the background." });
    } catch (err: unknown) {
      toast.error("Could not replace file", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleUpdateSpace = async (values: { name: string; description: string }) => {
    if (workspaceFrozen) return;
    await updateSpace(spaceId, { name: values.name, description: values.description });
    await fetchWorkspace();
    toast.success("Space updated");
  };

  const handleDeleteSpace = async () => {
    if (workspaceFrozen) return;
    setDeletingSpace(true);
    try {
      await deleteSpace(spaceId);
      setDeleteSpaceOpen(false);
      toast.success("Moved to trash", { description: space?.name });
      if (onBack) {
        onBack();
      } else {
        onNavigate({ spaceId: null, folderId: null, docId: null }, { replace: true });
      }
    } catch (err: unknown) {
      toast.error("Could not move space to trash", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeletingSpace(false);
    }
  };

  const handleRestoreSpace = async () => {
    if (workspaceFrozen) return;
    setRestoringSpace(true);
    try {
      await restoreSpace(spaceId);
      await fetchWorkspace();
      toast.success("Space restored", { description: space?.name });
    } catch (err: unknown) {
      toast.error("Could not restore space", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setRestoringSpace(false);
    }
  };

  const handlePermanentDeleteSpace = async () => {
    if (workspaceFrozen) return;
    setPermanentDeletingSpace(true);
    try {
      await deleteSpace(spaceId, { permanent: true });
      setPermanentDeleteSpaceOpen(false);
      toast.success("Space permanently deleted", { description: space?.name });
      if (onBack) {
        onBack();
      } else {
        onNavigate({ spaceId: null, folderId: null, docId: null }, { replace: true });
      }
    } catch (err: unknown) {
      toast.error("Could not permanently delete space", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setPermanentDeletingSpace(false);
    }
  };

  const handleCreateFolder = async (name: string) => {
    if (workspaceFrozen) return;
    const folder = await createSpaceFolder(spaceId, {
      name,
      parent_id: newFolderParentId ?? null,
    });
    await fetchWorkspace();
    if (folder.parent_id) {
      setExpandedFolders((prev) => ({ ...prev, [folder.parent_id!]: true }));
    }
    onNavigate({ spaceId, folderId: folder.id, docId: null });
    toast.success("Folder created");
  };

  const handleRenameFolder = async (name: string) => {
    if (workspaceFrozen || !renamingFolder) return;
    await updateSpaceFolder(spaceId, renamingFolder.id, { name });
    await fetchWorkspace();
    toast.success("Folder renamed");
  };

  const handleDeleteFolder = async () => {
    if (workspaceFrozen || !deletingFolder || deletingFolderBusy) return;
    setDeletingFolderBusy(true);
    try {
      await deleteSpaceFolder(spaceId, deletingFolder.id);
      const wasActive = folderId === deletingFolder.id;
      setDeletingFolder(null);
      await fetchWorkspace();
      if (wasActive) onNavigate({ spaceId, folderId: null, docId: null }, { replace: true });
      toast.success("Folder deleted");
    } catch (err: unknown) {
      toast.error("Could not delete folder", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeletingFolderBusy(false);
    }
  };

  if (loading && !detail) {
    return <SpaceWorkspaceSkeleton surface={surface} hasOpenDoc={docId != null} />;
  }

  if (error || !detail || !space) {
    return (
      <div className="flex h-full min-h-0 flex-1 flex-col bg-background">
        {!isProject && (
          <header
            {...titleBarDragDeep}
            className={`flex shrink-0 items-center gap-1.5 border-b border-border/70 px-3 sm:px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
          >
            <MobileShellHeaderLeading />
            <span className="text-sm font-semibold text-foreground">Spaces</span>
          </header>
        )}
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-8 text-center">
          <Icon icon={AlertCircleIcon} className="size-6 text-destructive" />
          <p className="text-base font-semibold text-foreground">
            {isProject ? "Workspace unavailable" : "Space not found"}
          </p>
          <p className="max-w-sm text-sm text-muted-foreground">
            {error ??
              (isProject
                ? "This workspace could not be loaded or you may no longer have access."
                : "This space may have been deleted or you may no longer have access.")}
          </p>
          {onBack && (
            <Button type="button" variant="outline" size="sm" onClick={onBack}>
              <Icon icon={ArrowLeft02Icon} className="size-4" />
              {isProject ? "Back" : "All spaces"}
            </Button>
          )}
        </div>
      </div>
    );
  }

  const displayedSpaceId = space.id;
  const displayedSpace = workspaceFrozen
    ? {
        ...space,
        can_edit: false,
        can_delete: false,
        can_manage: false,
        can_permanently_delete: false,
      }
    : space;
  const displayedDocId = activeRoute.docId ?? null;
  const displayedFolderId = activeRoute.folderId ?? null;
  const effectiveTitle = (isProject && activeRoute.projectTitle?.trim()) || space.name;
  const hasOpenDoc = displayedDocId != null;
  const currentFolder = displayedFolderId ? (folderById.get(displayedFolderId) ?? null) : null;
  const overviewFolders = childrenFolders(displayedFolderId);
  const overviewDocs = childrenDocs(displayedFolderId);
  const overviewBreadcrumbs = buildFolderPath(displayedFolderId);
  const readmeDoc = overviewDocs.find((d) => isReadmeDocument(d)) ?? null;
  const accessLabel = resolveAccessSummary(space);

  const trashedSpaceBanner = isSpaceTrashed ? (
    <div
      role="status"
      className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-destructive/25 bg-destructive/5 px-4 py-2 text-sm text-foreground"
    >
      <div className="flex min-w-0 items-center gap-2">
        <Icon icon={Delete02Icon} className="size-4 shrink-0 text-destructive" aria-hidden="true" />
        <span className="min-w-0">
          This space is in trash
          {space.deleted_at ? ` · Deleted ${relativeTime(space.deleted_at)}` : ""}
          {space.deleted_by_name ? ` by ${space.deleted_by_name}` : ""}
        </span>
      </div>
      <div className="flex shrink-0 items-center gap-2">
        {space.can_manage && !workspaceFrozen && (
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={restoringSpace}
            onClick={() => void handleRestoreSpace()}
            className="h-7 gap-1.5 px-2.5 text-sm"
          >
            {restoringSpace ? <Spinner className="size-3.5" /> : <Icon icon={RotateCcwIcon} className="size-3.5" />}
            Restore space
          </Button>
        )}
        {canPermanentlyDeleteSpace && (
          <Button
            type="button"
            variant="destructive"
            size="sm"
            disabled={permanentDeletingSpace}
            onClick={() => setPermanentDeleteSpaceOpen(true)}
            className="h-7 gap-1.5 px-2.5 text-sm"
          >
            <Icon icon={Delete02Icon} className="size-3.5" />
            Delete permanently
          </Button>
        )}
      </div>
    </div>
  ) : null;

  return (
    <div
      className="relative flex h-full min-h-0 flex-1 flex-col overflow-hidden bg-background"
      onDragEnter={handleDragEnter}
      onDragOver={handleDragOver}
      onDragLeave={handleDragLeave}
      onDropCapture={() => {
        dragDepthRef.current = 0;
        setIsDraggingFiles(false);
      }}
      onDrop={(e) => void handleDrop(e)}
    >
      {navigating && <NavigationProgress label={isProject ? "Loading workspace" : "Loading space"} />}

      <div className="relative flex min-h-0 flex-1 overflow-hidden">
        {/* Hidden file & folder upload inputs */}
        <input
          ref={fileInputRef}
          type="file"
          multiple
          className="hidden"
          onChange={(e) => {
            const files = Array.from(e.target.files ?? []).map((file) => ({ file }));
            e.target.value = "";
            if (files.length > 0) void uploadItems(files, uploadTargetFolderRef.current ?? activeFolderId);
          }}
        />
        <input
          ref={folderInputRef}
          type="file"
          multiple
          className="hidden"
          onChange={(e) => {
            const files = Array.from(e.target.files ?? []).map((file) => ({
              file,
              relativePath: (file as File & { webkitRelativePath?: string }).webkitRelativePath || undefined,
            }));
            e.target.value = "";
            if (files.length > 0) void uploadItems(files, uploadTargetFolderRef.current ?? activeFolderId);
          }}
        />

        <input
          ref={replaceDocInputRef}
          type="file"
          className="hidden"
          onChange={(e) => {
            const f = e.target.files?.[0];
            e.target.value = "";
            if (f) void handleReplaceSidebarDocument(f);
          }}
        />

        {/* Full-workspace External File Drag & Drop Overlay */}
        {isDraggingFiles && canEditActive && (
          <div className="pointer-events-none absolute inset-0 z-40 flex items-center justify-center bg-background/85 p-6 backdrop-blur-xs">
            <div className="flex max-w-md flex-col items-center gap-3 rounded-2xl border-2 border-dashed border-primary bg-card px-10 py-8 text-center shadow-md">
              <div className="flex size-12 items-center justify-center rounded-full bg-primary/10 text-primary">
                <Icon icon={Upload01Icon} className="size-6" />
              </div>
              <div className="text-base font-semibold text-foreground">Drop files or folders to upload</div>
              <p className="text-sm text-muted-foreground">
                {currentFolder
                  ? `Uploading into “${currentFolder.name}”. Folder structure will be preserved.`
                  : `Uploading into “${effectiveTitle}”. Folder structure will be preserved.`}
              </p>
            </div>
          </div>
        )}

        {/* Project-embedded tree sidebar only; standalone Spaces mount their tree inside ThreadSidebar */}
        {isProject && (
          <SpaceSidebar
            space={displayedSpace}
            displayTitle={effectiveTitle}
            surface={surface}
            folders={folders}
            documents={documents}
            selectedFolderId={displayedFolderId}
            selectedDocId={displayedDocId}
            hasOpenDoc={hasOpenDoc}
            collapsed={sidebarCollapsed}
            onToggleCollapsed={() => setSidebarCollapsed((c) => !c)}
            expandedFolders={expandedFolders}
            onToggleFolderExpanded={(fid) => setExpandedFolders((prev) => ({ ...prev, [fid]: !prev[fid] }))}
            onEnsureFolderExpanded={(fid) =>
              setExpandedFolders((prev) => (prev[fid] ? prev : { ...prev, [fid]: true }))
            }
            onSetAllFoldersExpanded={handleSetAllFoldersExpanded}
            filterText={filterText}
            onFilterTextChange={setFilterText}
            debouncedFilter={debouncedFilter}
            inSpaceHits={inSpaceHits}
            inSpaceSearching={inSpaceSearching}
            childrenFolders={childrenFolders}
            childrenDocs={childrenDocs}
            uploadProgress={uploadProgress}
            creatingPage={creatingPage}
            onBack={onBack}
            onNavigate={onNavigate}
            onOpenShare={undefined}
            onOpenEditSpace={undefined}
            onOpenDeleteSpace={undefined}
            onCreateInstantPage={(fid) => void handleCreateInstantPage(fid)}
            onTriggerUploadFiles={triggerUploadFiles}
            onTriggerUploadFolder={triggerUploadFolder}
            onOpenNewFolder={(pid) => {
              if (!workspaceFrozen) setNewFolderParentId(pid);
            }}
            onRenameFolder={(f) => {
              if (!workspaceFrozen) setRenamingFolder(f);
            }}
            onDeleteFolder={(f) => {
              if (!workspaceFrozen) setDeletingFolder(f);
            }}
            onMoveDocument={(targetDocId, targetFolderId) => void handleMoveDocument(targetDocId, targetFolderId)}
            onReorderItem={(payload) => void handleReorderTreeItem(payload)}
            onDeleteDocument={(doc) => void handleDeleteDocument(doc)}
            onReplaceDocument={triggerReplaceDocument}
            showDeleted={activeRoute.showDeleted}
            onToggleShowDeleted={!workspaceFrozen ? handleToggleShowDeleted : undefined}
            isAdmin={isAdmin && !workspaceFrozen}
            onRestoreDocument={(doc) => void handleRestoreDocument(doc)}
            onPermanentDeleteDocument={(doc) => {
              if (!workspaceFrozen) setPermanentDeleteDocTarget(doc);
            }}
            onRestoreSpace={undefined}
            onPermanentDeleteSpace={undefined}
          />
        )}

        {/* Main Canvas */}
        <main
          className={
            !isProject || hasOpenDoc
              ? "flex min-h-0 min-w-0 flex-1 flex-col bg-background"
              : "hidden min-h-0 min-w-0 flex-col bg-background md:flex md:flex-1"
          }
        >
          {displayedDocId ? (
            <DocumentViewer
              spaceId={displayedSpaceId}
              spaceName={effectiveTitle}
              surface={surface}
              accessSummary={accessLabel}
              docId={displayedDocId}
              folderPath={buildFolderPath(activeDoc?.folder_id ?? null)}
              spaceDocs={spaceWikiDocs}
              versionId={activeRoute.versionId}
              mode={activeRoute.mode}
              chunk={activeRoute.chunk}
              page={activeRoute.page}
              panel={activeRoute.panel}
              showDeleted={activeRoute.showDeleted}
              isAdmin={isAdmin}
              spaceDeleted={isSpaceTrashed}
              sidebarCollapsed={isProject ? sidebarCollapsed : false}
              onToggleSidebar={isProject ? () => setSidebarCollapsed((c) => !c) : undefined}
              onOpenShare={!isProject && !workspaceFrozen ? () => setShareOpen(true) : undefined}
              onBack={() => onNavigate({ spaceId: displayedSpaceId, folderId: displayedFolderId, docId: null })}
              onNavigate={onNavigate}
              onDeleted={() => void fetchWorkspace()}
              onRestored={() => void fetchWorkspace()}
              onUpdated={() => void fetchWorkspace()}
              headerActions={headerActions}
              spaceBanner={trashedSpaceBanner}
            />
          ) : (
            <div className="flex min-h-0 flex-1 flex-col">
              {/* Minimal Space / Folder Top Bar matching ThreadHeader: breadcrumbs + title + single chevron dropdown */}
              <header
                {...titleBarDragDeep}
                className={`flex shrink-0 items-center gap-1.5 border-b border-border/70 px-3 sm:px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
              >
                {!isProject && <MobileShellHeaderLeading />}
                {isProject && sidebarCollapsed && (
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    onClick={() => setSidebarCollapsed(false)}
                    title="Show workspace tree"
                    aria-label="Show workspace tree"
                    className="size-7 shrink-0 text-muted-foreground hover:text-foreground"
                  >
                    <Icon icon={ArrowRightDoubleIcon} className="size-4" />
                  </Button>
                )}
                <nav
                  aria-label="Breadcrumb"
                  className="flex min-w-0 items-center gap-1.5 text-sm text-muted-foreground"
                >
                  {overviewBreadcrumbs.length === 0 ? (
                    <span className="flex min-w-0 font-bold text-foreground">
                      <FadeText fadeWidth={14}>{effectiveTitle}</FadeText>
                    </span>
                  ) : (
                    <>
                      <button
                        type="button"
                        onClick={() => onNavigate({ spaceId: displayedSpaceId, folderId: null, docId: null })}
                        className="min-w-0 max-w-36 rounded-sm text-muted-foreground transition-colors hover:text-foreground hover:underline"
                      >
                        <FadeText fadeWidth={14}>{effectiveTitle}</FadeText>
                      </button>
                      {overviewBreadcrumbs.map((b, idx) => (
                        <span key={b.id} className="inline-flex min-w-0 items-center gap-1.5">
                          <span aria-hidden="true" className="shrink-0 text-muted-foreground">
                            /
                          </span>
                          {idx === overviewBreadcrumbs.length - 1 ? (
                            <span className="flex min-w-0 font-bold text-foreground">
                              <FadeText fadeWidth={14}>{b.name}</FadeText>
                            </span>
                          ) : (
                            <button
                              type="button"
                              onClick={() => onNavigate({ spaceId: displayedSpaceId, folderId: b.id, docId: null })}
                              className="min-w-0 max-w-32 rounded-sm text-muted-foreground transition-colors hover:text-foreground hover:underline"
                            >
                              <FadeText fadeWidth={14}>{b.name}</FadeText>
                            </button>
                          )}
                        </span>
                      ))}
                    </>
                  )}
                </nav>
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      className="-ml-1 size-8 shrink-0 text-muted-foreground pointer-coarse:size-10"
                      aria-label={currentFolder ? "Folder actions" : isProject ? "Workspace actions" : "Space actions"}
                    >
                      <Icon icon={ArrowDown01Icon} className="size-4" />
                    </Button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-64">
                    <div className="space-y-1 px-2 py-1.5 text-sm text-muted-foreground">
                      {!currentFolder && !isProject && space.description && (
                        <p className="line-clamp-2 text-foreground/90">{space.description}</p>
                      )}
                      <FadeText as="p">
                        {count(overviewFolders.length, "folder")} · {count(overviewDocs.length, "item")}
                        {!currentFolder ? ` · ${formatBytes(space.total_size_bytes)}` : ""}
                      </FadeText>
                      {!isProject && <FadeText as="p">{accessLabel}</FadeText>}
                    </div>
                    <DropdownMenuSeparator />
                    {!isProject && !isSpaceTrashed && !workspaceFrozen && (
                      <DropdownMenuItem onSelect={() => setShareOpen(true)} className="text-sm">
                        <Icon icon={Share08Icon} className="size-4" />
                        Share &amp; settings
                      </DropdownMenuItem>
                    )}
                    {!currentFolder && !isProject && canEditActive && (
                      <DropdownMenuItem onSelect={() => setEditSpaceOpen(true)} className="text-sm">
                        <Icon icon={PencilEdit01Icon} className="size-4" />
                        Rename &amp; description
                      </DropdownMenuItem>
                    )}
                    {currentFolder && canEditActive && (
                      <DropdownMenuItem onSelect={() => setRenamingFolder(currentFolder)} className="text-sm">
                        <Icon icon={PencilEdit01Icon} className="size-4" />
                        Rename folder
                      </DropdownMenuItem>
                    )}
                    {canEditActive && (
                      <>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          disabled={creatingPage}
                          onSelect={() => void handleCreateInstantPage(folderId ?? null)}
                          className="text-sm"
                        >
                          <Icon icon={FileAddIcon} className="size-4" />
                          New page
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => triggerUploadFiles(folderId ?? null)} className="text-sm">
                          <Icon icon={Upload01Icon} className="size-4" />
                          Upload files
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => triggerUploadFolder(folderId ?? null)} className="text-sm">
                          <Icon icon={FolderLibraryIcon} className="size-4" />
                          Upload folder
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => setNewFolderParentId(folderId ?? null)} className="text-sm">
                          <Icon icon={FolderAddIcon} className="size-4" />
                          {currentFolder ? "New subfolder" : "New folder"}
                        </DropdownMenuItem>
                      </>
                    )}
                    {currentFolder && canEditActive && (
                      <>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          onSelect={() => setDeletingFolder(currentFolder)}
                          className="text-sm text-destructive focus:text-destructive"
                        >
                          <Icon icon={Delete02Icon} className="size-4" />
                          Delete folder
                        </DropdownMenuItem>
                      </>
                    )}
                    {!currentFolder && !isProject && isSpaceTrashed && !workspaceFrozen && space.can_manage && (
                      <>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem onSelect={() => void handleRestoreSpace()} className="text-sm">
                          <Icon icon={RotateCcwIcon} className="size-4" />
                          Restore space
                        </DropdownMenuItem>
                      </>
                    )}
                    {!currentFolder &&
                      !isProject &&
                      isSpaceTrashed &&
                      !workspaceFrozen &&
                      (isAdmin || Boolean(space.can_permanently_delete)) && (
                        <>
                          {!space.can_manage && <DropdownMenuSeparator />}
                          <DropdownMenuItem
                            onSelect={() => setPermanentDeleteSpaceOpen(true)}
                            className="text-sm text-destructive focus:text-destructive"
                          >
                            <Icon icon={Delete02Icon} className="size-4" />
                            Delete permanently
                          </DropdownMenuItem>
                        </>
                      )}
                    {!currentFolder && !isProject && !isSpaceTrashed && !workspaceFrozen && space.can_delete && (
                      <>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          onSelect={() => setDeleteSpaceOpen(true)}
                          className="text-sm text-destructive focus:text-destructive"
                        >
                          <Icon icon={Delete02Icon} className="size-4" />
                          Move to trash
                        </DropdownMenuItem>
                      </>
                    )}
                  </DropdownMenuContent>
                </DropdownMenu>
                {headerActions && <div className="ml-auto flex shrink-0 items-center gap-2">{headerActions}</div>}
              </header>

              {trashedSpaceBanner}

              {/* Folder Overview / Auto-Displayed README */}
              <div
                data-scrollable
                className="min-h-0 flex-1 overflow-y-auto overscroll-none px-6 py-8 sm:px-10 sm:py-10"
              >
                <div className="mx-auto max-w-[var(--work-column-width,56rem)] space-y-8">
                  {/* Calm Folder Title & Quick Actions */}
                  <div className="flex flex-wrap items-start justify-between gap-4">
                    <div className="min-w-0 space-y-1">
                      <FadeText as="h1" className="text-2xl font-semibold tracking-tight text-foreground">
                        {currentFolder ? currentFolder.name : effectiveTitle}
                      </FadeText>
                      {!currentFolder && !isProject && space.description && (
                        <p className="max-w-2xl text-sm text-muted-foreground">{space.description}</p>
                      )}
                      <p className="text-sm text-muted-foreground">
                        {count(overviewFolders.length, "folder")} · {count(overviewDocs.length, "item")}
                        {!currentFolder && ` · ${formatBytes(space.total_size_bytes)}`}
                      </p>
                    </div>

                    {canEditActive && (
                      <div className="flex shrink-0 flex-wrap items-center gap-2">
                        <Button
                          type="button"
                          size="sm"
                          disabled={creatingPage}
                          className="text-sm"
                          onClick={() => void handleCreateInstantPage(folderId ?? null)}
                        >
                          {creatingPage ? (
                            <Spinner className="size-3.5" />
                          ) : (
                            <Icon icon={FileAddIcon} className="size-3.5" />
                          )}
                          New page
                        </Button>
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="text-sm"
                          onClick={() => triggerUploadFiles(folderId ?? null)}
                        >
                          <Icon icon={Upload01Icon} className="size-3.5" />
                          Upload
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="text-sm text-muted-foreground hover:text-foreground"
                          onClick={() => setNewFolderParentId(folderId ?? null)}
                        >
                          <Icon icon={FolderAddIcon} className="size-3.5" />
                          New folder
                        </Button>
                      </div>
                    )}
                  </div>

                  {/* Auto-Displayed README.md / index.md */}
                  {readmeDoc && (
                    <FolderReadmeSection
                      spaceId={displayedSpaceId}
                      readmeDoc={readmeDoc}
                      canEdit={canEditActive}
                      includeDeleted={isSpaceTrashed}
                      onOpenDoc={(id) => onNavigate({ spaceId: displayedSpaceId, docId: id, folderId: null })}
                    />
                  )}

                  {/* Empty Folder / Drop-to-Upload Card */}
                  {overviewFolders.length === 0 && overviewDocs.length === 0 ? (
                    <div className="flex flex-col items-center justify-center rounded-2xl border border-dashed border-border bg-muted/15 px-6 py-16 text-center">
                      <div className="mb-3 flex size-11 items-center justify-center rounded-xl border border-border bg-background text-muted-foreground">
                        <Icon icon={Upload01Icon} className="size-5" />
                      </div>
                      <h2 className="text-base font-semibold text-foreground">
                        {currentFolder
                          ? "This folder is empty"
                          : isProject
                            ? "Start building your project workspace"
                            : "Start building your space"}
                      </h2>
                      <p className="mt-1 max-w-md text-sm text-muted-foreground">
                        Write rich Markdown pages or drop PDFs, Word documents, spreadsheets, slides, and images here.
                        Everything is automatically indexed for search.
                      </p>
                      {canEditActive && (
                        <div className="mt-5 flex flex-wrap items-center justify-center gap-2">
                          <Button
                            type="button"
                            size="sm"
                            disabled={creatingPage}
                            className="text-sm"
                            onClick={() => void handleCreateInstantPage(folderId ?? null)}
                          >
                            <Icon icon={FileAddIcon} className="size-3.5" />
                            New page
                          </Button>
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            className="text-sm"
                            onClick={() => triggerUploadFiles(folderId ?? null)}
                          >
                            <Icon icon={Upload01Icon} className="size-3.5" />
                            Upload files
                          </Button>
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            className="text-sm"
                            onClick={() => triggerUploadFolder(folderId ?? null)}
                          >
                            <Icon icon={FolderLibraryIcon} className="size-3.5" />
                            Upload folder
                          </Button>
                        </div>
                      )}
                    </div>
                  ) : (
                    <div className="space-y-6">
                      {/* Contained Subfolders */}
                      {overviewFolders.length > 0 && (
                        <section className="space-y-2.5">
                          <h2 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                            Folders
                          </h2>
                          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
                            {overviewFolders.map((folder) => (
                              <button
                                key={folder.id}
                                type="button"
                                onClick={() => {
                                  setExpandedFolders((prev) => ({ ...prev, [folder.id]: true }));
                                  onNavigate({ spaceId: displayedSpaceId, folderId: folder.id, docId: null });
                                }}
                                onContextMenu={(e) => {
                                  e.preventDefault();
                                  setOverviewContext({ kind: "folder", folder, point: { x: e.clientX, y: e.clientY } });
                                }}
                                className="flex items-center gap-2.5 rounded-xl border border-border bg-card px-3.5 py-2.5 text-left transition-colors hover:border-foreground/25 hover:bg-accent/40"
                              >
                                <Icon icon={Folder01Icon} className="size-4 shrink-0 text-muted-foreground" />
                                <FadeText className="flex-1 text-sm font-medium text-foreground">
                                  {folder.name}
                                </FadeText>
                              </button>
                            ))}
                          </div>
                        </section>
                      )}

                      {/* Contained Pages & Files */}
                      {overviewDocs.length > 0 && (
                        <section className="space-y-2.5">
                          <h2 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                            Pages &amp; files
                          </h2>
                          <div className="divide-y divide-border/80 overflow-hidden rounded-xl border border-border bg-card">
                            {overviewDocs.map((doc) => (
                              <button
                                key={doc.id}
                                type="button"
                                onClick={() => onNavigate({ spaceId: displayedSpaceId, docId: doc.id, folderId: null })}
                                onContextMenu={(e) => {
                                  e.preventDefault();
                                  setOverviewContext({ kind: "document", doc, point: { x: e.clientX, y: e.clientY } });
                                }}
                                className="flex w-full items-center justify-between gap-3 px-4 py-2.5 text-left transition-colors hover:bg-accent/40"
                              >
                                <div className="flex min-w-0 flex-1 items-center gap-3">
                                  <DocTypeIcon doc={doc} className="size-4" />
                                  <div className="min-w-0 flex-1">
                                    <div className="flex items-center gap-2">
                                      <FadeText className="text-sm font-medium text-foreground">{doc.title}</FadeText>
                                    </div>
                                    <div className="mt-0.5 flex flex-wrap items-center gap-1.5 text-sm text-muted-foreground">
                                      <span>v{doc.current_version_num}</span>
                                      <span aria-hidden="true">·</span>
                                      <span>{formatBytes(doc.size_bytes)}</span>
                                      <span aria-hidden="true">·</span>
                                      <span>{relativeTime(doc.updated_at)}</span>
                                    </div>
                                  </div>
                                </div>
                                <div className="flex shrink-0 items-center gap-2">
                                  <DocStatusDot status={doc.status} />
                                  <span className="hidden text-sm text-muted-foreground sm:inline">
                                    {doc.status === "ready"
                                      ? count(doc.chunk_count, "chunk")
                                      : doc.status === "failed"
                                        ? "Failed"
                                        : "Indexing…"}
                                  </span>
                                </div>
                              </button>
                            ))}
                          </div>
                        </section>
                      )}
                    </div>
                  )}
                </div>
              </div>
            </div>
          )}
        </main>

        {/* Folder Overview Right-Click Context Menu */}
        <PointerContextMenu
          point={overviewContext?.point ?? null}
          onClose={() => setOverviewContext(null)}
          className="w-48"
        >
          {overviewContext?.kind === "folder" ? (
            <>
              <DropdownMenuItem
                onSelect={() => {
                  setExpandedFolders((prev) => ({ ...prev, [overviewContext.folder.id]: true }));
                  onNavigate({ spaceId: displayedSpaceId, folderId: overviewContext.folder.id, docId: null });
                }}
                className="text-sm"
              >
                <Icon icon={Folder01Icon} className="size-3.5" />
                Open folder
              </DropdownMenuItem>
              {canEditActive && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    onSelect={() => void handleCreateInstantPage(overviewContext.folder.id)}
                    className="text-sm"
                  >
                    <Icon icon={FileAddIcon} className="size-3.5" />
                    New page
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => triggerUploadFiles(overviewContext.folder.id)} className="text-sm">
                    <Icon icon={Upload01Icon} className="size-3.5" />
                    Upload files
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    onSelect={() => setNewFolderParentId(overviewContext.folder.id)}
                    className="text-sm"
                  >
                    <Icon icon={FolderAddIcon} className="size-3.5" />
                    New subfolder
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem onSelect={() => setRenamingFolder(overviewContext.folder)} className="text-sm">
                    <Icon icon={PencilEdit01Icon} className="size-3.5" />
                    Rename
                  </DropdownMenuItem>
                  {(folders.length > 1 || Boolean(overviewContext.folder.parent_id)) && (
                    <DropdownMenuItem
                      onSelect={() =>
                        setOverviewMoveTarget({
                          kind: "folder",
                          id: overviewContext.folder.id,
                          label: overviewContext.folder.name,
                          currentParentId: overviewContext.folder.parent_id ?? null,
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
                    onSelect={() => setDeletingFolder(overviewContext.folder)}
                    className="text-sm text-destructive focus:text-destructive"
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" />
                    Delete folder
                  </DropdownMenuItem>
                </>
              )}
            </>
          ) : overviewContext?.kind === "document" ? (
            <>
              <DropdownMenuItem
                onSelect={() =>
                  onNavigate({ spaceId: displayedSpaceId, docId: overviewContext.doc.id, folderId: null })
                }
                className="text-sm"
              >
                <DocTypeIcon doc={overviewContext.doc} className="size-3.5" />
                Open
              </DropdownMenuItem>
              {classifyDocument(overviewContext.doc) === "markdown" ? (
                canEditActive && (
                  <DropdownMenuItem
                    onSelect={() =>
                      onNavigate({
                        spaceId: displayedSpaceId,
                        docId: overviewContext.doc.id,
                        folderId: null,
                        mode: "edit",
                      })
                    }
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
                      void downloadSpaceOriginal(overviewContext.doc.id, overviewContext.doc.filename, {
                        includeDeleted: Boolean(isSpaceTrashed || overviewContext.doc.deleted_at),
                      })
                    }
                    className="text-sm"
                  >
                    <Icon icon={Download01Icon} className="size-3.5" />
                    Download
                  </DropdownMenuItem>
                  {canEditActive && (
                    <DropdownMenuItem onSelect={() => triggerReplaceDocument(overviewContext.doc)} className="text-sm">
                      <Icon icon={Upload01Icon} className="size-3.5" />
                      Replace file
                    </DropdownMenuItem>
                  )}
                </>
              )}
              {canEditActive && folders.length > 0 && (
                <DropdownMenuItem
                  onSelect={() =>
                    setOverviewMoveTarget({
                      kind: "document",
                      id: overviewContext.doc.id,
                      label: overviewContext.doc.title,
                      currentParentId: overviewContext.doc.folder_id ?? null,
                    })
                  }
                  className="text-sm"
                >
                  <Icon icon={FolderAddIcon} className="size-3.5" />
                  Move to…
                </DropdownMenuItem>
              )}
              {canEditActive && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    onSelect={() => void handleDeleteDocument(overviewContext.doc)}
                    className="text-sm text-destructive focus:text-destructive"
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" />
                    Move to trash
                  </DropdownMenuItem>
                </>
              )}
            </>
          ) : null}
        </PointerContextMenu>

        <MoveToFolderDialog
          target={overviewMoveTarget}
          spaceName={effectiveTitle}
          folders={folders}
          isDescendantFolder={(ancestorId, candidateId) => {
            if (!candidateId) return false;
            if (ancestorId === candidateId) return true;
            let cur: string | null = candidateId;
            const seen = new Set<string>();
            while (cur && !seen.has(cur)) {
              if (cur === ancestorId) return true;
              seen.add(cur);
              cur = folderById.get(cur)?.parent_id ?? null;
            }
            return false;
          }}
          onClose={() => setOverviewMoveTarget(null)}
          onMove={(destParentId) => {
            if (!overviewMoveTarget) return;
            const siblings =
              overviewMoveTarget.kind === "folder"
                ? childrenFolders(destParentId)
                    .map((f) => f.id)
                    .filter((id) => id !== overviewMoveTarget.id)
                : childrenDocs(destParentId)
                    .map((d) => d.id)
                    .filter((id) => id !== overviewMoveTarget.id);
            void handleReorderTreeItem({
              kind: overviewMoveTarget.kind,
              id: overviewMoveTarget.id,
              targetParentId: destParentId,
              orderedIds: [...siblings, overviewMoveTarget.id],
            });
          }}
        />

        {/* Modals */}
        {!isProject && (
          <>
            <SpaceShareDialog
              open={shareOpen}
              onOpenChange={setShareOpen}
              spaceId={displayedSpaceId}
              spaceName={space.name}
              canManage={space.can_manage}
              agentWritable={space.agent_writable ?? false}
              accessSummary={accessLabel}
              onSaved={() => void fetchWorkspace()}
            />

            <SpaceFormDialog
              open={editSpaceOpen}
              onOpenChange={setEditSpaceOpen}
              initial={{
                name: space.name,
                description: space.description,
              }}
              onSubmit={handleUpdateSpace}
            />

            <AlertDialog open={deleteSpaceOpen} onOpenChange={setDeleteSpaceOpen}>
              <AlertDialogContent>
                <AlertDialogHeader>
                  <AlertDialogTitle>Move “{space.name}” to trash?</AlertDialogTitle>
                  <AlertDialogDescription>
                    This space will be hidden from members and search. You can restore it anytime from Show deleted.
                    Only organization admins can permanently delete it.
                  </AlertDialogDescription>
                </AlertDialogHeader>
                <AlertDialogFooter>
                  <AlertDialogCancel disabled={deletingSpace}>Cancel</AlertDialogCancel>
                  <AlertDialogAction
                    disabled={deletingSpace}
                    onClick={(e) => {
                      e.preventDefault();
                      void handleDeleteSpace();
                    }}
                    className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
                  >
                    {deletingSpace && <Spinner className="size-3.5" />}
                    Move to trash
                  </AlertDialogAction>
                </AlertDialogFooter>
              </AlertDialogContent>
            </AlertDialog>

            <AlertDialog open={permanentDeleteSpaceOpen} onOpenChange={setPermanentDeleteSpaceOpen}>
              <AlertDialogContent>
                <AlertDialogHeader>
                  <AlertDialogTitle>Permanently delete space?</AlertDialogTitle>
                  <AlertDialogDescription>
                    This permanently erases all pages, files, versions, and search indexes and cannot be undone.
                  </AlertDialogDescription>
                </AlertDialogHeader>
                <AlertDialogFooter>
                  <AlertDialogCancel disabled={permanentDeletingSpace}>Cancel</AlertDialogCancel>
                  <AlertDialogAction
                    disabled={permanentDeletingSpace}
                    onClick={(e) => {
                      e.preventDefault();
                      void handlePermanentDeleteSpace();
                    }}
                    className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
                  >
                    {permanentDeletingSpace && <Spinner className="size-3.5" />}
                    Delete permanently
                  </AlertDialogAction>
                </AlertDialogFooter>
              </AlertDialogContent>
            </AlertDialog>
          </>
        )}

        <AlertDialog
          open={permanentDeleteDocTarget !== null}
          onOpenChange={(open) => !open && setPermanentDeleteDocTarget(null)}
        >
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>Permanently delete “{permanentDeleteDocTarget?.title}”?</AlertDialogTitle>
              <AlertDialogDescription>
                This permanently erases this page, all of its versions, and its search index entries and cannot be
                undone.
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel disabled={permanentDeletingDoc}>Cancel</AlertDialogCancel>
              <AlertDialogAction
                disabled={permanentDeletingDoc}
                onClick={(e) => {
                  e.preventDefault();
                  void handlePermanentDeleteDocument();
                }}
                className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              >
                {permanentDeletingDoc && <Spinner className="size-3.5" />}
                Delete permanently
              </AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>

        <FolderDialog
          open={newFolderParentId !== undefined}
          onOpenChange={(open) => {
            if (!open) setNewFolderParentId(undefined);
          }}
          title="New folder"
          submitLabel="Create folder"
          onSubmit={handleCreateFolder}
        />

        <FolderDialog
          open={renamingFolder !== null}
          onOpenChange={(open) => {
            if (!open) setRenamingFolder(null);
          }}
          title="Rename folder"
          initialName={renamingFolder?.name ?? ""}
          submitLabel="Rename"
          onSubmit={handleRenameFolder}
        />

        <AlertDialog
          open={deletingFolder !== null}
          onOpenChange={(open) => {
            if (!open && !deletingFolderBusy) setDeletingFolder(null);
          }}
        >
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>Delete folder “{deletingFolder?.name}”?</AlertDialogTitle>
              <AlertDialogDescription>
                This deletes the folder and any subfolders or documents inside it.
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel disabled={deletingFolderBusy}>Cancel</AlertDialogCancel>
              <AlertDialogAction
                disabled={deletingFolderBusy}
                onClick={(e) => {
                  e.preventDefault();
                  void handleDeleteFolder();
                }}
                className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              >
                {deletingFolderBusy ? "Deleting…" : "Delete folder"}
              </AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
      </div>
    </div>
  );
}

// --- Embedded Active Space Sidebar Panel (mounted inside ThreadSidebar) ---

export function ActiveSpaceSidebarPanel({
  spaceId,
  folderId = null,
  docId = null,
  showDeleted = false,
  trailingHeaderActions,
  onBackToSpaces,
  onNavigate,
}: {
  spaceId: string;
  folderId?: string | null;
  docId?: string | null;
  showDeleted?: boolean;
  trailingHeaderActions?: ReactNode;
  onBackToSpaces: () => void;
  onNavigate: (next: SpaceWorkspaceNavigateTarget, opts?: { replace?: boolean }) => void;
}) {
  const me = useMemberProfile();
  const isAdmin = me?.role === "admin";
  const { spaces } = useSpaces();
  const fallbackSpaceName = useMemo(() => spaces.find((s) => s.id === spaceId)?.name ?? "Space", [spaces, spaceId]);

  const [detail, setDetail] = useState<SpaceDetail | null>(() => getCachedSpaceWorkspace(spaceId, showDeleted));
  const [loadFailed, setLoadFailed] = useState(false);
  const detailRef = useRef<SpaceDetail | null>(detail);
  detailRef.current = detail;
  const fetchSeqRef = useRef(0);

  const [expandedFolders, setExpandedFolders] = useState<Record<string, boolean>>({});
  const [filterText, setFilterText] = useState("");
  const debouncedFilter = useDebounced(filterText.trim(), 300);
  const [inSpaceHits, setInSpaceHits] = useState<SpaceSearchHit[] | null>(null);
  const [inSpaceSearching, setInSpaceSearching] = useState(false);

  const [shareOpen, setShareOpen] = useState(false);
  const [editSpaceOpen, setEditSpaceOpen] = useState(false);
  const [deleteSpaceOpen, setDeleteSpaceOpen] = useState(false);
  const [deletingSpace, setDeletingSpace] = useState(false);
  const [permanentDeleteSpaceOpen, setPermanentDeleteSpaceOpen] = useState(false);
  const [permanentDeletingSpace, setPermanentDeletingSpace] = useState(false);
  const [permanentDeleteDocTarget, setPermanentDeleteDocTarget] = useState<SpaceDocument | null>(null);
  const [permanentDeletingDoc, setPermanentDeletingDoc] = useState(false);
  const [creatingPage, setCreatingPage] = useState(false);
  const [newFolderParentId, setNewFolderParentId] = useState<string | null | undefined>(undefined);
  const [renamingFolder, setRenamingFolder] = useState<SpaceFolder | null>(null);
  const [deletingFolder, setDeletingFolder] = useState<SpaceFolder | null>(null);
  const [deletingFolderBusy, setDeletingFolderBusy] = useState(false);
  const [uploadProgress, setUploadProgress] = useState<{ done: number; total: number; current: string } | null>(null);

  const uploadTargetFolderRef = useRef<string | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const folderInputRef = useRef<HTMLInputElement | null>(null);
  const replaceDocInputRef = useRef<HTMLInputElement | null>(null);
  const replaceTargetDocRef = useRef<SpaceDocument | null>(null);

  useEffect(() => {
    const el = folderInputRef.current;
    if (el) {
      el.setAttribute("webkitdirectory", "");
      el.setAttribute("directory", "");
    }
  }, []);

  const fetchWorkspace = useCallback(async () => {
    const seq = ++fetchSeqRef.current;
    const epoch = getSpacesCacheEpoch();
    try {
      const res = showDeleted ? await getSpace(spaceId, { includeDeleted: true }) : await getSpace(spaceId);
      if (seq !== fetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
      setCachedSpaceWorkspace(spaceId, showDeleted, res, epoch);
      notifySpaceWorkspaceChanged(spaceId);
      setLoadFailed(false);
      setDetail(res);
    } catch {
      if (seq !== fetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
      setLoadFailed(true);
    }
  }, [spaceId, showDeleted]);

  useEffect(() => {
    setShareOpen(false);
    setEditSpaceOpen(false);
    setDeleteSpaceOpen(false);
    setPermanentDeleteSpaceOpen(false);
    setPermanentDeleteDocTarget(null);
    setNewFolderParentId(undefined);
    setRenamingFolder(null);
    setDeletingFolder(null);
  }, [spaceId]);

  useEffect(() => {
    setFilterText("");
    setInSpaceHits(null);
    setLoadFailed(false);
    const cached = getCachedSpaceWorkspace(spaceId, showDeleted);
    setDetail(cached);
    if (!cached || !isCachedSpaceWorkspaceFresh(spaceId, showDeleted)) {
      void fetchWorkspace();
    }
    return () => {
      fetchSeqRef.current += 1;
    };
  }, [spaceId, showDeleted, fetchWorkspace]);

  useEffect(() => {
    return subscribeSpaceEvents((event) => {
      if (event.space_id !== spaceId) return;
      if (event.kind === "space_deleted" && !(showDeleted && event.space?.deleted_at)) {
        setDetail(null);
        setLoadFailed(true);
        return;
      }
      setDetail((prev) => (prev ? mergeSpaceEventWorkspace(prev, event, { showDeleted }) : prev));
    });
  }, [spaceId, showDeleted]);

  useEffect(() => {
    return subscribeSpaceWorkspaceChanged((changedSpaceId) => {
      if (changedSpaceId !== spaceId) return;
      const latest = getCachedSpaceWorkspace(spaceId, showDeleted);
      if (latest) {
        setLoadFailed(false);
        setDetail(latest);
      }
    });
  }, [spaceId, showDeleted]);

  const space = detail?.space ?? null;
  const folders = detail?.folders ?? [];
  const documents = detail?.documents ?? [];
  const activeDocuments = useMemo(() => documents.filter((d) => !d.deleted_at), [documents]);
  const isSpaceTrashed = Boolean(space?.deleted_at);
  const canEditActive = Boolean(space?.can_edit && !isSpaceTrashed);

  useEffect(() => {
    if (debouncedFilter.length < 2) {
      setInSpaceHits(null);
      setInSpaceSearching(false);
      return;
    }
    let dead = false;
    setInSpaceSearching(true);
    searchSpaces({ query: debouncedFilter, space_ids: [spaceId], limit: 8 })
      .then((res) => {
        if (!dead) setInSpaceHits(res.hits);
      })
      .catch(() => {
        if (!dead) setInSpaceHits(null);
      })
      .finally(() => {
        if (!dead) setInSpaceSearching(false);
      });
    return () => {
      dead = true;
    };
  }, [debouncedFilter, spaceId]);

  const folderById = useMemo(() => {
    const map = new Map<string, SpaceFolder>();
    for (const f of folders) map.set(f.id, f);
    return map;
  }, [folders]);

  const activeDoc = useMemo(() => (docId ? (documents.find((d) => d.id === docId) ?? null) : null), [documents, docId]);
  const activeFolderId = folderId ?? activeDoc?.folder_id ?? null;

  useEffect(() => {
    if (!activeFolderId) return;
    const chain: string[] = [];
    let cur: string | null = activeFolderId;
    const seen = new Set<string>();
    while (cur && !seen.has(cur)) {
      seen.add(cur);
      const f = folderById.get(cur);
      if (!f) break;
      chain.push(f.id);
      cur = f.parent_id;
    }
    if (chain.length === 0) return;
    setExpandedFolders((prev) => {
      let changed = false;
      const next = { ...prev };
      for (const id of chain) {
        if (!next[id]) {
          next[id] = true;
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  }, [activeFolderId, folderById]);

  const needle = filterText.trim().toLowerCase();
  const matchingFolderIds = useMemo(() => {
    if (!needle) return null;
    const set = new Set<string>();
    const markAncestors = (fid: string | null) => {
      let cur = fid;
      while (cur && !set.has(cur)) {
        set.add(cur);
        cur = folderById.get(cur)?.parent_id ?? null;
      }
    };
    for (const f of folders) {
      if (f.name.toLowerCase().includes(needle)) markAncestors(f.id);
    }
    for (const d of activeDocuments) {
      if (`${d.title} ${d.filename}`.toLowerCase().includes(needle)) markAncestors(d.folder_id);
    }
    return set;
  }, [needle, folders, activeDocuments, folderById]);

  const childrenFolders = useCallback(
    (parentId: string | null) =>
      folders
        .filter((f) => (f.parent_id ?? null) === parentId)
        .filter((f) => !matchingFolderIds || matchingFolderIds.has(f.id))
        .sort((a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0) || a.name.localeCompare(b.name)),
    [folders, matchingFolderIds],
  );

  const childrenDocs = useCallback(
    (targetFolderId: string | null) =>
      activeDocuments
        .filter((d) => (d.folder_id ?? null) === targetFolderId)
        .filter((d) => !needle || `${d.title} ${d.filename}`.toLowerCase().includes(needle))
        .sort((a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0) || a.title.localeCompare(b.title)),
    [activeDocuments, needle],
  );

  const uploadItems = async (items: DroppedFileItem[], targetFolderId: string | null) => {
    if (!canEditActive || items.length === 0) return;
    setUploadProgress({ done: 0, total: items.length, current: items[0].file.name });
    let succeeded = 0;
    let lastDocId: string | null = null;
    for (let i = 0; i < items.length; i++) {
      const item = items[i];
      setUploadProgress({ done: i, total: items.length, current: item.file.name });
      try {
        const uploaded = await uploadSpaceDocument(spaceId, item.file, {
          folderId: targetFolderId,
          relativePath: item.relativePath,
        });
        succeeded++;
        lastDocId = uploaded.id;
      } catch (err: unknown) {
        toast.error(`Failed to upload ${item.file.name}`, {
          description: err instanceof Error ? err.message : String(err),
        });
      }
    }
    setUploadProgress(null);
    await fetchWorkspace();
    if (succeeded > 0) {
      toast.success(`Uploaded ${count(succeeded, "file")}`);
      if (items.length === 1 && lastDocId) {
        onNavigate({ spaceId, docId: lastDocId, folderId: null });
      }
    }
  };

  const handleCreateInstantPage = async (targetFolderId: string | null) => {
    if (!canEditActive || creatingPage) return;
    setCreatingPage(true);
    try {
      const created = await createSpaceMarkdown(spaceId, {
        title: "Untitled",
        folder_id: targetFolderId,
        content: "",
      });
      if (targetFolderId) {
        setExpandedFolders((prev) => ({ ...prev, [targetFolderId]: true }));
      }
      await fetchWorkspace();
      onNavigate({ spaceId, docId: created.id, folderId: null, mode: "edit" });
    } catch (err: unknown) {
      toast.error("Could not create page", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setCreatingPage(false);
    }
  };

  const handleMoveDocument = async (targetDocId: string, targetFolderId: string | null) => {
    try {
      await updateSpaceDocument(spaceId, targetDocId, {
        folder_id: targetFolderId,
        move_to_root: targetFolderId === null,
      });
      await fetchWorkspace();
      const folderName = targetFolderId ? folderById.get(targetFolderId)?.name : space?.name;
      toast.success(folderName ? `Moved to ${folderName}` : "Document moved");
    } catch (err: unknown) {
      toast.error("Could not move document", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleReorderTreeItem = async (payload: {
    kind: "folder" | "document";
    id: string;
    targetParentId: string | null;
    orderedIds: string[];
  }) => {
    const orderMap = new Map<string, number>();
    payload.orderedIds.forEach((id, idx) => {
      orderMap.set(id, (idx + 1) * 10);
    });
    setDetail((prev) => {
      if (!prev) return prev;
      const next =
        payload.kind === "folder"
          ? {
              ...prev,
              folders: prev.folders.map((f) => {
                const nextParent = f.id === payload.id ? payload.targetParentId : f.parent_id;
                const nextOrder = orderMap.get(f.id);
                if (nextParent === f.parent_id && nextOrder === undefined) return f;
                return { ...f, parent_id: nextParent, sort_order: nextOrder ?? f.sort_order };
              }),
            }
          : {
              ...prev,
              documents: prev.documents.map((d) => {
                const nextFolder = d.id === payload.id ? payload.targetParentId : d.folder_id;
                const nextOrder = orderMap.get(d.id);
                if (nextFolder === d.folder_id && nextOrder === undefined) return d;
                return { ...d, folder_id: nextFolder, sort_order: nextOrder ?? d.sort_order };
              }),
            };
      setCachedSpaceWorkspace(prev.space.id, showDeleted, next);
      notifySpaceWorkspaceChanged(prev.space.id);
      return next;
    });
    try {
      await reorderSpaceTreeItem(spaceId, {
        kind: payload.kind,
        id: payload.id,
        target_parent_id: payload.targetParentId,
        ordered_ids: payload.orderedIds,
      });
      await fetchWorkspace();
    } catch (err: unknown) {
      await fetchWorkspace();
      toast.error("Could not reorder item", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleRestoreDocument = async (doc: SpaceDocument) => {
    try {
      await restoreSpaceDocument(spaceId, doc.id);
      await fetchWorkspace();
      toast.success("Page restored", { description: doc.title });
    } catch (err: unknown) {
      toast.error("Could not restore page", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleDeleteDocument = async (doc: SpaceDocument) => {
    try {
      await deleteSpaceDocument(spaceId, doc.id);
      if (docId === doc.id) {
        onNavigate(
          doc.folder_id ? { spaceId, folderId: doc.folder_id, docId: null } : { spaceId, folderId: null, docId: null },
          { replace: true },
        );
      }
      await fetchWorkspace();
      toast.success("Moved to trash", {
        description: doc.title,
        action: {
          label: "Undo",
          onClick: () => void handleRestoreDocument(doc),
        },
      });
    } catch (err: unknown) {
      toast.error("Could not move page to trash", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handlePermanentDeleteDocument = async () => {
    if (!permanentDeleteDocTarget) return;
    const target = permanentDeleteDocTarget;
    setPermanentDeletingDoc(true);
    try {
      await deleteSpaceDocument(spaceId, target.id, { permanent: true });
      setPermanentDeleteDocTarget(null);
      if (docId === target.id) {
        onNavigate(
          target.folder_id
            ? { spaceId, folderId: target.folder_id, docId: null }
            : { spaceId, folderId: null, docId: null },
          { replace: true },
        );
      }
      await fetchWorkspace();
      toast.success("Permanently deleted", { description: target.title });
    } catch (err: unknown) {
      toast.error("Could not permanently delete page", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setPermanentDeletingDoc(false);
    }
  };

  const handleToggleShowDeleted = () => {
    const nextShowDeleted = !showDeleted;
    if (!nextShowDeleted && isSpaceTrashed) {
      onNavigate({ spaceId: null, folderId: null, docId: null, showDeleted: false });
      return;
    }
    if (!nextShowDeleted && activeDoc?.deleted_at) {
      onNavigate({ spaceId, folderId: activeDoc.folder_id ?? null, docId: null, showDeleted: false });
      return;
    }
    onNavigate({ spaceId, folderId: folderId ?? null, docId: docId ?? null, showDeleted: nextShowDeleted });
  };

  const handleSetAllFoldersExpanded = (expanded: boolean) => {
    if (!expanded) {
      setExpandedFolders({});
      return;
    }
    const next: Record<string, boolean> = {};
    for (const f of folders) next[f.id] = true;
    setExpandedFolders(next);
  };

  const handleReplaceSidebarDocument = async (file: File) => {
    const target = replaceTargetDocRef.current;
    replaceTargetDocRef.current = null;
    if (!target) return;
    try {
      await replaceSpaceDocument(spaceId, target.id, file);
      await fetchWorkspace();
      toast.success(`Replaced "${target.title}"`, { description: "Re-indexing in the background." });
    } catch (err: unknown) {
      toast.error("Could not replace file", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleUpdateSpace = async (values: { name: string; description: string }) => {
    await updateSpace(spaceId, { name: values.name, description: values.description });
    await fetchWorkspace();
    toast.success("Space updated");
  };

  const handleDeleteSpace = async () => {
    setDeletingSpace(true);
    try {
      await deleteSpace(spaceId);
      setDeleteSpaceOpen(false);
      toast.success("Moved to trash", { description: space?.name });
      onBackToSpaces();
    } catch (err: unknown) {
      toast.error("Could not move space to trash", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeletingSpace(false);
    }
  };

  const handleRestoreSpace = async () => {
    try {
      await restoreSpace(spaceId);
      await fetchWorkspace();
      toast.success("Space restored", { description: space?.name });
    } catch (err: unknown) {
      toast.error("Could not restore space", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handlePermanentDeleteSpace = async () => {
    setPermanentDeletingSpace(true);
    try {
      await deleteSpace(spaceId, { permanent: true });
      setPermanentDeleteSpaceOpen(false);
      toast.success("Space permanently deleted", { description: space?.name });
      onBackToSpaces();
    } catch (err: unknown) {
      toast.error("Could not permanently delete space", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setPermanentDeletingSpace(false);
    }
  };

  const handleCreateFolder = async (name: string) => {
    const folder = await createSpaceFolder(spaceId, { name, parent_id: newFolderParentId ?? null });
    await fetchWorkspace();
    if (folder.parent_id) {
      setExpandedFolders((prev) => ({ ...prev, [folder.parent_id!]: true }));
    }
    onNavigate({ spaceId, folderId: folder.id, docId: null });
    toast.success("Folder created");
  };

  const handleRenameFolder = async (name: string) => {
    if (!renamingFolder) return;
    await updateSpaceFolder(spaceId, renamingFolder.id, { name });
    await fetchWorkspace();
    toast.success("Folder renamed");
  };

  const handleDeleteFolder = async () => {
    if (!deletingFolder || deletingFolderBusy) return;
    setDeletingFolderBusy(true);
    try {
      await deleteSpaceFolder(spaceId, deletingFolder.id);
      const wasActive = folderId === deletingFolder.id;
      setDeletingFolder(null);
      await fetchWorkspace();
      if (wasActive) onNavigate({ spaceId, folderId: null, docId: null }, { replace: true });
      toast.success("Folder deleted");
    } catch (err: unknown) {
      toast.error("Could not delete folder", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeletingFolderBusy(false);
    }
  };

  if (!space) {
    return (
      <div className="flex min-h-0 flex-1 flex-col">
        <div
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center justify-between gap-1 border-b border-border/40 px-2.5 ${TOP_ROW} ${RAIL_TRAFFIC_LIGHTS_INSET}`}
        >
          <div className="flex min-w-0 flex-1 items-center gap-0.5">
            <button
              type="button"
              onClick={onBackToSpaces}
              className="shrink-0 rounded-md px-1 py-0.5 text-sm font-medium text-muted-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-foreground"
            >
              Spaces
            </button>
            <span aria-hidden="true" className="shrink-0 px-0.5 text-xs text-muted-foreground/60">
              /
            </span>
            <FadeText className="min-w-0 flex-1 px-1 text-sm font-semibold text-sidebar-foreground" fadeWidth={12}>
              {fallbackSpaceName}
            </FadeText>
          </div>
          {trailingHeaderActions}
        </div>
        {loadFailed ? (
          <div className="px-3 py-6 text-sm text-muted-foreground">
            <p className="font-medium text-foreground/80">Space unavailable</p>
            <p className="mt-1 text-xs text-muted-foreground">
              This space could not be loaded or you no longer have access.
            </p>
            <button
              type="button"
              onClick={onBackToSpaces}
              className="mt-3 text-xs font-medium text-foreground underline underline-offset-4 hover:text-foreground/80"
            >
              Back to spaces
            </button>
          </div>
        ) : (
          <div className="p-2">
            <SkeletonRows rows={4} className="[&>div]:h-8 [&>div]:px-2" />
          </div>
        )}
      </div>
    );
  }

  const accessLabel = resolveAccessSummary(space);

  return (
    <>
      <input
        ref={fileInputRef}
        type="file"
        multiple
        className="hidden"
        onChange={(e) => {
          const files = Array.from(e.target.files ?? []).map((file) => ({ file }));
          e.target.value = "";
          if (files.length > 0) void uploadItems(files, uploadTargetFolderRef.current ?? activeFolderId);
        }}
      />
      <input
        ref={folderInputRef}
        type="file"
        multiple
        className="hidden"
        onChange={(e) => {
          const files = Array.from(e.target.files ?? []).map((file) => ({
            file,
            relativePath: (file as File & { webkitRelativePath?: string }).webkitRelativePath || undefined,
          }));
          e.target.value = "";
          if (files.length > 0) void uploadItems(files, uploadTargetFolderRef.current ?? activeFolderId);
        }}
      />
      <input
        ref={replaceDocInputRef}
        type="file"
        className="hidden"
        onChange={(e) => {
          const f = e.target.files?.[0];
          e.target.value = "";
          if (f) void handleReplaceSidebarDocument(f);
        }}
      />

      <SpaceSidebar
        embedded
        trailingHeaderActions={trailingHeaderActions}
        space={space}
        displayTitle={space.name}
        surface="space"
        folders={folders}
        documents={documents}
        selectedFolderId={folderId}
        selectedDocId={docId}
        hasOpenDoc={docId !== null}
        collapsed={false}
        onToggleCollapsed={() => {}}
        expandedFolders={expandedFolders}
        onToggleFolderExpanded={(fid) => setExpandedFolders((prev) => ({ ...prev, [fid]: !prev[fid] }))}
        onEnsureFolderExpanded={(fid) => setExpandedFolders((prev) => (prev[fid] ? prev : { ...prev, [fid]: true }))}
        onSetAllFoldersExpanded={handleSetAllFoldersExpanded}
        filterText={filterText}
        onFilterTextChange={setFilterText}
        debouncedFilter={debouncedFilter}
        inSpaceHits={inSpaceHits}
        inSpaceSearching={inSpaceSearching}
        childrenFolders={childrenFolders}
        childrenDocs={childrenDocs}
        uploadProgress={uploadProgress}
        creatingPage={creatingPage}
        onBack={onBackToSpaces}
        onNavigate={onNavigate}
        onOpenShare={() => setShareOpen(true)}
        onOpenEditSpace={() => setEditSpaceOpen(true)}
        onOpenDeleteSpace={() => setDeleteSpaceOpen(true)}
        onCreateInstantPage={(fid) => void handleCreateInstantPage(fid)}
        onTriggerUploadFiles={(fid) => {
          uploadTargetFolderRef.current = fid;
          fileInputRef.current?.click();
        }}
        onTriggerUploadFolder={(fid) => {
          uploadTargetFolderRef.current = fid;
          folderInputRef.current?.click();
        }}
        onOpenNewFolder={(pid) => setNewFolderParentId(pid)}
        onRenameFolder={(f) => setRenamingFolder(f)}
        onDeleteFolder={(f) => setDeletingFolder(f)}
        onMoveDocument={(targetDocId, targetFolderId) => void handleMoveDocument(targetDocId, targetFolderId)}
        onReorderItem={(payload) => void handleReorderTreeItem(payload)}
        onDeleteDocument={(doc) => void handleDeleteDocument(doc)}
        onReplaceDocument={(doc) => {
          replaceTargetDocRef.current = doc;
          replaceDocInputRef.current?.click();
        }}
        showDeleted={showDeleted}
        onToggleShowDeleted={handleToggleShowDeleted}
        isAdmin={isAdmin}
        onRestoreDocument={(doc) => void handleRestoreDocument(doc)}
        onPermanentDeleteDocument={(doc) => setPermanentDeleteDocTarget(doc)}
        onRestoreSpace={() => void handleRestoreSpace()}
        onPermanentDeleteSpace={() => setPermanentDeleteSpaceOpen(true)}
      />

      <SpaceShareDialog
        open={shareOpen}
        onOpenChange={setShareOpen}
        spaceId={space.id}
        spaceName={space.name}
        canManage={space.can_manage}
        agentWritable={space.agent_writable ?? false}
        accessSummary={accessLabel}
        onSaved={() => void fetchWorkspace()}
      />

      <SpaceFormDialog
        open={editSpaceOpen}
        onOpenChange={setEditSpaceOpen}
        initial={{ name: space.name, description: space.description }}
        onSubmit={handleUpdateSpace}
      />

      <AlertDialog open={deleteSpaceOpen} onOpenChange={setDeleteSpaceOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Move “{space.name}” to trash?</AlertDialogTitle>
            <AlertDialogDescription>
              This space will be hidden from members and search. You can restore it anytime from Show deleted. Only
              organization admins can permanently delete it.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingSpace}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deletingSpace}
              onClick={(e) => {
                e.preventDefault();
                void handleDeleteSpace();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deletingSpace && <Spinner className="size-3.5" />}
              Move to trash
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={permanentDeleteSpaceOpen} onOpenChange={setPermanentDeleteSpaceOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Permanently delete space?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently erases all pages, files, versions, and search indexes and cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={permanentDeletingSpace}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={permanentDeletingSpace}
              onClick={(e) => {
                e.preventDefault();
                void handlePermanentDeleteSpace();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {permanentDeletingSpace && <Spinner className="size-3.5" />}
              Delete permanently
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog
        open={permanentDeleteDocTarget !== null}
        onOpenChange={(open) => !open && setPermanentDeleteDocTarget(null)}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Permanently delete “{permanentDeleteDocTarget?.title}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently erases this page, all of its versions, and its search index entries and cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={permanentDeletingDoc}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={permanentDeletingDoc}
              onClick={(e) => {
                e.preventDefault();
                void handlePermanentDeleteDocument();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {permanentDeletingDoc && <Spinner className="size-3.5" />}
              Delete permanently
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <FolderDialog
        open={newFolderParentId !== undefined}
        onOpenChange={(open) => {
          if (!open) setNewFolderParentId(undefined);
        }}
        title="New folder"
        submitLabel="Create folder"
        onSubmit={handleCreateFolder}
      />

      <FolderDialog
        open={renamingFolder !== null}
        onOpenChange={(open) => {
          if (!open) setRenamingFolder(null);
        }}
        title="Rename folder"
        initialName={renamingFolder?.name ?? ""}
        submitLabel="Rename"
        onSubmit={handleRenameFolder}
      />

      <AlertDialog
        open={deletingFolder !== null}
        onOpenChange={(open) => {
          if (!open && !deletingFolderBusy) setDeletingFolder(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete folder “{deletingFolder?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This deletes the folder and any subfolders or documents inside it.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingFolderBusy}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deletingFolderBusy}
              onClick={(e) => {
                e.preventDefault();
                void handleDeleteFolder();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deletingFolderBusy ? "Deleting…" : "Delete folder"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}

// --- Public Entrypoint ---

export function SpacesPage({ route, onNavigate }: { route: SpacesRoute; onNavigate: Navigate }) {
  const handleWorkspaceNavigate = useCallback(
    (next: SpaceWorkspaceNavigateTarget, opts?: { replace?: boolean }) => {
      const targetSpaceId = next.spaceId !== undefined ? next.spaceId : route.spaceId;
      const nextShowDeleted = next.showDeleted !== undefined ? next.showDeleted : Boolean(route.showDeleted);
      if (!targetSpaceId) {
        onNavigate(nextShowDeleted ? { spaceId: null, showDeleted: true } : SPACES_HOME, opts);
        return;
      }
      const nextRoute: SpacesRoute = {
        spaceId: targetSpaceId,
        ...(next.folderId ? { folderId: next.folderId } : {}),
        ...(next.docId ? { docId: next.docId } : {}),
        ...(next.versionId ? { versionId: next.versionId } : {}),
        ...(next.mode === "edit" ? { mode: "edit" } : {}),
        ...(next.chunk !== undefined && next.chunk !== null ? { chunk: next.chunk } : {}),
        ...(next.page !== undefined && next.page !== null ? { page: next.page } : {}),
        ...(next.panel ? { panel: next.panel } : {}),
        ...(nextShowDeleted ? { showDeleted: true } : {}),
      };
      onNavigate(nextRoute, opts);
    },
    [onNavigate, route.spaceId, route.showDeleted],
  );

  if (route.spaceId === null) {
    return <SpacesIndex route={route} onNavigate={onNavigate} />;
  }

  return (
    <SpaceWorkspace
      spaceId={route.spaceId}
      folderId={route.folderId}
      docId={route.docId}
      versionId={route.versionId}
      mode={route.mode}
      chunk={route.chunk}
      page={route.page}
      panel={route.panel}
      showDeleted={Boolean(route.showDeleted)}
      surface="space"
      onBack={() => onNavigate(route.showDeleted ? { spaceId: null, showDeleted: true } : SPACES_HOME)}
      onNavigate={handleWorkspaceNavigate}
    />
  );
}
