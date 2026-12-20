// Full document viewer for any Library document: Markdown (with inline edit
// mode), PDF (Original PDF + Extracted Markdown toggle), Images, CSV/TSV
// tables, Code/Text, and Office files (clean metadata strip + converted
// Markdown), with version history, restore, live indexing status, and cited
// chunk highlighting.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import Markdown from "react-markdown";
import { toast } from "sonner";
import {
  AlertCircle,
  ArrowLeft,
  Bookmark,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Copy,
  Download,
  FileCode2,
  FileText,
  History,
  Image as ImageIcon,
  Layers,
  Link2,
  Loader2,
  Pencil,
  RefreshCw,
  RotateCcw,
  Table2,
  Trash2,
  Upload,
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
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { Input } from "@guild/ui/components/input";
import {
  deleteLibraryDocument,
  downloadLibraryOriginal,
  fetchLibraryOriginalBlob,
  getLibraryDocument,
  getLibraryDocumentMarkdown,
  listLibraryDocumentChunks,
  reindexLibraryDocument,
  replaceLibraryDocument,
  restoreLibraryDocumentVersion,
  saveLibraryMarkdown,
  updateLibraryDocument,
  type DocumentDetail,
  type LibraryChunk,
  type LibraryDocumentVersion,
} from "../../lib/api/libraries";
import { formatBytes } from "../../lib/format";
import { relativeTime } from "../../lib/relative-time";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, mdComponents } from "../markdown";
import { ChunksInspector } from "./ChunksInspector";
import {
  classifyDocument,
  fileExtBadgeLabel,
  isIndexingStatus,
  normalizedExt,
  parseDelimitedTable,
  statusLabel,
} from "./file-helpers";
import { librariesRoutePath, type LibrariesRoute } from "./libraries-route";
import { useLibraryEventVersion } from "./libraries-store";
import { MarkdownEditor } from "./MarkdownEditor";
import { PdfViewer } from "./PdfViewer";
import { ProgressiveMarkdown } from "./ProgressiveMarkdown";

export interface DocumentViewerProps {
  libraryId: string;
  libraryName?: string;
  docId: string;
  folderPath?: { id: string; name: string }[];
  versionId?: string | null;
  mode?: "view" | "edit";
  chunk?: number | null;
  page?: number | null;
  onBack?: () => void;
  onNavigate: (next: LibrariesRoute, opts?: { replace?: boolean }) => void;
  onDeleted?: () => void;
  onUpdated?: () => void;
}

function StatusPill({
  status,
  chunkCount,
  statusMessage,
  canEdit,
  retrying,
  onRetry,
}: {
  status: DocumentDetail["document"]["status"];
  chunkCount: number;
  statusMessage: string;
  canEdit: boolean;
  retrying: boolean;
  onRetry: () => void;
}) {
  if (isIndexingStatus(status)) {
    return (
      <span className="inline-flex items-center gap-1.5 rounded-full border border-amber-500/30 bg-amber-500/10 px-2.5 py-0.5 text-xs font-medium text-amber-700 dark:text-amber-300">
        <Loader2 className="size-3 animate-spin" />
        {statusLabel(status)}
      </span>
    );
  }
  if (status === "failed") {
    return (
      <span className="inline-flex items-center gap-1.5">
        <span
          title={statusMessage || "Indexing failed"}
          className="inline-flex items-center gap-1 rounded-full border border-destructive/40 bg-destructive/10 px-2.5 py-0.5 text-xs font-medium text-destructive"
        >
          <AlertCircle className="size-3" />
          Failed
        </span>
        {canEdit && (
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={retrying}
            onClick={onRetry}
            className="h-6 gap-1 px-2 text-2xs"
          >
            {retrying ? <Loader2 className="size-3 animate-spin" /> : <RefreshCw className="size-3" />}
            Retry
          </Button>
        )}
      </span>
    );
  }
  return (
    <span className="inline-flex items-center gap-1 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2.5 py-0.5 text-xs font-medium text-emerald-700 dark:text-emerald-400">
      <CheckCircle2 className="size-3" />
      Indexed · {chunkCount} {chunkCount === 1 ? "chunk" : "chunks"}
    </span>
  );
}

function CitedChunkBanner({
  chunk,
  onClear,
  onHighlightOnPdf,
}: {
  chunk: LibraryChunk;
  onClear: () => void;
  onHighlightOnPdf?: () => void;
}) {
  const ref = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    ref.current?.scrollIntoView({ behavior: "smooth", block: "center" });
  }, [chunk.id, chunk.chunk_index]);

  const targetPage = chunk.page_number ?? chunk.bboxes?.[0]?.page ?? null;

  return (
    <div ref={ref} className="mb-6 rounded-xl border border-primary/30 bg-primary/5 p-4 shadow-xs">
      <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-2 text-xs font-medium text-foreground">
          <Bookmark className="size-3.5 text-primary" />
          <span>Cited passage · Chunk #{chunk.chunk_index}</span>
          {chunk.heading_path && <span className="text-muted-foreground">· {chunk.heading_path}</span>}
          {targetPage !== null && (
            <Badge variant="secondary" className="text-2xs">
              Page {targetPage}
            </Badge>
          )}
        </div>
        <div className="flex items-center gap-1.5">
          {onHighlightOnPdf && targetPage !== null && (
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 gap-1 px-2 text-xs"
              onClick={onHighlightOnPdf}
            >
              <FileText className="size-3.5" />
              Highlight on PDF
            </Button>
          )}
          <button
            type="button"
            onClick={onClear}
            aria-label="Clear highlight"
            className="flex size-7 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-accent hover:text-foreground pointer-coarse:size-10"
          >
            <X className="size-3.5" />
          </button>
        </div>
      </div>
      <div
        className={`min-w-0 space-y-2 break-words text-sm leading-relaxed text-foreground [&_pre]:max-w-full [&_pre]:overflow-x-auto ${MD_CLASS} ${MD_TABLE_CLASS}`}
      >
        <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents}>
          {chunk.content}
        </Markdown>
      </div>
    </div>
  );
}

export function DocumentViewer({
  libraryId,
  libraryName,
  docId,
  folderPath = [],
  versionId,
  mode = "view",
  chunk,
  page,
  onBack,
  onNavigate,
  onDeleted,
  onUpdated,
}: DocumentViewerProps) {
  const eventVersion = useLibraryEventVersion(libraryId);

  const [detail, setDetail] = useState<DocumentDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  // Content view toggles
  const [pdfTab, setPdfTab] = useState<"pdf" | "markdown" | "chunks">("pdf");
  const [imageTab, setImageTab] = useState<"image" | "text" | "chunks">("image");
  const [tableTab, setTableTab] = useState<"table" | "raw" | "chunks">("table");
  const [docTab, setDocTab] = useState<"document" | "chunks">("document");

  // Highlight / deep-cited chunk state
  const [fetchedCitedChunk, setFetchedCitedChunk] = useState<LibraryChunk | null>(null);
  const [activeHighlightChunk, setActiveHighlightChunk] = useState<LibraryChunk | null>(null);

  // Binary / raw content state
  const [pdfBytes, setPdfBytes] = useState<ArrayBuffer | null>(null);
  const [pdfLoading, setPdfLoading] = useState(false);
  const [imageUrl, setImageUrl] = useState<string | null>(null);
  const [rawText, setRawText] = useState<string | null>(null);
  const [versionMarkdown, setVersionMarkdown] = useState<string | null>(null);

  // Actions state
  const [editingTitle, setEditingTitle] = useState(false);
  const [titleDraft, setTitleDraft] = useState("");
  const [saving, setSaving] = useState(false);
  const [replacing, setReplacing] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [restoringId, setRestoringId] = useState<string | null>(null);
  const [copiedLink, setCopiedLink] = useState(false);
  const [copiedCode, setCopiedCode] = useState(false);
  const [deleteConfirmOpen, setDeleteConfirmOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const replaceInputRef = useRef<HTMLInputElement | null>(null);

  const fetchDetail = useCallback(async () => {
    try {
      const res = await getLibraryDocument(libraryId, docId);
      setDetail(res);
      setError(null);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not load document.");
    } finally {
      setLoading(false);
    }
  }, [libraryId, docId]);

  useEffect(() => {
    setLoading(true);
    setDetail(null);
    setPdfBytes(null);
    setRawText(null);
    setVersionMarkdown(null);
    setEditingTitle(false);
    setPdfTab("pdf");
    setImageTab("image");
    setTableTab("table");
    setDocTab("document");
    setFetchedCitedChunk(null);
    setActiveHighlightChunk(null);
    void fetchDetail();
  }, [fetchDetail]);

  // Live refresh on WebSocket library_event (conversion / embedding / edits).
  useEffect(() => {
    if (eventVersion === 0) return;
    void fetchDetail();
  }, [eventVersion, fetchDetail]);

  const doc = detail?.document ?? null;
  const kind = useMemo(() => (doc ? classifyDocument(doc) : null), [doc]);

  const activeVersion: LibraryDocumentVersion | null = useMemo(() => {
    if (!detail) return null;
    if (versionId) {
      return detail.versions.find((v) => v.id === versionId || String(v.version_num) === versionId) ?? null;
    }
    return detail.versions.find((v) => v.id === detail.document.current_version_id) ?? detail.versions[0] ?? null;
  }, [detail, versionId]);

  const isHistoricalVersion = Boolean(
    activeVersion && doc?.current_version_id && activeVersion.id !== doc.current_version_id,
  );
  const versionParam = isHistoricalVersion && activeVersion ? String(activeVersion.version_num) : undefined;

  // Fetch historical version markdown if viewing an older version.
  useEffect(() => {
    if (!doc || !isHistoricalVersion || !versionParam) {
      setVersionMarkdown(null);
      return;
    }
    let dead = false;
    getLibraryDocumentMarkdown(libraryId, docId, versionParam)
      .then((text) => {
        if (!dead) setVersionMarkdown(text);
      })
      .catch(() => {
        if (!dead) setVersionMarkdown(null);
      });
    return () => {
      dead = true;
    };
  }, [doc, isHistoricalVersion, versionParam, libraryId, docId]);

  // Fetch PDF original bytes lazily when viewing Original PDF tab.
  useEffect(() => {
    if (!doc || kind !== "pdf" || pdfTab !== "pdf") return;
    let dead = false;
    setPdfLoading(true);
    fetchLibraryOriginalBlob(doc.id, versionParam)
      .then((res) => res.blob.arrayBuffer())
      .then((buf) => {
        if (!dead) setPdfBytes(buf);
      })
      .catch((err: unknown) => {
        if (!dead) {
          toast.error("Could not load PDF", {
            description: err instanceof Error ? err.message : String(err),
          });
        }
      })
      .finally(() => {
        if (!dead) setPdfLoading(false);
      });
    return () => {
      dead = true;
    };
  }, [doc?.id, doc?.current_version_num, kind, pdfTab, versionParam]);

  // Fetch Image original blob as object URL.
  useEffect(() => {
    if (!doc || kind !== "image") {
      setImageUrl(null);
      return;
    }
    let dead = false;
    let objectUrl: string | null = null;
    fetchLibraryOriginalBlob(doc.id, versionParam)
      .then(({ blob }) => {
        if (dead) return;
        objectUrl = URL.createObjectURL(blob);
        setImageUrl(objectUrl);
      })
      .catch(() => {
        if (!dead) setImageUrl(null);
      });
    return () => {
      dead = true;
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [doc?.id, doc?.current_version_num, kind, versionParam]);

  // Fetch raw text for CSV/TSV and Code/Text files.
  useEffect(() => {
    if (!doc || (kind !== "tabular" && kind !== "code")) {
      setRawText(null);
      return;
    }
    let dead = false;
    fetchLibraryOriginalBlob(doc.id, versionParam)
      .then(({ blob }) => blob.text())
      .then((text) => {
        if (!dead) setRawText(text);
      })
      .catch(() => {
        if (!dead) setRawText(null);
      });
    return () => {
      dead = true;
    };
  }, [doc?.id, doc?.current_version_num, kind, versionParam]);

  const previewCitedChunk = useMemo(() => {
    if (chunk === undefined || chunk === null || !detail) return null;
    return detail.chunks_preview.find((c) => c.chunk_index === chunk) ?? null;
  }, [chunk, detail]);

  // If a citation references a chunk outside chunks_preview, fetch that chunk lazily.
  useEffect(() => {
    if (chunk === undefined || chunk === null || !detail || previewCitedChunk) {
      setFetchedCitedChunk(null);
      return;
    }
    let dead = false;
    listLibraryDocumentChunks(libraryId, docId, { offset: chunk, limit: 1 })
      .then((res) => {
        if (dead) return;
        const match = res.chunks.find((c) => c.chunk_index === chunk) ?? res.chunks[0] ?? null;
        setFetchedCitedChunk(match);
      })
      .catch(() => {
        if (!dead) setFetchedCitedChunk(null);
      });
    return () => {
      dead = true;
    };
  }, [chunk, detail, previewCitedChunk, libraryId, docId]);

  const citedChunk = previewCitedChunk ?? fetchedCitedChunk;

  // Keep activeHighlightChunk synced with URL-cited chunk when present.
  useEffect(() => {
    if (citedChunk) {
      setActiveHighlightChunk(citedChunk);
    } else if (chunk === undefined || chunk === null) {
      setActiveHighlightChunk(null);
    }
  }, [citedChunk, chunk]);

  // Auto-switch PDF tab to Original PDF when jumping to a page or bbox-backed chunk,
  // or Extracted Markdown if a chunk is cited without a page/bbox.
  useEffect(() => {
    if (kind !== "pdf") return;
    const hasHighlightPage = Boolean(
      (page && page >= 1) ||
        (citedChunk?.page_number !== null && citedChunk?.page_number !== undefined) ||
        (citedChunk?.bboxes && citedChunk.bboxes.length > 0),
    );
    if (hasHighlightPage) {
      setPdfTab("pdf");
    } else if (chunk !== undefined && chunk !== null) {
      setPdfTab("markdown");
    }
  }, [kind, chunk, page, citedChunk]);

  const displayMarkdown = versionMarkdown ?? detail?.markdown_content ?? "";

  const parsedTable = useMemo(() => {
    if (kind !== "tabular" || !rawText) return null;
    const ext = doc ? normalizedExt(doc) : "csv";
    return parseDelimitedTable(rawText, ext === "tsv" ? "\t" : ",");
  }, [kind, rawText, doc]);

  const commitTitleRename = async () => {
    if (!doc) return;
    const next = titleDraft.trim();
    setEditingTitle(false);
    if (!next || next === doc.title) return;
    try {
      await updateLibraryDocument(libraryId, doc.id, { title: next });
      await fetchDetail();
      onUpdated?.();
      toast.success("Title updated");
    } catch (err: unknown) {
      toast.error("Could not rename document", {
        description: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const handleSaveMarkdown = async (title: string, content: string, note: string) => {
    if (!doc) return;
    setSaving(true);
    try {
      await saveLibraryMarkdown(libraryId, doc.id, { title, content, note });
      await fetchDetail();
      onUpdated?.();
      onNavigate({ libraryId, docId: doc.id }, { replace: true });
      toast.success("Document saved");
    } catch (err: unknown) {
      toast.error("Could not save document", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setSaving(false);
    }
  };

  const handleReplaceFile = async (file: File) => {
    if (!doc) return;
    setReplacing(true);
    try {
      await replaceLibraryDocument(libraryId, doc.id, file);
      await fetchDetail();
      onUpdated?.();
      toast.success("New version uploaded", { description: file.name });
    } catch (err: unknown) {
      toast.error("Could not upload replacement", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setReplacing(false);
    }
  };

  const handleRestoreVersion = async (ver: LibraryDocumentVersion) => {
    if (!doc) return;
    setRestoringId(ver.id);
    try {
      await restoreLibraryDocumentVersion(libraryId, doc.id, ver.id);
      await fetchDetail();
      onUpdated?.();
      onNavigate({ libraryId, docId: doc.id }, { replace: true });
      toast.success(`Restored version v${ver.version_num}`);
    } catch (err: unknown) {
      toast.error("Could not restore version", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setRestoringId(null);
    }
  };

  const handleRetryIndex = async () => {
    if (!doc) return;
    setRetrying(true);
    try {
      await reindexLibraryDocument(libraryId, doc.id);
      await fetchDetail();
      toast.success("Re-indexing queued");
    } catch (err: unknown) {
      toast.error("Could not retry indexing", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setRetrying(false);
    }
  };

  const handleCopyLink = async () => {
    const path = librariesRoutePath({
      libraryId,
      docId,
      versionId: versionId ?? undefined,
      chunk: chunk ?? undefined,
      page: page ?? undefined,
    });
    const url = typeof window !== "undefined" ? `${window.location.origin}${path}` : path;
    try {
      await navigator.clipboard.writeText(url);
      setCopiedLink(true);
      setTimeout(() => setCopiedLink(false), 1800);
    } catch {
      toast.error("Could not copy link");
    }
  };

  const handleDelete = async () => {
    if (!doc) return;
    setDeleting(true);
    try {
      await deleteLibraryDocument(libraryId, doc.id);
      setDeleteConfirmOpen(false);
      toast.success("Document deleted");
      onDeleted?.();
      onNavigate(doc.folder_id ? { libraryId, folderId: doc.folder_id } : { libraryId }, { replace: true });
    } catch (err: unknown) {
      toast.error("Could not delete document", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeleting(false);
    }
  };

  const backBar = onBack ? (
    <div className="flex shrink-0 items-center border-b border-border bg-background px-3 py-2 md:hidden">
      <button
        type="button"
        onClick={onBack}
        className="inline-flex min-w-0 items-center gap-1.5 rounded-md py-1 pr-2 text-sm font-medium text-muted-foreground transition-colors hover:text-foreground"
      >
        <ArrowLeft className="size-4 shrink-0" />
        <span className="truncate">{libraryName || detail?.library_name || "Library"}</span>
      </button>
    </div>
  ) : null;

  if (loading) {
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background">
        {backBar}
        <div className="flex min-h-0 flex-1 items-center justify-center gap-2 text-sm text-muted-foreground">
          <Loader2 className="size-4 animate-spin" />
          Loading document…
        </div>
      </div>
    );
  }

  if (error || !detail || !doc) {
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background">
        {backBar}
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-6 text-center sm:p-8">
          <AlertCircle className="size-6 text-destructive" />
          <p className="text-base font-semibold text-foreground">Document unavailable</p>
          <p className="max-w-sm text-sm text-muted-foreground">{error ?? "This document may have been deleted."}</p>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => (onBack ? onBack() : onNavigate({ libraryId }))}
          >
            Back to library
          </Button>
        </div>
      </div>
    );
  }

  // Inline Markdown editing mode
  if (kind === "markdown" && mode === "edit" && detail.can_edit) {
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background">
        {backBar}
        <MarkdownEditor
          initialTitle={doc.title}
          initialContent={displayMarkdown}
          saving={saving}
          onSave={handleSaveMarkdown}
          onCancel={() => onNavigate({ libraryId, docId: doc.id }, { replace: true })}
        />
      </div>
    );
  }

  const clearCitation = () => {
    setActiveHighlightChunk(null);
    onNavigate({ libraryId, docId: doc.id, versionId: versionId ?? undefined }, { replace: true });
  };

  const handleHighlightPdfChunk = (targetChunk: LibraryChunk) => {
    setActiveHighlightChunk(targetChunk);
    setPdfTab("pdf");
  };

  const activePdfPage = activeHighlightChunk?.page_number ?? activeHighlightChunk?.bboxes?.[0]?.page ?? page;
  const showNonPdfChunksTab = doc.chunk_count > 0;
  const chunksVersionKey = `${doc.current_version_num}-${doc.chunk_count}-${doc.updated_at}`;

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      {/* Hidden replacement file input */}
      <input
        ref={replaceInputRef}
        type="file"
        className="hidden"
        onChange={(e) => {
          const f = e.target.files?.[0];
          e.target.value = "";
          if (f) void handleReplaceFile(f);
        }}
      />

      {/* Mobile Back Bar */}
      {backBar}

      {/* Document Header */}
      <header className="shrink-0 border-b border-border bg-background px-3 py-2.5 sm:px-6 sm:py-4">
        {/* Breadcrumbs */}
        <nav aria-label="Breadcrumb" className="mb-2 flex flex-wrap items-center gap-1 text-xs text-muted-foreground">
          <button
            type="button"
            onClick={() => onNavigate({ libraryId })}
            className="truncate transition-colors hover:text-foreground"
          >
            {libraryName || detail.library_name}
          </button>
          {folderPath.map((folder) => (
            <span key={folder.id} className="inline-flex min-w-0 items-center gap-1">
              <ChevronRight className="size-3 shrink-0" />
              <button
                type="button"
                onClick={() => onNavigate({ libraryId, folderId: folder.id })}
                className="truncate transition-colors hover:text-foreground"
              >
                {folder.name}
              </button>
            </span>
          ))}
          <ChevronRight className="size-3 shrink-0" />
          <span className="truncate text-foreground">{doc.title}</span>
        </nav>

        {/* Title + Actions Row */}
        <div className="flex flex-col gap-2 sm:flex-row sm:items-start sm:justify-between sm:gap-3">
          <div className="min-w-0 flex-1 space-y-2">
            <div className="flex flex-wrap items-center gap-2">
              {editingTitle ? (
                <Input
                  type="text"
                  autoFocus
                  value={titleDraft}
                  onChange={(e) => setTitleDraft(e.target.value)}
                  onBlur={() => void commitTitleRename()}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") void commitTitleRename();
                    if (e.key === "Escape") setEditingTitle(false);
                  }}
                  className="h-8 max-w-md text-base font-semibold"
                />
              ) : (
                <h1 className="min-w-0 truncate text-lg font-semibold tracking-tight text-foreground">{doc.title}</h1>
              )}
              {detail.can_edit && !editingTitle && (
                <button
                  type="button"
                  onClick={() => {
                    setTitleDraft(doc.title);
                    setEditingTitle(true);
                  }}
                  aria-label="Rename document"
                  title="Rename document"
                  className="flex size-7 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-accent hover:text-foreground pointer-coarse:size-10"
                >
                  <Pencil className="size-3.5" />
                </button>
              )}
              <Badge variant="outline" className="text-2xs uppercase tracking-wide text-muted-foreground">
                {fileExtBadgeLabel(doc)}
              </Badge>
            </div>

            {/* Metadata + Version Picker + Indexing Status */}
            <div className="flex flex-wrap items-center gap-2.5 text-xs text-muted-foreground">
              {/* Version Picker */}
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <button
                    type="button"
                    className="inline-flex items-center gap-1 rounded-md border border-border bg-muted/30 px-2 py-0.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                  >
                    <History className="size-3 text-muted-foreground" />v
                    {activeVersion?.version_num ?? doc.current_version_num}
                    <ChevronDown className="size-3 text-muted-foreground" />
                  </button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="start" className="w-72">
                  <DropdownMenuLabel className="text-xs text-muted-foreground">Version history</DropdownMenuLabel>
                  <DropdownMenuSeparator />
                  {detail.versions.map((ver) => {
                    const isCurrent = ver.id === doc.current_version_id;
                    const isSelected = activeVersion?.id === ver.id;
                    return (
                      <DropdownMenuItem
                        key={ver.id}
                        className="flex items-start justify-between gap-2 py-2"
                        onSelect={() => {
                          onNavigate(
                            {
                              libraryId,
                              docId: doc.id,
                              ...(isCurrent ? {} : { versionId: ver.id }),
                            },
                            { replace: true },
                          );
                        }}
                      >
                        <div className="min-w-0 flex-1">
                          <div className="flex items-center gap-1.5 text-sm font-medium text-foreground">
                            <span>v{ver.version_num}</span>
                            {isCurrent && (
                              <Badge variant="secondary" className="text-3xs">
                                Current
                              </Badge>
                            )}
                            {isSelected && <Check className="size-3 text-primary" />}
                          </div>
                          {ver.note && <p className="mt-0.5 truncate text-xs text-muted-foreground">{ver.note}</p>}
                          <p className="mt-0.5 text-2xs text-muted-foreground">
                            {relativeTime(ver.created_at)} · {formatBytes(ver.size_bytes)}
                          </p>
                        </div>
                        {!isCurrent && detail.can_edit && (
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            disabled={restoringId === ver.id}
                            className="h-6 shrink-0 px-2 text-2xs"
                            onClick={(e) => {
                              e.stopPropagation();
                              void handleRestoreVersion(ver);
                            }}
                          >
                            {restoringId === ver.id ? (
                              <Loader2 className="size-3 animate-spin" />
                            ) : (
                              <RotateCcw className="size-3" />
                            )}
                            Restore
                          </Button>
                        )}
                      </DropdownMenuItem>
                    );
                  })}
                </DropdownMenuContent>
              </DropdownMenu>

              <span>{formatBytes(activeVersion?.size_bytes ?? doc.size_bytes)}</span>
              {doc.page_count > 0 && (
                <>
                  <span aria-hidden="true">·</span>
                  <span>
                    {doc.page_count} {doc.page_count === 1 ? "page" : "pages"}
                  </span>
                </>
              )}
              <span aria-hidden="true">·</span>
              <span>Updated {relativeTime(doc.updated_at)}</span>

              <StatusPill
                status={doc.status}
                chunkCount={doc.chunk_count}
                statusMessage={doc.status_message}
                canEdit={detail.can_edit}
                retrying={retrying}
                onRetry={() => void handleRetryIndex()}
              />
            </div>
          </div>

          {/* Action Controls */}
          <div className="flex shrink-0 flex-wrap items-center gap-1.5">
            {detail.can_edit && kind === "markdown" && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="text-sm"
                onClick={() => onNavigate({ libraryId, docId: doc.id, mode: "edit" })}
              >
                <Pencil className="size-3.5" />
                Edit
              </Button>
            )}
            {detail.can_edit && kind !== "markdown" && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="text-sm"
                disabled={replacing}
                onClick={() => replaceInputRef.current?.click()}
              >
                {replacing ? <Loader2 className="size-3.5 animate-spin" /> : <Upload className="size-3.5" />}
                Replace file
              </Button>
            )}
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="text-sm"
              onClick={() =>
                void downloadLibraryOriginal(doc.id, activeVersion?.filename ?? doc.filename, versionParam)
              }
            >
              <Download className="size-3.5" />
              Download
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="size-8 pointer-coarse:size-10"
              title="Copy link"
              aria-label="Copy link"
              onClick={() => void handleCopyLink()}
            >
              {copiedLink ? <Check className="size-4 text-emerald-600" /> : <Link2 className="size-4" />}
            </Button>
            {detail.can_delete && (
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="size-8 text-muted-foreground hover:text-destructive pointer-coarse:size-10"
                title="Delete document"
                aria-label="Delete document"
                onClick={() => setDeleteConfirmOpen(true)}
              >
                <Trash2 className="size-4" />
              </Button>
            )}
          </div>
        </div>

        {/* Historical version notice */}
        {isHistoricalVersion && activeVersion && (
          <div className="mt-3 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-800 dark:text-amber-300">
            <span>
              Viewing historical version <strong>v{activeVersion.version_num}</strong> (
              {relativeTime(activeVersion.created_at)}
              {activeVersion.note ? ` · ${activeVersion.note}` : ""}).
            </span>
            <div className="flex items-center gap-2">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="h-6 px-2 text-xs"
                onClick={() => onNavigate({ libraryId, docId: doc.id }, { replace: true })}
              >
                Latest
              </Button>
              {detail.can_edit && (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={restoringId === activeVersion.id}
                  className="h-6 gap-1 px-2 text-xs"
                  onClick={() => void handleRestoreVersion(activeVersion)}
                >
                  <RotateCcw className="size-3" />
                  Restore this version
                </Button>
              )}
            </div>
          </div>
        )}
      </header>

      {/* Main Content Area by Document Kind */}
      {kind === "pdf" ? (
        <div className="flex min-h-0 flex-1 flex-col">
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/20 px-3 py-2 sm:px-6">
            <div className="inline-flex flex-wrap items-center rounded-md border border-border bg-background p-0.5">
              <button
                type="button"
                onClick={() => setPdfTab("pdf")}
                className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                  pdfTab === "pdf" ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <FileText className="size-3.5" />
                Original PDF
              </button>
              <button
                type="button"
                onClick={() => setPdfTab("markdown")}
                className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                  pdfTab === "markdown" ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <FileCode2 className="size-3.5" />
                Extracted Markdown
              </button>
              <button
                type="button"
                onClick={() => setPdfTab("chunks")}
                className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                  pdfTab === "chunks" ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <Layers className="size-3.5" />
                Chunks ({doc.chunk_count})
              </button>
            </div>
            {pdfTab === "pdf" && activeHighlightChunk ? (
              <div className="flex items-center gap-2 text-xs text-muted-foreground">
                <span>
                  Highlighting chunk #{activeHighlightChunk.chunk_index}
                  {activePdfPage ? ` · Page ${activePdfPage}` : ""}
                </span>
                <button
                  type="button"
                  onClick={() => setActiveHighlightChunk(null)}
                  className="rounded px-1.5 py-0.5 text-2xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                >
                  Clear
                </button>
              </div>
            ) : page && page >= 1 && pdfTab === "pdf" ? (
              <span className="text-xs text-muted-foreground">Jumped to cited page {page}</span>
            ) : null}
          </div>

          {pdfTab === "pdf" ? (
            pdfLoading && !pdfBytes ? (
              <div className="flex min-h-0 flex-1 items-center justify-center gap-2 text-sm text-muted-foreground">
                <Loader2 className="size-4 animate-spin" />
                Loading PDF…
              </div>
            ) : (
              <PdfViewer
                data={pdfBytes}
                initialPage={activePdfPage}
                highlights={activeHighlightChunk?.bboxes}
                filename={doc.filename}
              />
            )
          ) : pdfTab === "chunks" ? (
            <ChunksInspector
              libraryId={libraryId}
              docId={doc.id}
              versionKey={chunksVersionKey}
              totalHint={doc.chunk_count}
              isPdf
              activeChunkIndex={activeHighlightChunk?.chunk_index ?? chunk}
              onHighlightPdfChunk={handleHighlightPdfChunk}
            />
          ) : (
            <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-3 py-5 sm:px-6 sm:py-8">
              <div className="mx-auto min-w-0 max-w-3xl">
                {citedChunk && (
                  <CitedChunkBanner
                    chunk={citedChunk}
                    onClear={clearCitation}
                    onHighlightOnPdf={() => handleHighlightPdfChunk(citedChunk)}
                  />
                )}
                {displayMarkdown ? (
                  <ProgressiveMarkdown content={displayMarkdown} />
                ) : (
                  <p className="text-sm text-muted-foreground">
                    {isIndexingStatus(doc.status)
                      ? "Text extraction is in progress…"
                      : "No extracted Markdown text is available for this PDF."}
                  </p>
                )}
              </div>
            </div>
          )}
        </div>
      ) : kind === "image" ? (
        <div className="flex min-h-0 flex-1 flex-col">
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/20 px-3 py-2 sm:px-6">
            <div className="inline-flex flex-wrap items-center rounded-md border border-border bg-background p-0.5">
              <button
                type="button"
                onClick={() => setImageTab("image")}
                className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                  imageTab === "image" ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <ImageIcon className="size-3.5" />
                Image
              </button>
              <button
                type="button"
                onClick={() => setImageTab("text")}
                className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                  imageTab === "text" ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <FileText className="size-3.5" />
                Extracted Text
              </button>
              {showNonPdfChunksTab && (
                <button
                  type="button"
                  onClick={() => setImageTab("chunks")}
                  className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                    imageTab === "chunks"
                      ? "bg-secondary text-foreground"
                      : "text-muted-foreground hover:text-foreground"
                  }`}
                >
                  <Layers className="size-3.5" />
                  Chunks ({doc.chunk_count})
                </button>
              )}
            </div>
          </div>

          {imageTab === "chunks" && showNonPdfChunksTab ? (
            <ChunksInspector
              libraryId={libraryId}
              docId={doc.id}
              versionKey={chunksVersionKey}
              totalHint={doc.chunk_count}
              isPdf={false}
              activeChunkIndex={chunk}
            />
          ) : (
            <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-3 py-5 sm:px-6 sm:py-8">
              {imageTab === "image" ? (
                <div className="flex min-h-full flex-col items-center justify-center">
                  {imageUrl ? (
                    <img
                      src={imageUrl}
                      alt={doc.title}
                      className="max-h-[75vh] max-w-full rounded-lg border border-border bg-muted/20 object-contain shadow-xs"
                    />
                  ) : (
                    <div className="flex items-center gap-2 text-sm text-muted-foreground">
                      <Loader2 className="size-4 animate-spin" />
                      Loading image…
                    </div>
                  )}
                </div>
              ) : (
                <div className="mx-auto min-w-0 max-w-3xl">
                  {citedChunk && <CitedChunkBanner chunk={citedChunk} onClear={clearCitation} />}
                  {displayMarkdown ? (
                    <ProgressiveMarkdown content={displayMarkdown} />
                  ) : (
                    <p className="text-sm text-muted-foreground">
                      No extracted description available. Configure a Vision model in Control Center → Libraries to
                      caption images automatically.
                    </p>
                  )}
                </div>
              )}
            </div>
          )}
        </div>
      ) : kind === "tabular" ? (
        <div className="flex min-h-0 flex-1 flex-col">
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/20 px-3 py-2 sm:px-6">
            <div className="inline-flex flex-wrap items-center rounded-md border border-border bg-background p-0.5">
              <button
                type="button"
                onClick={() => setTableTab("table")}
                className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                  tableTab === "table" ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <Table2 className="size-3.5" />
                Table
              </button>
              <button
                type="button"
                onClick={() => setTableTab("raw")}
                className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                  tableTab === "raw" ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <FileCode2 className="size-3.5" />
                Raw
              </button>
              {showNonPdfChunksTab && (
                <button
                  type="button"
                  onClick={() => setTableTab("chunks")}
                  className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                    tableTab === "chunks"
                      ? "bg-secondary text-foreground"
                      : "text-muted-foreground hover:text-foreground"
                  }`}
                >
                  <Layers className="size-3.5" />
                  Chunks ({doc.chunk_count})
                </button>
              )}
            </div>
            {tableTab === "table" && parsedTable?.truncated && (
              <span className="text-xs text-muted-foreground">Showing first 500 rows</span>
            )}
          </div>

          {tableTab === "chunks" && showNonPdfChunksTab ? (
            <ChunksInspector
              libraryId={libraryId}
              docId={doc.id}
              versionKey={chunksVersionKey}
              totalHint={doc.chunk_count}
              isPdf={false}
              activeChunkIndex={chunk}
            />
          ) : (
            <div data-scrollable className="min-h-0 flex-1 overflow-auto p-3 sm:p-6">
              {citedChunk && (
                <div className="mx-auto max-w-4xl">
                  <CitedChunkBanner chunk={citedChunk} onClear={clearCitation} />
                </div>
              )}
              {tableTab === "table" && parsedTable && parsedTable.rows.length > 0 ? (
                <div className="overflow-x-auto rounded-lg border border-border bg-card">
                  <table className="w-full border-collapse text-2xs">
                    <thead>
                      <tr className="border-b border-border bg-muted/40">
                        {parsedTable.rows[0].map((cell, i) => (
                          <th key={i} className="whitespace-nowrap px-3 py-2 text-left font-semibold text-foreground">
                            {cell}
                          </th>
                        ))}
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-border">
                      {parsedTable.rows.slice(1).map((row, rIdx) => (
                        <tr key={rIdx} className="hover:bg-muted/20">
                          {row.map((cell, cIdx) => (
                            <td key={cIdx} className="px-3 py-1.5 align-top text-foreground">
                              {cell}
                            </td>
                          ))}
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              ) : rawText !== null ? (
                <pre className="overflow-x-auto rounded-lg border border-border bg-muted/30 p-4 font-mono text-sm leading-relaxed text-foreground">
                  {rawText}
                </pre>
              ) : (
                <div className="flex items-center gap-2 text-sm text-muted-foreground">
                  <Loader2 className="size-4 animate-spin" />
                  Loading file…
                </div>
              )}
            </div>
          )}
        </div>
      ) : (
        /* Code, Office, and Markdown views with sleek Document | Chunks switcher */
        <div className="flex min-h-0 flex-1 flex-col">
          {showNonPdfChunksTab && (
            <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/20 px-3 py-2 sm:px-6">
              <div className="inline-flex items-center rounded-md border border-border bg-background p-0.5">
                <button
                  type="button"
                  onClick={() => setDocTab("document")}
                  className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                    docTab === "document"
                      ? "bg-secondary text-foreground"
                      : "text-muted-foreground hover:text-foreground"
                  }`}
                >
                  <FileText className="size-3.5" />
                  Document
                </button>
                <button
                  type="button"
                  onClick={() => setDocTab("chunks")}
                  className={`inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs font-medium transition-colors ${
                    docTab === "chunks" ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                  }`}
                >
                  <Layers className="size-3.5" />
                  Chunks ({doc.chunk_count})
                </button>
              </div>
            </div>
          )}

          {showNonPdfChunksTab && docTab === "chunks" ? (
            <ChunksInspector
              libraryId={libraryId}
              docId={doc.id}
              versionKey={chunksVersionKey}
              totalHint={doc.chunk_count}
              isPdf={false}
              activeChunkIndex={chunk}
            />
          ) : kind === "code" ? (
            <div data-scrollable className="min-h-0 flex-1 overflow-auto px-3 py-4 sm:px-6 sm:py-6">
              <div className="mx-auto min-w-0 max-w-4xl space-y-4">
                {citedChunk && <CitedChunkBanner chunk={citedChunk} onClear={clearCitation} />}
                <div className="overflow-hidden rounded-xl border border-border bg-card">
                  <div className="flex items-center justify-between gap-2 border-b border-border bg-muted/30 px-4 py-2">
                    <span className="truncate font-mono text-xs text-muted-foreground">{doc.filename}</span>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="h-7 shrink-0 gap-1.5 text-xs"
                      onClick={() => {
                        void navigator.clipboard.writeText(rawText ?? displayMarkdown).then(() => {
                          setCopiedCode(true);
                          setTimeout(() => setCopiedCode(false), 1600);
                        });
                      }}
                    >
                      {copiedCode ? <Check className="size-3.5 text-emerald-600" /> : <Copy className="size-3.5" />}
                      {copiedCode ? "Copied" : "Copy"}
                    </Button>
                  </div>
                  <pre className="overflow-x-auto p-4 font-mono text-sm leading-relaxed text-foreground">
                    {rawText ?? displayMarkdown}
                  </pre>
                </div>
              </div>
            </div>
          ) : kind === "office" ? (
            <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-3 py-4 sm:px-6 sm:py-6">
              <div className="mx-auto min-w-0 max-w-3xl space-y-6">
                {/* Sleek Original File Info Strip */}
                <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border bg-muted/25 px-4 py-3">
                  <div className="flex min-w-0 items-center gap-3">
                    <div className="flex size-9 shrink-0 items-center justify-center rounded-lg border border-border bg-background">
                      <FileText className="size-4 text-muted-foreground" />
                    </div>
                    <div className="min-w-0">
                      <div className="truncate text-sm font-medium text-foreground">
                        {activeVersion?.filename ?? doc.filename}
                      </div>
                      <div className="text-xs text-muted-foreground">
                        v{activeVersion?.version_num ?? doc.current_version_num} ·{" "}
                        {formatBytes(activeVersion?.size_bytes ?? doc.size_bytes)} · Converted preview
                      </div>
                    </div>
                  </div>
                  <div className="flex shrink-0 flex-wrap items-center gap-2">
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="text-sm"
                      onClick={() =>
                        void downloadLibraryOriginal(doc.id, activeVersion?.filename ?? doc.filename, versionParam)
                      }
                    >
                      <Download className="size-3.5" />
                      Download original
                    </Button>
                    {detail.can_edit && (
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        className="text-sm"
                        disabled={replacing}
                        onClick={() => replaceInputRef.current?.click()}
                      >
                        <Upload className="size-3.5" />
                        Replace file
                      </Button>
                    )}
                  </div>
                </div>

                {citedChunk && <CitedChunkBanner chunk={citedChunk} onClear={clearCitation} />}

                {displayMarkdown ? (
                  <ProgressiveMarkdown content={displayMarkdown} />
                ) : (
                  <div className="rounded-xl border border-dashed border-border p-8 text-center">
                    <p className="text-sm text-muted-foreground">
                      {isIndexingStatus(doc.status)
                        ? "Converting document to searchable Markdown…"
                        : doc.status === "failed"
                          ? doc.status_message || "Conversion failed. You can still download the original file above."
                          : "Preview unavailable. Download the original file to view it locally."}
                    </p>
                  </div>
                )}
              </div>
            </div>
          ) : (
            /* Markdown reading view */
            <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-3 py-5 sm:px-6 sm:py-8">
              <div className="mx-auto min-w-0 max-w-3xl">
                {citedChunk && <CitedChunkBanner chunk={citedChunk} onClear={clearCitation} />}
                {displayMarkdown.trim() === "" ? (
                  <div className="rounded-xl border border-dashed border-border p-8 text-center">
                    <p className="text-sm text-muted-foreground">This Markdown document is empty.</p>
                    {detail.can_edit && (
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        className="mt-3 text-sm"
                        onClick={() => onNavigate({ libraryId, docId: doc.id, mode: "edit" })}
                      >
                        <Pencil className="size-3.5" />
                        Start writing
                      </Button>
                    )}
                  </div>
                ) : (
                  <ProgressiveMarkdown content={displayMarkdown} />
                )}
              </div>
            </div>
          )}
        </div>
      )}

      {/* Delete Confirmation Dialog */}
      <AlertDialog open={deleteConfirmOpen} onOpenChange={setDeleteConfirmOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete “{doc.title}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently removes the document, all of its versions, and its search index entries.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void handleDelete();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deleting && <Loader2 className="size-3.5 animate-spin" />}
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
