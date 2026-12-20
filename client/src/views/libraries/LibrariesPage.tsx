// Libraries surface:
//   - Index (/libraries): global hybrid RAG search, filter pills, card grid,
//     and Create Library dialog.
//   - Workspace (/libraries/<id>[/folder/<fid>|/doc/<did>]): calm two-pane
//     layout with collapsible folder/document tree, drag-and-drop file & folder
//     uploads, inline Markdown creation, in-library search, sharing, and
//     DocumentViewer.

import { type DragEvent, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import {
  AlertCircle,
  ArrowLeft,
  BookOpen,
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
  Globe,
  Loader2,
  Lock,
  MoreHorizontal,
  Pencil,
  Plus,
  Search,
  Share2,
  Sparkles,
  Trash2,
  Upload,
  Users,
  X,
} from "lucide-react";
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
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { Textarea } from "@guild/ui/components/textarea";
import { PageHeader } from "../../components/page-header";
import {
  createLibrary,
  createLibraryFolder,
  createLibraryMarkdown,
  deleteLibrary,
  deleteLibraryFolder,
  getLibrary,
  getLibraryPolicy,
  listLibraries,
  searchLibraries,
  updateLibrary,
  updateLibraryFolder,
  uploadLibraryDocument,
  type LibraryDetail,
  type LibraryDocument,
  type LibraryFolder,
  type LibrarySummary,
  type LibraryVisibility,
  type SearchHit,
  type SearchResponse,
} from "../../lib/api/libraries";
import { count, formatBytes } from "../../lib/format";
import { useMemberProfile } from "../../lib/profile-store";
import { relativeTime } from "../../lib/relative-time";
import { useDebounced } from "../../lib/use-debounced";
import { DocumentViewer } from "./DocumentViewer";
import { classifyDocument, fileExtBadgeLabel, isIndexingStatus } from "./file-helpers";
import { LIBRARIES_HOME, type LibrariesFilter, type LibrariesRoute } from "./libraries-route";
import { applyLibraryList, useLibraries, useLibraryEventVersion } from "./libraries-store";
import { LibraryShareDialog } from "./LibraryShareDialog";

type Navigate = (next: LibrariesRoute, opts?: { replace?: boolean }) => void;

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

// --- Shared Small Visual Helpers ---

function DocTypeIcon({ doc, className = "size-3.5" }: { doc: LibraryDocument; className?: string }) {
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

function DocStatusDot({ status }: { status: LibraryDocument["status"] }) {
  if (isIndexingStatus(status)) {
    return <span title="Indexing in progress" className="size-1.5 shrink-0 animate-pulse rounded-full bg-amber-500" />;
  }
  if (status === "failed") {
    return <span title="Indexing failed" className="size-1.5 shrink-0 rounded-full bg-destructive" />;
  }
  return <span title="Indexed" className="size-1.5 shrink-0 rounded-full bg-emerald-500/80" />;
}

function VisibilityBadge({ library, isMine }: { library: LibrarySummary; isMine: boolean }) {
  if (library.visibility === "org") {
    return (
      <span className="inline-flex items-center gap-1 rounded-full border border-border bg-muted/50 px-2 py-0.5 text-2xs font-medium text-muted-foreground">
        <Globe className="size-3" />
        Org
      </span>
    );
  }
  if (!isMine) {
    return (
      <span className="inline-flex items-center gap-1 rounded-full border border-border bg-muted/50 px-2 py-0.5 text-2xs font-medium text-muted-foreground">
        <Users className="size-3" />
        Shared
      </span>
    );
  }
  return (
    <span className="inline-flex items-center gap-1 rounded-full border border-border bg-muted/50 px-2 py-0.5 text-2xs font-medium text-muted-foreground">
      <Lock className="size-3" />
      Private
    </span>
  );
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

// --- Create / Edit Library Modal ---

function LibraryFormDialog({
  open,
  onOpenChange,
  initial,
  onSubmit,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  initial?: { name: string; description: string; visibility: LibraryVisibility };
  onSubmit: (values: { name: string; description: string; visibility: LibraryVisibility }) => Promise<void>;
}) {
  const [name, setName] = useState(initial?.name ?? "");
  const [description, setDescription] = useState(initial?.description ?? "");
  const [visibility, setVisibility] = useState<LibraryVisibility>(initial?.visibility ?? "private");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!open) return;
    setName(initial?.name ?? "");
    setDescription(initial?.description ?? "");
    setVisibility(initial?.visibility ?? "private");
    setError(null);
  }, [open, initial?.name, initial?.description, initial?.visibility]);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) {
      setError("Library name is required.");
      return;
    }
    setSaving(true);
    setError(null);
    try {
      await onSubmit({ name: name.trim(), description: description.trim(), visibility });
      onOpenChange(false);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not save library.");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="w-[calc(100vw-2rem)] max-w-md">
        <DialogHeader>
          <DialogTitle>{initial ? "Edit library" : "New library"}</DialogTitle>
          <DialogDescription>
            {initial
              ? "Update this library’s name, description, or base visibility."
              : "Create a knowledge library for documents your team and agents can search."}
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(e) => void handleSubmit(e)} className="space-y-4">
          <div className="space-y-1.5">
            <label htmlFor="lib-name" className="block text-sm font-medium text-foreground">
              Name
            </label>
            <Input
              id="lib-name"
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
            <label htmlFor="lib-desc" className="block text-sm font-medium text-foreground">
              Description
            </label>
            <Textarea
              id="lib-desc"
              rows={3}
              maxLength={1000}
              placeholder="What kind of knowledge lives here? (optional)"
              value={description}
              disabled={saving}
              onChange={(e) => setDescription(e.target.value)}
              className="text-sm"
            />
          </div>

          <div className="space-y-1.5">
            <span className="block text-sm font-medium text-foreground">Visibility</span>
            <div className="grid grid-cols-2 gap-2">
              {(
                [
                  { id: "private", label: "Private", hint: "Only you & shared members", icon: Lock },
                  { id: "org", label: "Organization", hint: "Readable by everyone in org", icon: Globe },
                ] as const
              ).map(({ id, label, hint, icon: Icon }) => (
                <button
                  key={id}
                  type="button"
                  disabled={saving}
                  onClick={() => setVisibility(id)}
                  className={`flex flex-col items-start gap-1 rounded-lg border p-3 text-left transition-colors ${
                    visibility === id
                      ? "border-primary bg-primary/5 text-foreground"
                      : "border-border bg-background text-muted-foreground hover:border-foreground/30 hover:text-foreground"
                  }`}
                >
                  <span className="inline-flex items-center gap-1.5 text-sm font-medium text-foreground">
                    <Icon className="size-3.5" />
                    {label}
                  </span>
                  <span className="text-xs text-muted-foreground">{hint}</span>
                </button>
              ))}
            </div>
          </div>

          {error && (
            <p role="alert" className="text-xs text-destructive">
              {error}
            </p>
          )}

          <DialogFooter>
            <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" size="sm" disabled={saving || !name.trim()}>
              {saving && <Loader2 className="size-3.5 animate-spin" />}
              {initial ? "Save changes" : "Create library"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// --- New Markdown Document Modal ---

function NewMarkdownDialog({
  open,
  onOpenChange,
  folderName,
  onCreate,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  folderName: string | null;
  onCreate: (title: string) => Promise<void>;
}) {
  const [title, setTitle] = useState("");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (open) {
      setTitle("");
      setError(null);
    }
  }, [open]);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!title.trim()) return;
    setSaving(true);
    setError(null);
    try {
      await onCreate(title.trim());
      onOpenChange(false);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not create document.");
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="w-[calc(100vw-2rem)] max-w-sm">
        <DialogHeader>
          <DialogTitle>New Markdown document</DialogTitle>
          <DialogDescription>
            {folderName
              ? `Create a Markdown document inside “${folderName}”.`
              : "Create a Markdown document at the library root."}
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(e) => void submit(e)} className="space-y-4">
          <Input
            type="text"
            autoFocus
            required
            maxLength={240}
            placeholder="Document title"
            value={title}
            disabled={saving}
            onChange={(e) => setTitle(e.target.value)}
            className="text-sm"
          />
          {error && (
            <p role="alert" className="text-xs text-destructive">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" size="sm" disabled={saving || !title.trim()}>
              {saving && <Loader2 className="size-3.5 animate-spin" />}
              Create & edit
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
          <DialogTitle>{title}</DialogTitle>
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
            <p role="alert" className="text-xs text-destructive">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" size="sm" disabled={saving || !name.trim()}>
              {saving && <Loader2 className="size-3.5 animate-spin" />}
              {submitLabel}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// --- Index View (/libraries) ---

function LibrariesIndex({ route, onNavigate }: { route: LibrariesRoute; onNavigate: Navigate }) {
  const { libraries, ready, canCreate } = useLibraries();
  const me = useMemberProfile();

  const [createOpen, setCreateOpen] = useState(false);
  const [queryInput, setQueryInput] = useState(route.q ?? "");
  const debouncedQuery = useDebounced(queryInput.trim(), 280);
  const [searchResult, setSearchResult] = useState<SearchResponse | null>(null);
  const [searching, setSearching] = useState(false);
  const [searchError, setSearchError] = useState<string | null>(null);

  const activeFilter: LibrariesFilter = route.filter ?? "all";

  // Seed list and creation policy once via HTTP if the WebSocket hasn't pushed library_list yet.
  useEffect(() => {
    if (ready) return;
    let dead = false;
    Promise.all([listLibraries(), getLibraryPolicy().catch(() => null)])
      .then(([rows, policy]) => {
        if (!dead) applyLibraryList(rows, policy?.can_create);
      })
      .catch(() => {
        // WS will deliver when connected.
      });
    return () => {
      dead = true;
    };
  }, [ready]);

  // Keep input aligned with URL changes (e.g. browser back/forward).
  useEffect(() => {
    setQueryInput(route.q ?? "");
  }, [route.q]);

  // Execute global hybrid RAG search whenever query settles.
  const runSearch = useCallback(async (q: string) => {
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
      const res = await searchLibraries({ query: trimmed, limit: 15 });
      setSearchResult(res);
    } catch (err: unknown) {
      setSearchError(err instanceof Error ? err.message : "Search failed.");
    } finally {
      setSearching(false);
    }
  }, []);

  useEffect(() => {
    void runSearch(debouncedQuery);
  }, [debouncedQuery, runSearch]);

  const updateUrlQuery = (q: string, filter: LibrariesFilter) => {
    onNavigate(
      {
        libraryId: null,
        ...(q.trim() ? { q: q.trim() } : {}),
        ...(filter !== "all" ? { filter } : {}),
      },
      { replace: true },
    );
  };

  const filteredLibraries = useMemo(() => {
    const q = queryInput.trim().toLowerCase();
    return libraries.filter((lib) => {
      if (activeFilter === "org" && lib.visibility !== "org") return false;
      if (activeFilter === "mine" && lib.owner_user_id !== me?.id) return false;
      if (activeFilter === "shared" && (lib.owner_user_id === me?.id || lib.visibility === "org")) return false;
      if (q && !`${lib.name} ${lib.description} ${lib.owner_label}`.toLowerCase().includes(q)) {
        // Still allow hybrid search hits to show above even if library titles don't match.
        return false;
      }
      return true;
    });
  }, [libraries, activeFilter, me?.id, queryInput]);

  const handleCreate = async (values: { name: string; description: string; visibility: LibraryVisibility }) => {
    const created = await createLibrary(values);
    toast.success("Library created", { description: created.name });
    onNavigate({ libraryId: created.id });
  };

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-contain">
        <PageHeader
          variant="work"
          title="Libraries"
          description="Upload, organize, and search shared knowledge across your organization."
          actions={
            canCreate ? (
              <Button type="button" size="sm" onClick={() => setCreateOpen(true)} className="text-sm">
                <Plus className="size-4" />
                New Library
              </Button>
            ) : undefined
          }
        />

        <div className="work-page-content space-y-6 pb-12 pt-2">
          {/* Global Hybrid Search Bar */}
          <div className="space-y-3">
            <form
              onSubmit={(e) => {
                e.preventDefault();
                updateUrlQuery(queryInput, activeFilter);
                void runSearch(queryInput);
              }}
              className="relative"
            >
              <Search className="pointer-events-none absolute left-3.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input
                type="search"
                aria-label="Search across all libraries"
                placeholder="Search documents, concepts, or ask a question across all libraries…"
                value={queryInput}
                onChange={(e) => {
                  const val = e.target.value;
                  setQueryInput(val);
                  updateUrlQuery(val, activeFilter);
                }}
                className="h-11 rounded-xl border-border bg-card pl-10 pr-20 text-sm shadow-xs"
              />
              <div className="absolute right-2.5 top-1/2 flex -translate-y-1/2 items-center gap-1.5">
                {searching && <Loader2 className="size-4 animate-spin text-muted-foreground" />}
                {queryInput && (
                  <button
                    type="button"
                    aria-label="Clear search"
                    onClick={() => {
                      setQueryInput("");
                      setSearchResult(null);
                      updateUrlQuery("", activeFilter);
                    }}
                    className="rounded-md p-1 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                  >
                    <X className="size-3.5" />
                  </button>
                )}
              </div>
            </form>

            {/* Search Results Panel */}
            {searchError && (
              <p role="alert" className="text-xs text-destructive">
                {searchError}
              </p>
            )}

            {searchResult && queryInput.trim().length >= 2 && (
              <section className="space-y-3 rounded-xl border border-border bg-card/60 p-4">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2">
                    <Sparkles className="size-4 text-muted-foreground" />
                    <h2 className="text-sm font-semibold text-foreground">
                      Search results ({searchResult.hits.length})
                    </h2>
                    <Badge variant="secondary" className="text-2xs">
                      {matchModeLabel(searchResult.mode)}
                    </Badge>
                  </div>
                </div>

                {searchResult.hits.length === 0 ? (
                  <p className="py-4 text-center text-sm text-muted-foreground">
                    No matching passages found for “{searchResult.query}”.
                  </p>
                ) : (
                  <div className="grid grid-cols-1 gap-2.5">
                    {searchResult.hits.map((hit: SearchHit) => (
                      <button
                        key={hit.chunk_id}
                        type="button"
                        onClick={() =>
                          onNavigate({
                            libraryId: hit.library_id,
                            docId: hit.document_id,
                            chunk: hit.chunk_index,
                            ...(hit.page_number !== null ? { page: hit.page_number } : {}),
                          })
                        }
                        className="group flex min-w-0 flex-col gap-1.5 rounded-lg border border-border bg-background p-3.5 text-left transition-colors hover:border-foreground/25 hover:bg-accent/40"
                      >
                        <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                          <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                            <span className="max-w-full truncate text-sm font-semibold text-foreground group-hover:underline">
                              {hit.title || hit.filename}
                            </span>
                            <Badge variant="outline" className="max-w-full truncate text-2xs text-muted-foreground">
                              {hit.library_name}
                            </Badge>
                            {hit.heading_path && (
                              <span className="max-w-full truncate text-xs text-muted-foreground">
                                {hit.heading_path}
                              </span>
                            )}
                          </div>
                          <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                            {hit.match_mode && (
                              <Badge variant="outline" className="text-2xs text-muted-foreground">
                                {matchModeLabel(hit.match_mode)}
                              </Badge>
                            )}
                            {hit.page_number !== null && (
                              <Badge variant="secondary" className="text-2xs tabular-nums">
                                p. {hit.page_number}
                              </Badge>
                            )}
                            <span className="text-2xs tabular-nums text-muted-foreground">#{hit.chunk_index}</span>
                          </div>
                        </div>
                        <p className="line-clamp-3 text-sm leading-relaxed text-muted-foreground">
                          {hit.snippet || hit.content}
                        </p>
                      </button>
                    ))}
                  </div>
                )}
              </section>
            )}
          </div>

          {/* Filter Pills */}
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex max-w-full items-center gap-1.5 overflow-x-auto pb-0.5">
              {(
                [
                  { id: "all", label: "All" },
                  { id: "org", label: "Organization" },
                  { id: "shared", label: "Shared" },
                  { id: "mine", label: "Mine" },
                ] as const
              ).map(({ id, label }) => {
                const selected = activeFilter === id;
                return (
                  <button
                    key={id}
                    type="button"
                    onClick={() => updateUrlQuery(queryInput, id)}
                    className={`shrink-0 rounded-full px-3 py-1 text-xs font-medium transition-colors ${
                      selected
                        ? "bg-primary text-primary-foreground"
                        : "border border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                    }`}
                  >
                    {label}
                  </button>
                );
              })}
            </div>
            {ready && (
              <span className="shrink-0 text-xs text-muted-foreground">
                {count(filteredLibraries.length, "library", "libraries")}
              </span>
            )}
          </div>

          {/* Libraries Card Grid */}
          {!ready ? (
            <SkeletonRows rows={4} />
          ) : libraries.length === 0 ? (
            <div className="py-12">
              <EmptyState
                icon={BookOpen}
                title="No libraries yet"
                hint={
                  canCreate
                    ? "Create a library to upload PDFs, Office docs, and Markdown notes that your team and agents can search with citations."
                    : "No libraries available yet. Ask an organization admin to create or share a library."
                }
                action={
                  canCreate ? (
                    <Button type="button" size="sm" onClick={() => setCreateOpen(true)} className="text-sm">
                      <Plus className="size-4" />
                      New Library
                    </Button>
                  ) : undefined
                }
              />
            </div>
          ) : filteredLibraries.length === 0 ? (
            <div className="py-10">
              <EmptyState
                icon={BookOpen}
                title="No matching libraries"
                hint={canCreate ? "Try another filter or create a new library." : "Try another filter or search term."}
              />
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
              {filteredLibraries.map((lib) => {
                const isMine = lib.owner_user_id === me?.id;
                return (
                  <button
                    key={lib.id}
                    type="button"
                    onClick={() => onNavigate({ libraryId: lib.id })}
                    className="group flex min-w-0 flex-col justify-between gap-4 rounded-xl border border-border bg-card p-5 text-left transition-all hover:border-foreground/25 hover:shadow-xs focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                  >
                    <div className="min-w-0 space-y-2.5">
                      <div className="flex flex-wrap items-start justify-between gap-2">
                        <div className="flex min-w-0 flex-1 items-center gap-2.5">
                          <span className="flex size-8 shrink-0 items-center justify-center rounded-lg border border-border bg-muted/50 text-foreground">
                            <BookOpen className="size-4" />
                          </span>
                          <h3 className="truncate text-base font-semibold text-foreground">{lib.name}</h3>
                        </div>
                        <VisibilityBadge library={lib} isMine={isMine} />
                      </div>

                      {lib.description ? (
                        <p className="line-clamp-2 text-sm text-muted-foreground">{lib.description}</p>
                      ) : (
                        <p className="text-sm italic text-muted-foreground/60">No description</p>
                      )}
                    </div>

                    <div className="space-y-2 pt-1">
                      {(lib.indexing_count > 0 || lib.failed_count > 0) && (
                        <div className="flex flex-wrap items-center gap-1.5">
                          {lib.indexing_count > 0 && (
                            <span className="inline-flex items-center gap-1.5 rounded-full border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-2xs font-medium text-amber-700 dark:text-amber-300">
                              <span className="size-1.5 animate-pulse rounded-full bg-amber-500" />
                              {lib.indexing_count} indexing
                            </span>
                          )}
                          {lib.failed_count > 0 && (
                            <span className="inline-flex items-center gap-1 rounded-full border border-destructive/40 bg-destructive/10 px-2 py-0.5 text-2xs font-medium text-destructive">
                              <AlertCircle className="size-3" />
                              {lib.failed_count} failed
                            </span>
                          )}
                        </div>
                      )}

                      <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border/70 pt-3 text-xs text-muted-foreground">
                        <span>
                          {count(lib.document_count, "doc")} · {formatBytes(lib.total_size_bytes)}
                        </span>
                        <span>{relativeTime(lib.updated_at)}</span>
                      </div>
                    </div>
                  </button>
                );
              })}
            </div>
          )}
        </div>
      </div>

      {canCreate && <LibraryFormDialog open={createOpen} onOpenChange={setCreateOpen} onSubmit={handleCreate} />}
    </div>
  );
}

// --- Workspace View (/libraries/<libraryId>...) ---

function LibraryWorkspace({ route, onNavigate }: { route: LibrariesRoute; onNavigate: Navigate }) {
  const libraryId = route.libraryId!;
  const eventVersion = useLibraryEventVersion(libraryId);

  const [detail, setDetail] = useState<LibraryDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const [expandedFolders, setExpandedFolders] = useState<Record<string, boolean>>({});
  const [filterText, setFilterText] = useState("");
  const debouncedFilter = useDebounced(filterText.trim(), 300);
  const [inLibHits, setInLibHits] = useState<SearchHit[] | null>(null);
  const [inLibSearching, setInLibSearching] = useState(false);

  // Dialog states
  const [shareOpen, setShareOpen] = useState(false);
  const [editLibraryOpen, setEditLibraryOpen] = useState(false);
  const [deleteLibraryOpen, setDeleteLibraryOpen] = useState(false);
  const [deletingLibrary, setDeletingLibrary] = useState(false);
  const [newMarkdownOpen, setNewMarkdownOpen] = useState(false);
  const [newFolderParentId, setNewFolderParentId] = useState<string | null | undefined>(undefined);
  const [renamingFolder, setRenamingFolder] = useState<LibraryFolder | null>(null);
  const [deletingFolder, setDeletingFolder] = useState<LibraryFolder | null>(null);

  // Upload & Drag-and-Drop states
  const [isDragging, setIsDragging] = useState(false);
  const dragDepthRef = useRef(0);
  const [uploadProgress, setUploadProgress] = useState<{ done: number; total: number; current: string } | null>(null);

  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const folderInputRef = useRef<HTMLInputElement | null>(null);

  // Set webkitdirectory imperatively on the hidden folder input.
  useEffect(() => {
    const el = folderInputRef.current;
    if (el) {
      el.setAttribute("webkitdirectory", "");
      el.setAttribute("directory", "");
    }
  }, []);

  const fetchWorkspace = useCallback(async () => {
    try {
      const res = await getLibrary(libraryId);
      setDetail(res);
      setError(null);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not load library.");
    } finally {
      setLoading(false);
    }
  }, [libraryId]);

  useEffect(() => {
    setLoading(true);
    setDetail(null);
    setFilterText("");
    setInLibHits(null);
    void fetchWorkspace();
  }, [fetchWorkspace]);

  // Live refresh on WebSocket library_event.
  useEffect(() => {
    if (eventVersion === 0) return;
    void fetchWorkspace();
  }, [eventVersion, fetchWorkspace]);

  // In-library RAG search when sidebar filter has >= 2 characters.
  useEffect(() => {
    if (debouncedFilter.length < 2) {
      setInLibHits(null);
      setInLibSearching(false);
      return;
    }
    let dead = false;
    setInLibSearching(true);
    searchLibraries({ query: debouncedFilter, library_ids: [libraryId], limit: 8 })
      .then((res) => {
        if (!dead) setInLibHits(res.hits);
      })
      .catch(() => {
        if (!dead) setInLibHits(null);
      })
      .finally(() => {
        if (!dead) setInLibSearching(false);
      });
    return () => {
      dead = true;
    };
  }, [debouncedFilter, libraryId]);

  const folders = detail?.folders ?? [];
  const documents = detail?.documents ?? [];
  const library = detail?.library ?? null;

  const folderById = useMemo(() => {
    const map = new Map<string, LibraryFolder>();
    for (const f of folders) map.set(f.id, f);
    return map;
  }, [folders]);

  const activeDoc = useMemo(
    () => (route.docId ? (documents.find((d) => d.id === route.docId) ?? null) : null),
    [documents, route.docId],
  );

  // Effective folder context (for breadcrumbs and uploading into the right place).
  const activeFolderId = route.folderId ?? activeDoc?.folder_id ?? null;

  const buildFolderPath = useCallback(
    (folderId: string | null): { id: string; name: string }[] => {
      const chain: { id: string; name: string }[] = [];
      let cursor = folderId;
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

  // Compute which folders have matching descendants when filtering.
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
    for (const d of documents) {
      if (`${d.title} ${d.filename}`.toLowerCase().includes(needle)) markAncestors(d.folder_id);
    }
    return set;
  }, [needle, folders, documents, folderById]);

  const childrenFolders = useCallback(
    (parentId: string | null) =>
      folders
        .filter((f) => (f.parent_id ?? null) === parentId)
        .filter((f) => !matchingFolderIds || matchingFolderIds.has(f.id))
        .sort((a, b) => a.name.localeCompare(b.name)),
    [folders, matchingFolderIds],
  );

  const childrenDocs = useCallback(
    (folderId: string | null) =>
      documents
        .filter((d) => (d.folder_id ?? null) === folderId)
        .filter((d) => !needle || `${d.title} ${d.filename}`.toLowerCase().includes(needle))
        .sort((a, b) => a.title.localeCompare(b.title)),
    [documents, needle],
  );

  // Upload batch helper
  const uploadItems = async (items: DroppedFileItem[], targetFolderId: string | null) => {
    if (!library?.can_edit || items.length === 0) return;
    setUploadProgress({ done: 0, total: items.length, current: items[0].file.name });
    let succeeded = 0;
    let lastDocId: string | null = null;

    for (let i = 0; i < items.length; i++) {
      const item = items[i];
      setUploadProgress({ done: i, total: items.length, current: item.file.name });
      try {
        const uploaded = await uploadLibraryDocument(libraryId, item.file, {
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
        onNavigate({ libraryId, docId: lastDocId });
      }
    }
  };

  const handleDragEnter = (e: DragEvent<HTMLDivElement>) => {
    if (!library?.can_edit) return;
    e.preventDefault();
    dragDepthRef.current++;
    if (e.dataTransfer.types.includes("Files")) {
      setIsDragging(true);
    }
  };

  const handleDragOver = (e: DragEvent<HTMLDivElement>) => {
    if (!library?.can_edit) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = "copy";
  };

  const handleDragLeave = (e: DragEvent<HTMLDivElement>) => {
    if (!library?.can_edit) return;
    e.preventDefault();
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
    if (dragDepthRef.current === 0) setIsDragging(false);
  };

  const handleDrop = async (e: DragEvent<HTMLDivElement>) => {
    if (!library?.can_edit) return;
    e.preventDefault();
    dragDepthRef.current = 0;
    setIsDragging(false);
    const items = await extractDroppedFiles(e.dataTransfer);
    if (items.length > 0) {
      await uploadItems(items, activeFolderId);
    }
  };

  const handleCreateMarkdown = async (title: string) => {
    const doc = await createLibraryMarkdown(libraryId, {
      title,
      folder_id: activeFolderId,
      content: `# ${title}\n\n`,
    });
    await fetchWorkspace();
    onNavigate({ libraryId, docId: doc.id, mode: "edit" });
  };

  const handleUpdateLibrary = async (values: { name: string; description: string; visibility: LibraryVisibility }) => {
    await updateLibrary(libraryId, values);
    await fetchWorkspace();
    toast.success("Library updated");
  };

  const handleDeleteLibrary = async () => {
    setDeletingLibrary(true);
    try {
      await deleteLibrary(libraryId);
      setDeleteLibraryOpen(false);
      toast.success("Library deleted");
      onNavigate(LIBRARIES_HOME, { replace: true });
    } catch (err: unknown) {
      toast.error("Could not delete library", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeletingLibrary(false);
    }
  };

  const handleCreateFolder = async (name: string) => {
    const folder = await createLibraryFolder(libraryId, {
      name,
      parent_id: newFolderParentId ?? null,
    });
    await fetchWorkspace();
    if (folder.parent_id) {
      setExpandedFolders((prev) => ({ ...prev, [folder.parent_id!]: true }));
    }
    onNavigate({ libraryId, folderId: folder.id });
    toast.success("Folder created");
  };

  const handleRenameFolder = async (name: string) => {
    if (!renamingFolder) return;
    await updateLibraryFolder(libraryId, renamingFolder.id, { name });
    await fetchWorkspace();
    toast.success("Folder renamed");
  };

  const handleDeleteFolder = async () => {
    if (!deletingFolder) return;
    try {
      await deleteLibraryFolder(libraryId, deletingFolder.id);
      const wasActive = route.folderId === deletingFolder.id;
      setDeletingFolder(null);
      await fetchWorkspace();
      if (wasActive) onNavigate({ libraryId }, { replace: true });
      toast.success("Folder deleted");
    } catch (err: unknown) {
      toast.error("Could not delete folder", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const renderTree = (parentId: string | null, depth = 0) => {
    const subFolders = childrenFolders(parentId);
    const docs = childrenDocs(parentId);

    return (
      <div className="space-y-0.5">
        {subFolders.map((folder) => {
          const isExpanded = Boolean(needle) || Boolean(expandedFolders[folder.id]);
          const isSelected = route.folderId === folder.id && !route.docId;
          return (
            <div key={folder.id}>
              <div
                style={{ paddingLeft: `${depth * 14 + 8}px` }}
                className={`group flex items-center gap-1 rounded-md pr-1.5 py-1.5 text-sm transition-colors ${
                  isSelected
                    ? "bg-sidebar-accent font-medium text-foreground"
                    : "text-foreground/85 hover:bg-sidebar-accent/60 hover:text-foreground"
                }`}
              >
                <button
                  type="button"
                  aria-label={isExpanded ? "Collapse folder" : "Expand folder"}
                  onClick={() => setExpandedFolders((prev) => ({ ...prev, [folder.id]: !prev[folder.id] }))}
                  className="flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:text-foreground"
                >
                  {isExpanded ? <ChevronDown className="size-3.5" /> : <ChevronRight className="size-3.5" />}
                </button>
                <button
                  type="button"
                  onClick={() => {
                    setExpandedFolders((prev) => ({ ...prev, [folder.id]: true }));
                    onNavigate({ libraryId, folderId: folder.id });
                  }}
                  className="flex min-w-0 flex-1 items-center gap-1.5 text-left"
                >
                  {isExpanded ? (
                    <FolderOpen className="size-3.5 shrink-0 text-muted-foreground" />
                  ) : (
                    <Folder className="size-3.5 shrink-0 text-muted-foreground" />
                  )}
                  <span className="truncate text-sm">{folder.name}</span>
                </button>

                {library?.can_edit && (
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <button
                        type="button"
                        aria-label={`Folder actions for ${folder.name}`}
                        className="flex size-6 shrink-0 items-center justify-center rounded text-muted-foreground opacity-100 transition-opacity hover:bg-accent hover:text-foreground focus-visible:opacity-100 pointer-coarse:size-8 md:opacity-0 md:group-hover:opacity-100"
                      >
                        <MoreHorizontal className="size-3.5" />
                      </button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent align="end">
                      <DropdownMenuItem onSelect={() => setNewFolderParentId(folder.id)} className="text-sm">
                        <FolderPlus className="size-3.5" />
                        New subfolder
                      </DropdownMenuItem>
                      <DropdownMenuItem onSelect={() => setRenamingFolder(folder)} className="text-sm">
                        <Pencil className="size-3.5" />
                        Rename
                      </DropdownMenuItem>
                      <DropdownMenuSeparator />
                      <DropdownMenuItem
                        onSelect={() => setDeletingFolder(folder)}
                        className="text-sm text-destructive focus:text-destructive"
                      >
                        <Trash2 className="size-3.5" />
                        Delete folder
                      </DropdownMenuItem>
                    </DropdownMenuContent>
                  </DropdownMenu>
                )}
              </div>

              {isExpanded && renderTree(folder.id, depth + 1)}
            </div>
          );
        })}

        {docs.map((doc) => {
          const isSelected = route.docId === doc.id;
          return (
            <button
              key={doc.id}
              type="button"
              style={{ paddingLeft: `${depth * 14 + 28}px` }}
              onClick={() => onNavigate({ libraryId, docId: doc.id })}
              className={`flex w-full items-center gap-2 rounded-md pr-2.5 py-1.5 text-left text-sm transition-colors ${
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

  if (loading) {
    return (
      <div className="flex h-full min-h-0 flex-1 items-center justify-center gap-2 text-sm text-muted-foreground">
        <Loader2 className="size-4 animate-spin" />
        Loading library…
      </div>
    );
  }

  if (error || !detail || !library) {
    return (
      <div className="flex h-full min-h-0 flex-1 flex-col items-center justify-center gap-3 p-8 text-center">
        <AlertCircle className="size-6 text-destructive" />
        <p className="text-base font-semibold text-foreground">Library not found</p>
        <p className="max-w-sm text-sm text-muted-foreground">
          {error ?? "This library may have been deleted or you may no longer have access."}
        </p>
        <Button type="button" variant="outline" size="sm" onClick={() => onNavigate(LIBRARIES_HOME, { replace: true })}>
          <ArrowLeft className="size-4" />
          All libraries
        </Button>
      </div>
    );
  }

  const hasOpenDoc = route.docId != null;
  const currentFolder = route.folderId ? (folderById.get(route.folderId) ?? null) : null;
  const overviewFolders = childrenFolders(route.folderId ?? null);
  const overviewDocs = childrenDocs(route.folderId ?? null);
  const overviewBreadcrumbs = buildFolderPath(route.folderId ?? null);

  return (
    <div
      className="relative flex h-full min-h-0 flex-1 overflow-hidden bg-background"
      onDragEnter={handleDragEnter}
      onDragOver={handleDragOver}
      onDragLeave={handleDragLeave}
      onDrop={(e) => void handleDrop(e)}
    >
      {/* Hidden file & folder upload inputs */}
      <input
        ref={fileInputRef}
        type="file"
        multiple
        className="hidden"
        onChange={(e) => {
          const files = Array.from(e.target.files ?? []).map((file) => ({ file }));
          e.target.value = "";
          if (files.length > 0) void uploadItems(files, activeFolderId);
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
          if (files.length > 0) void uploadItems(files, activeFolderId);
        }}
      />

      {/* Full-workspace Drag & Drop Overlay */}
      {isDragging && library.can_edit && (
        <div className="pointer-events-none absolute inset-0 z-40 flex items-center justify-center bg-background/85 p-6 backdrop-blur-xs">
          <div className="flex max-w-md flex-col items-center gap-3 rounded-2xl border-2 border-dashed border-primary bg-card px-10 py-8 text-center shadow-md">
            <div className="flex size-12 items-center justify-center rounded-full bg-primary/10 text-primary">
              <Upload className="size-6" />
            </div>
            <div className="text-base font-semibold text-foreground">Drop files or folders to upload</div>
            <p className="text-sm text-muted-foreground">
              {currentFolder
                ? `Uploading into “${currentFolder.name}”. Folder structure will be preserved.`
                : `Uploading into “${library.name}”. Folder structure will be preserved.`}
            </p>
          </div>
        </div>
      )}

      {/* Left Sidebar (full-width master list on mobile when no doc is open; fixed split sidebar on md+) */}
      <aside
        className={
          hasOpenDoc
            ? "hidden min-h-0 flex-col bg-sidebar/40 md:flex md:w-72 md:shrink-0 md:border-r md:border-border"
            : "flex min-h-0 w-full flex-col bg-sidebar/40 md:w-72 md:shrink-0 md:border-r md:border-border"
        }
      >
        {/* Back + Library Identity */}
        <div className="shrink-0 space-y-3 border-b border-border px-3.5 py-3">
          <div className="flex items-center justify-between gap-2">
            <button
              type="button"
              onClick={() => onNavigate(LIBRARIES_HOME)}
              className="inline-flex items-center gap-1.5 text-xs font-medium text-muted-foreground transition-colors hover:text-foreground"
            >
              <ArrowLeft className="size-3.5" />
              Libraries
            </button>

            <div className="flex items-center gap-1">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="h-7 gap-1 px-2 text-xs"
                onClick={() => setShareOpen(true)}
              >
                <Share2 className="size-3.5" />
                Share
              </Button>
              {(library.can_edit || library.can_delete) && (
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      className="size-7 pointer-coarse:size-10"
                      aria-label="Library options"
                    >
                      <MoreHorizontal className="size-4" />
                    </Button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="end">
                    {library.can_edit && (
                      <>
                        <DropdownMenuItem onSelect={() => setEditLibraryOpen(true)} className="text-sm">
                          <Pencil className="size-3.5" />
                          Edit library
                        </DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => setNewFolderParentId(activeFolderId)} className="text-sm">
                          <FolderPlus className="size-3.5" />
                          New folder
                        </DropdownMenuItem>
                      </>
                    )}
                    {library.can_delete && (
                      <>
                        {library.can_edit && <DropdownMenuSeparator />}
                        <DropdownMenuItem
                          onSelect={() => setDeleteLibraryOpen(true)}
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
            </div>
          </div>

          <button type="button" onClick={() => onNavigate({ libraryId })} className="block w-full text-left">
            <h2 className="truncate text-base font-semibold text-foreground">{library.name}</h2>
            {library.description && (
              <p className="mt-0.5 line-clamp-2 text-xs text-muted-foreground">{library.description}</p>
            )}
            <p className="mt-1 text-xs text-muted-foreground md:hidden">
              {count(folders.length, "folder")} · {count(documents.length, "doc")} ·{" "}
              {formatBytes(library.total_size_bytes)}
            </p>
          </button>

          {/* Filter / In-Library RAG Search Input */}
          <div className="relative">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
            <Input
              type="search"
              aria-label="Filter or search library"
              placeholder="Filter or search…"
              value={filterText}
              onChange={(e) => setFilterText(e.target.value)}
              className="h-8 bg-background pl-8 pr-7 text-xs"
            />
            {filterText && (
              <button
                type="button"
                aria-label="Clear filter"
                onClick={() => setFilterText("")}
                className="absolute right-2 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
              >
                <X className="size-3" />
              </button>
            )}
          </div>

          {/* Editor Quick Actions */}
          {library.can_edit && (
            <div className="flex flex-wrap items-center gap-1.5">
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-8 flex-1 gap-1 px-2 text-xs md:h-7"
                onClick={() => setNewMarkdownOpen(true)}
              >
                <FilePlus2 className="size-3.5 shrink-0" />
                <span>Markdown</span>
              </Button>
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-8 flex-1 gap-1 px-2 text-xs md:h-7"
                onClick={() => fileInputRef.current?.click()}
              >
                <Upload className="size-3.5 shrink-0" />
                <span>Upload</span>
              </Button>
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-8 flex-1 gap-1 px-2 text-xs md:hidden"
                onClick={() => setNewFolderParentId(activeFolderId)}
              >
                <FolderPlus className="size-3.5 shrink-0" />
                <span>Folder</span>
              </Button>
              <Button
                type="button"
                variant="outline"
                size="icon"
                className="size-8 shrink-0 pointer-coarse:size-10 md:size-7"
                title="Upload folder"
                aria-label="Upload folder"
                onClick={() => folderInputRef.current?.click()}
              >
                <FolderUp className="size-3.5" />
              </Button>
            </div>
          )}

          {/* Upload Progress Banner */}
          {uploadProgress && (
            <div className="rounded-lg border border-border bg-background px-2.5 py-2 text-xs">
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

        {/* Folder & Document Tree + In-Library Search Hits */}
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-2 py-2.5">
          {folders.length === 0 && documents.length === 0 ? (
            <div className="px-3 py-8 text-center text-xs text-muted-foreground">
              No files yet. Drop files here or use the buttons above.
            </div>
          ) : (
            renderTree(null)
          )}

          {/* In-Library Semantic/Keyword Passages */}
          {debouncedFilter.length >= 2 && (
            <div className="mt-4 border-t border-border pt-3">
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
                          libraryId,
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
      </aside>

      {/* Main Canvas (full-width detail on mobile when doc is open; hidden on mobile when browsing tree) */}
      <main
        className={
          hasOpenDoc
            ? "flex min-h-0 min-w-0 flex-1 flex-col bg-background"
            : "hidden min-h-0 min-w-0 flex-col bg-background md:flex md:flex-1"
        }
      >
        {route.docId ? (
          <DocumentViewer
            libraryId={libraryId}
            libraryName={detail?.library.name ?? ""}
            docId={route.docId}
            folderPath={buildFolderPath(activeDoc?.folder_id ?? null)}
            versionId={route.versionId}
            mode={route.mode}
            chunk={route.chunk}
            page={route.page}
            onBack={() => onNavigate({ libraryId, folderId: route.folderId ?? null })}
            onNavigate={onNavigate}
            onDeleted={() => void fetchWorkspace()}
            onUpdated={() => void fetchWorkspace()}
          />
        ) : (
          /* Folder Overview / Empty Drop State */
          <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-6 py-6 sm:px-8">
            <div className="mx-auto max-w-4xl space-y-6">
              {/* Folder Header & Breadcrumbs */}
              <div className="flex flex-wrap items-start justify-between gap-4 border-b border-border pb-4">
                <div className="min-w-0 space-y-1">
                  {overviewBreadcrumbs.length > 0 && (
                    <nav
                      aria-label="Breadcrumb"
                      className="flex flex-wrap items-center gap-1 text-xs text-muted-foreground"
                    >
                      <button
                        type="button"
                        onClick={() => onNavigate({ libraryId })}
                        className="transition-colors hover:text-foreground"
                      >
                        {library.name}
                      </button>
                      {overviewBreadcrumbs.map((b, idx) => (
                        <span key={b.id} className="inline-flex items-center gap-1">
                          <ChevronRight className="size-3" />
                          {idx === overviewBreadcrumbs.length - 1 ? (
                            <span className="text-foreground">{b.name}</span>
                          ) : (
                            <button
                              type="button"
                              onClick={() => onNavigate({ libraryId, folderId: b.id })}
                              className="transition-colors hover:text-foreground"
                            >
                              {b.name}
                            </button>
                          )}
                        </span>
                      ))}
                    </nav>
                  )}
                  <h1 className="truncate text-xl font-semibold tracking-tight text-foreground">
                    {currentFolder ? currentFolder.name : library.name}
                  </h1>
                  <p className="text-xs text-muted-foreground">
                    {count(overviewFolders.length, "folder")} · {count(overviewDocs.length, "document")}
                    {!currentFolder && ` · ${formatBytes(library.total_size_bytes)} total`}
                  </p>
                </div>

                {library.can_edit && (
                  <div className="flex shrink-0 flex-wrap items-center gap-2">
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="text-sm"
                      onClick={() => setNewFolderParentId(route.folderId ?? null)}
                    >
                      <FolderPlus className="size-3.5" />
                      New folder
                    </Button>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="text-sm"
                      onClick={() => setNewMarkdownOpen(true)}
                    >
                      <FilePlus2 className="size-3.5" />
                      New Markdown
                    </Button>
                    <Button type="button" size="sm" className="text-sm" onClick={() => fileInputRef.current?.click()}>
                      <Upload className="size-3.5" />
                      Upload files
                    </Button>
                  </div>
                )}
              </div>

              {/* Empty Drop-to-Upload Zone */}
              {overviewFolders.length === 0 && overviewDocs.length === 0 ? (
                <div className="flex flex-col items-center justify-center rounded-2xl border border-dashed border-border bg-muted/15 px-6 py-16 text-center">
                  <div className="mb-3 flex size-11 items-center justify-center rounded-xl border border-border bg-background text-muted-foreground">
                    <Upload className="size-5" />
                  </div>
                  <h2 className="text-base font-semibold text-foreground">
                    {currentFolder ? "This folder is empty" : "Drop files or folders here"}
                  </h2>
                  <p className="mt-1 max-w-md text-sm text-muted-foreground">
                    Upload PDFs, Word documents, spreadsheets, slides, images, or write Markdown directly. Everything is
                    automatically indexed for hybrid search.
                  </p>
                  {library.can_edit && (
                    <div className="mt-5 flex flex-wrap items-center justify-center gap-2">
                      <Button type="button" size="sm" className="text-sm" onClick={() => fileInputRef.current?.click()}>
                        <Upload className="size-3.5" />
                        Upload files
                      </Button>
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        className="text-sm"
                        onClick={() => folderInputRef.current?.click()}
                      >
                        <FolderUp className="size-3.5" />
                        Upload folder
                      </Button>
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        className="text-sm"
                        onClick={() => setNewMarkdownOpen(true)}
                      >
                        <FilePlus2 className="size-3.5" />
                        New Markdown
                      </Button>
                    </div>
                  )}
                </div>
              ) : (
                <div className="space-y-6">
                  {/* Subfolders Grid */}
                  {overviewFolders.length > 0 && (
                    <section className="space-y-2.5">
                      <h2 className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Folders</h2>
                      <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
                        {overviewFolders.map((folder) => (
                          <button
                            key={folder.id}
                            type="button"
                            onClick={() => {
                              setExpandedFolders((prev) => ({ ...prev, [folder.id]: true }));
                              onNavigate({ libraryId, folderId: folder.id });
                            }}
                            className="flex items-center gap-2.5 rounded-xl border border-border bg-card px-3.5 py-3 text-left transition-colors hover:border-foreground/25 hover:bg-accent/40"
                          >
                            <Folder className="size-4 shrink-0 text-muted-foreground" />
                            <span className="truncate text-sm font-medium text-foreground">{folder.name}</span>
                          </button>
                        ))}
                      </div>
                    </section>
                  )}

                  {/* Documents List */}
                  {overviewDocs.length > 0 && (
                    <section className="space-y-2.5">
                      <h2 className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Documents</h2>
                      <div className="divide-y divide-border overflow-hidden rounded-xl border border-border bg-card">
                        {overviewDocs.map((doc) => (
                          <button
                            key={doc.id}
                            type="button"
                            onClick={() => onNavigate({ libraryId, docId: doc.id })}
                            className="flex w-full items-center justify-between gap-3 px-4 py-3 text-left transition-colors hover:bg-accent/40"
                          >
                            <div className="flex min-w-0 flex-1 items-center gap-3">
                              <DocTypeIcon doc={doc} className="size-4" />
                              <div className="min-w-0 flex-1">
                                <div className="flex items-center gap-2">
                                  <span className="truncate text-sm font-medium text-foreground">{doc.title}</span>
                                  <Badge
                                    variant="outline"
                                    className="shrink-0 text-3xs uppercase text-muted-foreground"
                                  >
                                    {fileExtBadgeLabel(doc)}
                                  </Badge>
                                </div>
                                <div className="mt-0.5 flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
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
                              <span className="hidden text-xs text-muted-foreground sm:inline">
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
        )}
      </main>

      {/* Modals */}
      <LibraryShareDialog
        open={shareOpen}
        onOpenChange={setShareOpen}
        libraryId={libraryId}
        libraryName={library.name}
        onSaved={() => void fetchWorkspace()}
      />

      <LibraryFormDialog
        open={editLibraryOpen}
        onOpenChange={setEditLibraryOpen}
        initial={{
          name: library.name,
          description: library.description,
          visibility: library.visibility,
        }}
        onSubmit={handleUpdateLibrary}
      />

      <NewMarkdownDialog
        open={newMarkdownOpen}
        onOpenChange={setNewMarkdownOpen}
        folderName={currentFolder?.name ?? null}
        onCreate={handleCreateMarkdown}
      />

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

      <AlertDialog open={deletingFolder !== null} onOpenChange={(open) => !open && setDeletingFolder(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete folder “{deletingFolder?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This deletes the folder and any subfolders or documents inside it.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              onClick={(e) => {
                e.preventDefault();
                void handleDeleteFolder();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              Delete folder
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={deleteLibraryOpen} onOpenChange={setDeleteLibraryOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete library “{library.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently removes the library, all folders, documents, versions, and search index entries.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingLibrary}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deletingLibrary}
              onClick={(e) => {
                e.preventDefault();
                void handleDeleteLibrary();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deletingLibrary && <Loader2 className="size-3.5 animate-spin" />}
              Delete library
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

// --- Public Entrypoint ---

export function LibrariesPage({ route, onNavigate }: { route: LibrariesRoute; onNavigate: Navigate }) {
  if (route.libraryId === null) {
    return <LibrariesIndex route={route} onNavigate={onNavigate} />;
  }
  return <LibraryWorkspace route={route} onNavigate={onNavigate} />;
}
