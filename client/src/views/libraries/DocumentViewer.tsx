// Notion/Confluence-inspired document workspace view:
//   - Single whisper-quiet top bar (h-12): sidebar toggle / mobile back,
//     breadcrumbs, quiet autosave status, Share pill, clickable RAG status pill,
//     and clean ••• overflow menu.
//   - Direct click-to-edit Markdown via lazy-loaded TipTap RichMarkdownEditor
//     with inline borderless title, debounced coalesced autosave (with 409
//     conflict recovery), named checkpoints, raw source toggle, and floating TOC.
//   - First-class viewers for PDF (full-bleed), Office docs, multi-sheet
//     Excel/CSV tables, zoomable Images, and Code/Text.
//   - Slide-over drawers for Version History and RAG & Details (Chunks,
//     Extracted Text, Backlinks & Info).

import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import Markdown from "react-markdown";
import { toast } from "sonner";
import {
  AlertCircle,
  ArrowLeft,
  Bookmark,
  Check,
  ChevronRight,
  ChevronsRight,
  Code2,
  Copy,
  Download,
  FileText,
  History,
  Layers,
  Link2,
  Loader2,
  MoreHorizontal,
  Pencil,
  RefreshCw,
  RotateCcw,
  Save,
  Trash2,
  Upload,
  X,
  ZoomIn,
  ZoomOut,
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
import { Input } from "@guild/ui/components/input";
import {
  deleteLibraryDocument,
  discardLibraryDocumentDraft,
  downloadLibraryOriginal,
  fetchLibraryOriginalBlob,
  getLibraryDocument,
  getLibraryDocumentMarkdown,
  listLibraryDocumentChunks,
  reindexLibraryDocument,
  replaceLibraryDocument,
  restoreLibraryDocumentVersion,
  saveLibraryDocumentDraft,
  saveLibraryMarkdown,
  updateLibraryDocument,
  type DocumentDetail,
  type LibraryChunk,
  type LibraryDocumentVersion,
} from "../../lib/api/libraries";
import { ApiError } from "../../lib/api/request";
import { formatBytes } from "../../lib/format";
import { relativeTime } from "../../lib/relative-time";
import { CHAT_MD_PLUGINS, chatUrlTransform, MD_CLASS, MD_TABLE_CLASS, mdComponents } from "../markdown";
import { AccessIcon } from "./access-pill";
import { RagDetailsDrawer, type RagDrawerTab, VersionHistoryDrawer } from "./DocumentDrawers";
import type { TocHeading, WikiDocItem } from "./editor/RichMarkdownEditor";
import { classifyDocument, isDelimitedFile, isIndexingStatus, normalizedExt, statusLabel } from "./file-helpers";
import { librariesRoutePath, type LibrariesRoute } from "./libraries-route";
import { useLibraryEventVersion } from "./libraries-store";
import { PdfViewer } from "./PdfViewer";
import { ProgressiveMarkdown } from "./ProgressiveMarkdown";
import { SheetTableViewer } from "./SheetTableViewer";

const RichMarkdownEditor = lazy(() => import("./editor/RichMarkdownEditor"));

const DRAFT_AUTOSAVE_DEBOUNCE_MS = 1000;

type SaveState = "idle" | "dirty" | "saving_draft" | "draft_saved" | "publishing" | "conflict" | "error";

function formatHeaderDate(iso?: string): string {
  if (!iso) return "";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  const sameYear = date.getFullYear() === new Date().getFullYear();
  return new Intl.DateTimeFormat(
    undefined,
    sameYear ? { month: "short", day: "numeric" } : { month: "short", day: "numeric", year: "numeric" },
  ).format(date);
}

function formatFullDateTime(iso?: string): string {
  if (!iso) return "";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  return new Intl.DateTimeFormat(undefined, {
    month: "short",
    day: "numeric",
    year: "numeric",
    hour: "numeric",
    minute: "2-digit",
  }).format(date);
}

export interface DocumentViewerProps {
  libraryId: string;
  libraryName?: string;
  accessSummary?: string;
  docId: string;
  folderPath?: { id: string; name: string }[];
  libraryDocs?: WikiDocItem[];
  versionId?: string | null;
  mode?: "view" | "edit";
  chunk?: number | null;
  page?: number | null;
  sidebarCollapsed?: boolean;
  onToggleSidebar?: () => void;
  onOpenShare?: () => void;
  onBack?: () => void;
  onNavigate: (next: LibrariesRoute, opts?: { replace?: boolean }) => void;
  onDeleted?: () => void;
  onUpdated?: () => void;
}

function QuietRagPill({
  status,
  chunkCount,
  statusMessage,
  onClick,
}: {
  status: DocumentDetail["document"]["status"];
  chunkCount: number;
  statusMessage: string;
  onClick: () => void;
}) {
  if (isIndexingStatus(status)) {
    return (
      <button
        type="button"
        onClick={onClick}
        title="Inspect indexing status & chunks"
        className="inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2 text-xs font-medium text-amber-600 transition-colors hover:bg-amber-500/10 dark:text-amber-400"
      >
        <Loader2 className="size-3 animate-spin" />
        <span className="hidden sm:inline">{statusLabel(status)}</span>
      </button>
    );
  }
  if (status === "failed") {
    return (
      <button
        type="button"
        onClick={onClick}
        title={statusMessage || "Indexing failed — click for details"}
        className="inline-flex h-7 shrink-0 items-center gap-1 rounded-md px-2 text-xs font-medium text-destructive transition-colors hover:bg-destructive/10"
      >
        <AlertCircle className="size-3" />
        <span>Failed</span>
      </button>
    );
  }
  return (
    <button
      type="button"
      onClick={onClick}
      title={`Indexed${chunkCount > 0 ? ` · ${chunkCount} ${chunkCount === 1 ? "chunk" : "chunks"}` : ""} — Open RAG chunks, extracted text & backlinks`}
      className="inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2 text-xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
    >
      <span className="size-1.5 rounded-full bg-emerald-500" />
      <span className="hidden tabular-nums xl:inline">Indexed{chunkCount > 0 ? ` · ${chunkCount}` : ""}</span>
      <span className="tabular-nums xl:hidden">{chunkCount > 0 ? chunkCount : "OK"}</span>
    </button>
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
    <div ref={ref} className="mb-6 rounded-xl border border-primary/30 bg-primary/5 p-4 shadow-2xs">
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
        <Markdown remarkPlugins={CHAT_MD_PLUGINS} urlTransform={chatUrlTransform} components={mdComponents}>
          {chunk.content}
        </Markdown>
      </div>
    </div>
  );
}

function NamedCheckpointDialog({
  open,
  onOpenChange,
  saving,
  onSubmit,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  saving: boolean;
  onSubmit: (note: string) => Promise<void>;
}) {
  const [note, setNote] = useState("");
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (open) {
      setNote("");
      setError(null);
    }
  }, [open]);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError(null);
    try {
      await onSubmit(note.trim() || "Named checkpoint");
      onOpenChange(false);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Could not save checkpoint.");
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="w-[calc(100vw-2rem)] max-w-sm">
        <DialogHeader>
          <DialogTitle className="text-base font-semibold">Save named checkpoint</DialogTitle>
          <DialogDescription className="text-xs">
            Creates an immutable version in Version History with an optional description.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={(e) => void handleSubmit(e)} className="space-y-4">
          <Input
            type="text"
            autoFocus
            maxLength={200}
            placeholder="e.g. Ready for Q3 review"
            value={note}
            disabled={saving}
            onChange={(e) => setNote(e.target.value)}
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
            <Button type="submit" size="sm" disabled={saving}>
              {saving && <Loader2 className="size-3.5 animate-spin" />}
              Save checkpoint
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

export function DocumentViewer({
  libraryId,
  libraryName,
  accessSummary,
  docId,
  folderPath = [],
  libraryDocs = [],
  versionId,
  mode,
  chunk,
  page,
  sidebarCollapsed = false,
  onToggleSidebar,
  onOpenShare,
  onBack,
  onNavigate,
  onDeleted,
  onUpdated,
}: DocumentViewerProps) {
  const eventVersion = useLibraryEventVersion(libraryId);

  const [detail, setDetail] = useState<DocumentDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  // Drawers & Modals
  const [historyOpen, setHistoryOpen] = useState(false);
  const [ragDrawerOpen, setRagDrawerOpen] = useState(false);
  const [ragDrawerInitialTab, setRagDrawerInitialTab] = useState<RagDrawerTab>("chunks");
  const [checkpointOpen, setCheckpointOpen] = useState(false);
  const [savingCheckpoint, setSavingCheckpoint] = useState(false);
  const [deleteConfirmOpen, setDeleteConfirmOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);

  // Markdown editor & autosave state
  const [titleDraft, setTitleDraft] = useState("");
  const [markdownSeed, setMarkdownSeed] = useState("");
  const [editorResetKey, setEditorResetKey] = useState(0);
  const [rawSourceMode, setRawSourceMode] = useState(false);
  const [saveState, setSaveState] = useState<SaveState>("idle");
  const [headings, setHeadings] = useState<TocHeading[]>([]);

  const contentDraftRef = useRef("");
  const titleDraftRef = useRef("");
  const publishedContentRef = useRef("");
  const publishedTitleRef = useRef("");
  const lastSavedDraftContentRef = useRef("");
  const lastSavedDraftTitleRef = useRef("");
  const lastKnownUpdatedAtRef = useRef<string | undefined>(undefined);
  const autosaveTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const draftInFlightRef = useRef(false);
  const saveStateRef = useRef<SaveState>("idle");
  saveStateRef.current = saveState;
  const isEditModeRef = useRef(false);
  const [discardingDraft, setDiscardingDraft] = useState(false);

  // Highlight / deep-cited chunk state
  const [fetchedCitedChunk, setFetchedCitedChunk] = useState<LibraryChunk | null>(null);
  const [activeHighlightChunk, setActiveHighlightChunk] = useState<LibraryChunk | null>(null);

  // Binary / raw content state
  const [pdfBytes, setPdfBytes] = useState<ArrayBuffer | null>(null);
  const [pdfLoading, setPdfLoading] = useState(false);
  const [imageUrl, setImageUrl] = useState<string | null>(null);
  const [imageZoom, setImageZoom] = useState<number>(1);
  const [rawText, setRawText] = useState<string | null>(null);
  const [versionMarkdown, setVersionMarkdown] = useState<string | null>(null);

  // Misc action states
  const [replacing, setReplacing] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [restoringId, setRestoringId] = useState<string | null>(null);
  const [copiedCode, setCopiedCode] = useState(false);

  const replaceInputRef = useRef<HTMLInputElement | null>(null);
  const editorSurfaceRef = useRef<HTMLDivElement | null>(null);

  const clearAutosaveTimer = useCallback(() => {
    if (autosaveTimerRef.current !== null) {
      clearTimeout(autosaveTimerRef.current);
      autosaveTimerRef.current = null;
    }
  }, []);

  const hydrateEditorBuffer = useCallback(
    (
      publishedTitle: string,
      publishedContent: string,
      updatedAt: string | undefined,
      draft: DocumentDetail["draft"],
      forceBump = false,
    ) => {
      clearAutosaveTimer();
      publishedTitleRef.current = publishedTitle;
      publishedContentRef.current = publishedContent;
      lastKnownUpdatedAtRef.current = updatedAt;

      const activeTitle = draft ? draft.title || publishedTitle : publishedTitle;
      const activeContent = draft ? draft.content : publishedContent;

      setTitleDraft(activeTitle);
      titleDraftRef.current = activeTitle;
      contentDraftRef.current = activeContent;
      lastSavedDraftTitleRef.current = activeTitle;
      lastSavedDraftContentRef.current = activeContent;
      setMarkdownSeed(activeContent);
      setSaveState(draft ? "draft_saved" : "idle");
      if (forceBump) {
        setEditorResetKey((k) => k + 1);
      }
    },
    [clearAutosaveTimer],
  );

  const fetchDetail = useCallback(
    async (opts?: { forceHydrate?: boolean }) => {
      try {
        const res = await getLibraryDocument(libraryId, docId);
        setDetail(res);
        setError(null);

        const editingLocally =
          isEditModeRef.current &&
          (draftInFlightRef.current ||
            saveStateRef.current === "dirty" ||
            saveStateRef.current === "saving_draft" ||
            saveStateRef.current === "publishing" ||
            saveStateRef.current === "conflict" ||
            contentDraftRef.current !== lastSavedDraftContentRef.current ||
            titleDraftRef.current !== lastSavedDraftTitleRef.current);

        if (opts?.forceHydrate || !editingLocally) {
          if (opts?.forceHydrate) {
            hydrateEditorBuffer(res.document.title, res.markdown_content, res.document.updated_at, res.draft, true);
          } else {
            publishedTitleRef.current = res.document.title;
            publishedContentRef.current = res.markdown_content;
            lastKnownUpdatedAtRef.current = res.document.updated_at;
            if (!isEditModeRef.current) {
              hydrateEditorBuffer(res.document.title, res.markdown_content, res.document.updated_at, res.draft, false);
            }
          }
        }
      } catch (err: unknown) {
        setError(err instanceof Error ? err.message : "Could not load document.");
      } finally {
        setLoading(false);
      }
    },
    [libraryId, docId, hydrateEditorBuffer],
  );

  // Reset per-document state on docId/libraryId change.
  useEffect(() => {
    clearAutosaveTimer();
    setLoading(true);
    setDetail(null);
    setPdfBytes(null);
    setRawText(null);
    setVersionMarkdown(null);
    setRawSourceMode(false);
    setHeadings([]);
    setImageZoom(1);
    setFetchedCitedChunk(null);
    setActiveHighlightChunk(null);
    setSaveState("idle");
    void fetchDetail({ forceHydrate: true });
    return () => {
      clearAutosaveTimer();
    };
  }, [fetchDetail, clearAutosaveTimer]);

  // Live refresh on WebSocket library_event (conversion / embedding / external edits).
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
  const canEnterEditMode = Boolean(detail?.can_edit && !isHistoricalVersion);
  const isEditMode = Boolean(canEnterEditMode && mode === "edit");
  isEditModeRef.current = isEditMode;
  const isEditableMarkdown = Boolean(kind === "markdown" && isEditMode);

  // When transitioning from View -> Edit mode, hydrate the editor cleanly from the
  // saved draft (if one exists) or the published document.
  const prevEditModeRef = useRef(isEditMode);
  useEffect(() => {
    const enteringEdit = isEditMode && !prevEditModeRef.current;
    prevEditModeRef.current = isEditMode;
    if (enteringEdit && detail) {
      hydrateEditorBuffer(
        detail.document.title,
        detail.markdown_content,
        detail.document.updated_at,
        detail.draft,
        true,
      );
    }
  }, [detail, hydrateEditorBuffer, isEditMode]);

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

  // Fetch PDF original bytes lazily when viewing PDF.
  useEffect(() => {
    if (!doc || kind !== "pdf") return;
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
  }, [doc?.id, doc?.current_version_num, kind, versionParam]);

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
  const needsRawText = Boolean(doc && (kind === "code" || (kind === "tabular" && isDelimitedFile(doc))));
  useEffect(() => {
    if (!doc || !needsRawText) {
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
  }, [doc?.id, doc?.current_version_num, needsRawText, versionParam]);

  const previewCitedChunk = useMemo(() => {
    if (chunk === undefined || chunk === null || !detail) return null;
    return detail.chunks_preview.find((c) => c.chunk_index === chunk) ?? null;
  }, [chunk, detail]);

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

  useEffect(() => {
    if (citedChunk) {
      setActiveHighlightChunk(citedChunk);
    } else if (chunk === undefined || chunk === null) {
      setActiveHighlightChunk(null);
    }
  }, [citedChunk, chunk]);

  const displayMarkdown = versionMarkdown ?? detail?.markdown_content ?? "";

  // --- Draft Autosave (never mutates published version) & Done Publish ---

  const saveDraftNow = useCallback(
    async (opts?: { content?: string; title?: string; showToast?: boolean }) => {
      if (!doc || !isEditMode) return;
      const nextContent = opts?.content ?? contentDraftRef.current;
      const nextTitle = opts?.title ?? titleDraftRef.current;

      // If buffer matches both the published document and has no server draft, stay clean.
      const differsFromPublished =
        nextTitle.trim() !== publishedTitleRef.current ||
        (kind === "markdown" && nextContent !== publishedContentRef.current);
      if (!differsFromPublished && !detail?.draft) {
        setSaveState("idle");
        return;
      }

      if (
        nextTitle === lastSavedDraftTitleRef.current &&
        nextContent === lastSavedDraftContentRef.current &&
        detail?.draft
      ) {
        setSaveState("draft_saved");
        if (opts?.showToast) toast.success("Draft saved");
        return;
      }

      clearAutosaveTimer();
      draftInFlightRef.current = true;
      setSaveState("saving_draft");

      try {
        const savedDraft = await saveLibraryDocumentDraft(libraryId, doc.id, {
          title: nextTitle,
          content: kind === "markdown" ? nextContent : "",
          base_version_num: doc.current_version_num,
        });

        lastSavedDraftTitleRef.current = nextTitle;
        lastSavedDraftContentRef.current = nextContent;
        setDetail((prev) => (prev ? { ...prev, draft: savedDraft } : prev));

        if (contentDraftRef.current !== nextContent || titleDraftRef.current !== nextTitle) {
          setSaveState("dirty");
          autosaveTimerRef.current = setTimeout(() => {
            void saveDraftNow();
          }, DRAFT_AUTOSAVE_DEBOUNCE_MS);
        } else {
          setSaveState("draft_saved");
        }
        if (opts?.showToast) {
          toast.success("Draft saved");
        }
      } catch (err: unknown) {
        setSaveState("error");
        if (opts?.showToast) {
          toast.error("Could not save draft", {
            description: err instanceof Error ? err.message : String(err),
          });
        }
      } finally {
        draftInFlightRef.current = false;
      }
    },
    [doc, isEditMode, kind, detail?.draft, clearAutosaveTimer, libraryId],
  );

  const scheduleDraftAutosave = useCallback(() => {
    if (!isEditMode || saveStateRef.current === "publishing") return;
    setSaveState("dirty");
    clearAutosaveTimer();
    autosaveTimerRef.current = setTimeout(() => {
      void saveDraftNow();
    }, DRAFT_AUTOSAVE_DEBOUNCE_MS);
  }, [isEditMode, clearAutosaveTimer, saveDraftNow]);

  const publishEdits = useCallback(
    async (opts?: {
      coalesce?: boolean;
      note?: string;
      forceOverwrite?: boolean;
      exitAfter?: boolean;
      showToast?: boolean;
    }) => {
      if (!doc || !canEnterEditMode) return false;
      clearAutosaveTimer();

      const nextContent = contentDraftRef.current;
      const nextTitle = titleDraftRef.current.trim() || doc.title;
      const coalesce = opts?.coalesce ?? true;

      const contentChanged = kind === "markdown" && nextContent !== publishedContentRef.current;
      const titleChanged = nextTitle !== publishedTitleRef.current;

      if (coalesce && !contentChanged && !titleChanged) {
        if (detail?.draft) {
          await discardLibraryDocumentDraft(libraryId, doc.id).catch(() => {});
          setDetail((prev) => (prev ? { ...prev, draft: null } : prev));
        }
        setSaveState("idle");
        if (opts?.exitAfter) {
          setRawSourceMode(false);
          onNavigate({ libraryId, docId: doc.id });
        }
        return true;
      }

      setSaveState("publishing");
      try {
        let updatedDoc = doc;
        if (kind === "markdown" && (!coalesce || contentChanged)) {
          updatedDoc = await saveLibraryMarkdown(libraryId, doc.id, {
            content: nextContent,
            title: titleChanged ? nextTitle : undefined,
            note: opts?.note,
            coalesce,
            expected_updated_at: opts?.forceOverwrite ? undefined : lastKnownUpdatedAtRef.current,
          });
        } else if (titleChanged) {
          updatedDoc = await updateLibraryDocument(libraryId, doc.id, { title: nextTitle });
        }

        publishedContentRef.current = kind === "markdown" ? nextContent : publishedContentRef.current;
        publishedTitleRef.current = updatedDoc.title;
        lastSavedDraftContentRef.current = publishedContentRef.current;
        lastSavedDraftTitleRef.current = updatedDoc.title;
        lastKnownUpdatedAtRef.current = updatedDoc.updated_at;
        setTitleDraft(updatedDoc.title);
        titleDraftRef.current = updatedDoc.title;
        setDetail((prev) =>
          prev
            ? {
                ...prev,
                document: updatedDoc,
                markdown_content: kind === "markdown" ? nextContent : prev.markdown_content,
                draft: null,
              }
            : prev,
        );
        setSaveState("idle");
        onUpdated?.();
        void fetchDetail();

        if (opts?.showToast) {
          toast.success(coalesce ? "Changes published" : "Checkpoint saved");
        }
        if (opts?.exitAfter) {
          setRawSourceMode(false);
          onNavigate({ libraryId, docId: doc.id });
        }
        return true;
      } catch (err: unknown) {
        if (err instanceof ApiError && err.status === 409) {
          setSaveState("conflict");
          toast.error("Document changed elsewhere", {
            description: "You can publish your draft anyway or discard it to reload the latest version.",
          });
        } else {
          setSaveState("error");
          toast.error("Could not publish changes", {
            description: err instanceof Error ? err.message : String(err),
          });
        }
        if (!coalesce) throw err;
        return false;
      }
    },
    [doc, canEnterEditMode, clearAutosaveTimer, kind, detail?.draft, libraryId, onNavigate, onUpdated, fetchDetail],
  );

  const handleDiscardDraft = useCallback(
    async (opts?: { exitEditMode?: boolean }) => {
      if (!doc) return;
      clearAutosaveTimer();
      setDiscardingDraft(true);
      try {
        if (detail?.draft) {
          await discardLibraryDocumentDraft(libraryId, doc.id);
        }
        setDetail((prev) => (prev ? { ...prev, draft: null } : prev));
        hydrateEditorBuffer(
          publishedTitleRef.current,
          publishedContentRef.current,
          lastKnownUpdatedAtRef.current,
          null,
          true,
        );
        if (opts?.exitEditMode) {
          setRawSourceMode(false);
          onNavigate({ libraryId, docId: doc.id });
        }
        toast.success("Draft discarded");
      } catch (err: unknown) {
        toast.error("Could not discard draft", {
          description: err instanceof Error ? err.message : String(err),
        });
      } finally {
        setDiscardingDraft(false);
      }
    },
    [doc, clearAutosaveTimer, detail?.draft, libraryId, hydrateEditorBuffer, onNavigate],
  );

  const handleMarkdownTitleChange = useCallback(
    (nextTitle: string) => {
      setTitleDraft(nextTitle);
      titleDraftRef.current = nextTitle;
      scheduleDraftAutosave();
    },
    [scheduleDraftAutosave],
  );

  const handleEditorChange = useCallback(
    (nextMarkdown: string) => {
      contentDraftRef.current = nextMarkdown;
      scheduleDraftAutosave();
    },
    [scheduleDraftAutosave],
  );

  const handleEditorSaveImmediate = useCallback(
    (currentMarkdown: string) => {
      contentDraftRef.current = currentMarkdown;
      void saveDraftNow({ content: currentMarkdown, showToast: true });
    },
    [saveDraftNow],
  );

  const handleOpaqueTitleChange = (next: string) => {
    setTitleDraft(next);
    titleDraftRef.current = next;
    scheduleDraftAutosave();
  };

  const handleSaveCheckpoint = async (note: string) => {
    setSavingCheckpoint(true);
    try {
      await publishEdits({ coalesce: false, note, showToast: true });
    } finally {
      setSavingCheckpoint(false);
    }
  };

  // --- Other Document Actions ---

  const handleReplaceFile = async (file: File) => {
    if (!doc) return;
    setReplacing(true);
    try {
      await replaceLibraryDocument(libraryId, doc.id, file);
      await fetchDetail({ forceHydrate: true });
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
      setHistoryOpen(false);
      onNavigate({ libraryId, docId: doc.id }, { replace: true });
      await fetchDetail({ forceHydrate: true });
      onUpdated?.();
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
      toast.success("Link copied");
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

  const openRagDrawer = (initialTab: RagDrawerTab = "chunks") => {
    setRagDrawerInitialTab(initialTab);
    setRagDrawerOpen(true);
  };

  const handleToggleEditMode = useCallback(async () => {
    if (!doc || !canEnterEditMode) return;
    if (isEditMode) {
      await publishEdits({ coalesce: true, exitAfter: true });
    } else {
      onNavigate({ libraryId, docId: doc.id, mode: "edit" });
    }
  }, [canEnterEditMode, doc, isEditMode, libraryId, onNavigate, publishEdits]);

  // Cmd/Ctrl+E lightly toggles View <-> Edit mode for editable documents.
  useEffect(() => {
    if (!canEnterEditMode) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "e") {
        e.preventDefault();
        void handleToggleEditMode();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [canEnterEditMode, handleToggleEditMode]);

  const scrollToHeadingIndex = (idx: number) => {
    const el = editorSurfaceRef.current?.querySelectorAll("h1, h2, h3")[idx];
    if (el instanceof HTMLElement) {
      el.scrollIntoView({ behavior: "smooth", block: "start" });
    }
  };

  if (loading) {
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background">
        {onBack && (
          <div className="flex h-12 shrink-0 items-center border-b border-border/70 px-3 md:hidden">
            <button
              type="button"
              onClick={onBack}
              className="inline-flex items-center gap-1.5 text-sm font-medium text-muted-foreground hover:text-foreground"
            >
              <ArrowLeft className="size-4" />
              <span className="truncate">{libraryName || "Library"}</span>
            </button>
          </div>
        )}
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
        {onBack && (
          <div className="flex h-12 shrink-0 items-center border-b border-border/70 px-3 md:hidden">
            <button
              type="button"
              onClick={onBack}
              className="inline-flex items-center gap-1.5 text-sm font-medium text-muted-foreground hover:text-foreground"
            >
              <ArrowLeft className="size-4" />
              <span className="truncate">{libraryName || "Library"}</span>
            </button>
          </div>
        )}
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

  const clearCitation = () => {
    setActiveHighlightChunk(null);
    onNavigate({ libraryId, docId: doc.id, versionId: versionId ?? undefined }, { replace: true });
  };

  const activePdfPage = activeHighlightChunk?.page_number ?? activeHighlightChunk?.bboxes?.[0]?.page ?? page;
  const shareLabel = accessSummary || "Share";
  const showFloatingToc = kind === "markdown" && !rawSourceMode && headings.length >= 3;
  const updatedDateLabel = formatHeaderDate(doc.updated_at);
  const lastAuthorName = doc.updated_by_name?.trim() || doc.created_by_name?.trim() || "";
  const createdAuthorName = doc.created_by_name?.trim() || "";
  const headerMetaTooltip = [
    doc.created_at
      ? `Created ${formatFullDateTime(doc.created_at)}${createdAuthorName ? ` by ${createdAuthorName}` : ""}`
      : "",
    doc.updated_at
      ? `Last edited ${formatFullDateTime(doc.updated_at)}${lastAuthorName ? ` by ${lastAuthorName}` : ""}`
      : "",
  ]
    .filter(Boolean)
    .join(" · ");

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

      {/* Single Whisper-Quiet Top Bar (h-12) */}
      <header className="flex h-12 shrink-0 items-center justify-between gap-2 overflow-hidden border-b border-border/70 bg-background px-3 sm:px-4">
        {/* Left: Mobile back / Desktop sidebar toggle + Breadcrumbs */}
        <div className="flex min-w-0 flex-1 items-center gap-1.5 overflow-hidden">
          {onBack && (
            <button
              type="button"
              onClick={onBack}
              aria-label="Back to library"
              className="inline-flex h-8 min-w-0 max-w-full items-center gap-1 rounded-md px-1.5 text-xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:hidden"
            >
              <ArrowLeft className="size-4 shrink-0" />
              {!isEditMode && <span className="truncate">{libraryName || detail.library_name}</span>}
            </button>
          )}

          {onToggleSidebar && sidebarCollapsed && (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              onClick={onToggleSidebar}
              title="Show library tree"
              aria-label="Show library tree"
              className="hidden size-7 shrink-0 text-muted-foreground hover:text-foreground md:inline-flex"
            >
              <ChevronsRight className="size-4" />
            </Button>
          )}

          <nav
            aria-label="Breadcrumb"
            className="hidden min-w-0 items-center gap-1 text-xs text-muted-foreground md:flex"
          >
            <button
              type="button"
              onClick={() => onNavigate({ libraryId })}
              className="max-w-44 truncate rounded px-1 py-0.5 font-medium text-foreground/85 transition-colors hover:bg-accent hover:text-foreground"
            >
              {libraryName || detail.library_name}
            </button>
            {folderPath.map((folder) => (
              <span key={folder.id} className="inline-flex min-w-0 items-center gap-1">
                <ChevronRight className="size-3 shrink-0 opacity-60" />
                <button
                  type="button"
                  onClick={() => onNavigate({ libraryId, folderId: folder.id })}
                  className="max-w-36 truncate rounded px-1 py-0.5 transition-colors hover:bg-accent hover:text-foreground"
                >
                  {folder.name}
                </button>
              </span>
            ))}
          </nav>
        </div>

        {/* Right: Draft status (Edit) or Updated date+author (View), Edit/Done boundary, Share, RAG Pill, Overflow Menu */}
        <div className="flex shrink-0 items-center gap-1.5">
          {isEditMode ? (
            <div className="flex items-center gap-1.5">
              {saveState === "conflict" ? (
                <>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void publishEdits({ coalesce: true, forceOverwrite: true, exitAfter: true })}
                    className="h-7 gap-1 border-amber-500/40 bg-amber-500/10 px-2 text-xs text-amber-700 hover:bg-amber-500/20 dark:text-amber-300"
                  >
                    Overwrite
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => void handleDiscardDraft({ exitEditMode: true })}
                    className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                  >
                    <RefreshCw className="size-3" />
                    Reload
                  </Button>
                </>
              ) : saveState === "publishing" ? (
                <span className="inline-flex items-center gap-1 px-1.5 text-xs text-muted-foreground">
                  <Loader2 className="size-3 animate-spin" />
                  <span className="hidden sm:inline">Publishing…</span>
                </span>
              ) : saveState === "saving_draft" ? (
                <span className="inline-flex items-center gap-1 px-1.5 text-xs text-muted-foreground">
                  <Loader2 className="size-3 animate-spin" />
                  <span className="hidden sm:inline">Saving draft…</span>
                </span>
              ) : saveState === "dirty" ? (
                <button
                  type="button"
                  onClick={() => void saveDraftNow({ showToast: true })}
                  className="hidden rounded px-1.5 py-0.5 text-xs text-muted-foreground transition-colors hover:bg-accent hover:text-foreground sm:inline-block"
                >
                  Draft unsaved
                </button>
              ) : saveState === "draft_saved" ? (
                <span className="hidden px-1.5 text-xs text-muted-foreground/80 sm:inline">Draft saved</span>
              ) : saveState === "error" ? (
                <button
                  type="button"
                  onClick={() => void saveDraftNow({ showToast: true })}
                  className="rounded px-1.5 py-0.5 text-xs text-destructive hover:bg-destructive/10"
                >
                  Retry draft
                </button>
              ) : null}

              {/* Discard draft / Cancel edit */}
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={discardingDraft || saveState === "publishing"}
                onClick={() => {
                  if (
                    detail.draft ||
                    saveState === "dirty" ||
                    saveState === "draft_saved" ||
                    titleDraftRef.current.trim() !== publishedTitleRef.current ||
                    (kind === "markdown" && contentDraftRef.current !== publishedContentRef.current)
                  ) {
                    void handleDiscardDraft({ exitEditMode: true });
                  } else {
                    setRawSourceMode(false);
                    onNavigate({ libraryId, docId: doc.id });
                  }
                }}
                className="h-7 px-2 text-xs text-muted-foreground hover:text-foreground"
              >
                {detail.draft || saveState === "dirty" || saveState === "draft_saved" ? "Discard" : "Cancel"}
              </Button>
            </div>
          ) : (
            updatedDateLabel && (
              <span
                title={headerMetaTooltip}
                className="hidden max-w-64 truncate px-1.5 text-xs text-muted-foreground/85 md:inline"
              >
                Edited {updatedDateLabel}
                {lastAuthorName ? ` · ${lastAuthorName}` : ""}
              </span>
            )
          )}

          {/* Borderless View <-> Edit Mode Boundary (Done publishes the draft) */}
          {canEnterEditMode && (
            <button
              type="button"
              disabled={saveState === "publishing"}
              onClick={() => void handleToggleEditMode()}
              title={isEditMode ? "Publish draft & finish editing (Ctrl/Cmd+E)" : "Edit document (Ctrl/Cmd+E)"}
              className={`inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2.5 text-xs font-medium transition-colors disabled:opacity-50 ${
                isEditMode
                  ? "bg-foreground text-background hover:bg-foreground/90"
                  : "bg-muted/65 text-foreground hover:bg-muted"
              }`}
            >
              {isEditMode ? (
                <>
                  {saveState === "publishing" ? (
                    <Loader2 className="size-3.5 animate-spin" />
                  ) : (
                    <Check className="size-3.5" />
                  )}
                  <span>Done</span>
                </>
              ) : (
                <>
                  <Pencil className="size-3.5 text-muted-foreground" />
                  <span>{detail.draft ? "Resume edit" : "Edit"}</span>
                </>
              )}
            </button>
          )}

          {/* Share Button (hidden on narrow mobile in Edit mode; still available in ••• menu) */}
          {onOpenShare && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={onOpenShare}
              title={`${shareLabel} — Manage sharing & settings`}
              className={`h-7 gap-1.5 px-2 text-xs text-muted-foreground hover:text-foreground ${
                isEditMode ? "hidden sm:inline-flex" : ""
              }`}
            >
              <AccessIcon label={shareLabel} className="size-3.5" />
              <span className="hidden max-w-28 truncate xl:inline">{shareLabel}</span>
            </Button>
          )}

          {/* Clickable RAG Status Pill (hidden on narrow mobile in Edit mode; still available in ••• menu) */}
          <div className={isEditMode ? "hidden sm:flex" : "flex"}>
            <QuietRagPill
              status={doc.status}
              chunkCount={doc.chunk_count}
              statusMessage={doc.status_message}
              onClick={() => openRagDrawer(doc.status === "failed" ? "info" : "chunks")}
            />
          </div>

          {/* Overflow Menu */}
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="size-7 text-muted-foreground hover:text-foreground pointer-coarse:size-10"
                aria-label="Document actions"
              >
                <MoreHorizontal className="size-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-56">
              <DropdownMenuItem onSelect={() => setHistoryOpen(true)} className="text-sm">
                <History className="size-3.5" />
                Version history
                <span className="ml-auto font-mono text-2xs text-muted-foreground">v{doc.current_version_num}</span>
              </DropdownMenuItem>
              <DropdownMenuItem onSelect={() => openRagDrawer("chunks")} className="text-sm">
                <Layers className="size-3.5" />
                RAG &amp; Chunks
              </DropdownMenuItem>
              {onOpenShare && (
                <DropdownMenuItem onSelect={onOpenShare} className="text-sm sm:hidden">
                  <AccessIcon label={shareLabel} className="size-3.5" />
                  Share &amp; settings
                </DropdownMenuItem>
              )}

              <DropdownMenuSeparator />

              {kind === "markdown" ? (
                <>
                  {isEditableMarkdown && (
                    <DropdownMenuItem onSelect={() => setCheckpointOpen(true)} className="text-sm">
                      <Save className="size-3.5" />
                      Save named checkpoint…
                    </DropdownMenuItem>
                  )}
                  <DropdownMenuItem onSelect={() => setRawSourceMode((prev) => !prev)} className="text-sm">
                    <Code2 className="size-3.5" />
                    {rawSourceMode ? "Rich editor view" : "Raw Markdown source"}
                  </DropdownMenuItem>
                </>
              ) : (
                <>
                  {detail.can_edit && (
                    <DropdownMenuItem
                      disabled={replacing}
                      onSelect={() => replaceInputRef.current?.click()}
                      className="text-sm"
                    >
                      <Upload className="size-3.5" />
                      Replace file
                    </DropdownMenuItem>
                  )}
                  <DropdownMenuItem
                    onSelect={() =>
                      void downloadLibraryOriginal(doc.id, activeVersion?.filename ?? doc.filename, versionParam)
                    }
                    className="text-sm"
                  >
                    <Download className="size-3.5" />
                    Download original
                  </DropdownMenuItem>
                </>
              )}

              <DropdownMenuSeparator />

              {detail.can_edit && (
                <DropdownMenuItem
                  disabled={retrying || isIndexingStatus(doc.status)}
                  onSelect={() => void handleRetryIndex()}
                  className="text-sm"
                >
                  <RefreshCw className="size-3.5" />
                  Re-index
                </DropdownMenuItem>
              )}
              <DropdownMenuItem onSelect={() => void handleCopyLink()} className="text-sm">
                <Link2 className="size-3.5" />
                Copy link
              </DropdownMenuItem>
              {detail.can_delete && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    onSelect={() => setDeleteConfirmOpen(true)}
                    className="text-sm text-destructive focus:text-destructive"
                  >
                    <Trash2 className="size-3.5" />
                    Delete
                  </DropdownMenuItem>
                </>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </header>

      {/* Unpublished Draft Banner (View mode only — View always renders published version) */}
      {!isEditMode && canEnterEditMode && detail.draft && (
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border/70 bg-muted/35 px-4 py-2 text-xs text-muted-foreground">
          <span>
            You have an unpublished draft (saved {relativeTime(detail.draft.updated_at)}). Showing the published
            version.
          </span>
          <div className="flex items-center gap-1.5">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={discardingDraft}
              className="h-6 px-2 text-xs text-muted-foreground hover:text-foreground"
              onClick={() => void handleDiscardDraft()}
            >
              Discard draft
            </Button>
            <button
              type="button"
              className="inline-flex h-6 items-center rounded-md bg-muted/80 px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-muted"
              onClick={() => onNavigate({ libraryId, docId: doc.id, mode: "edit" })}
            >
              Resume editing
            </button>
          </div>
        </div>
      )}

      {/* Historical Version Banner */}
      {isHistoricalVersion && activeVersion && (
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-amber-500/30 bg-amber-500/10 px-4 py-2 text-xs text-amber-800 dark:text-amber-300">
          <span>
            Previewing version <strong>v{activeVersion.version_num}</strong> ({relativeTime(activeVersion.created_at)}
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
              Back to latest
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
                {restoringId === activeVersion.id ? (
                  <Loader2 className="size-3 animate-spin" />
                ) : (
                  <RotateCcw className="size-3" />
                )}
                Restore this version
              </Button>
            )}
          </div>
        </div>
      )}

      {/* Main Content Surface by Document Kind */}
      {kind === "markdown" ? (
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-contain">
          <div className="mx-auto flex w-full max-w-6xl justify-center gap-10 px-4 py-8 sm:px-10 sm:py-12">
            {/* Primary Reading / Editing Column */}
            <div ref={editorSurfaceRef} className="min-w-0 w-full max-w-3xl flex-1">
              {citedChunk && <CitedChunkBanner chunk={citedChunk} onClear={clearCitation} />}

              {rawSourceMode && (
                <div className="mb-4 flex items-center gap-2 text-xs text-muted-foreground">
                  <span>Editing raw Markdown source</span>
                  <button
                    type="button"
                    onClick={() => setRawSourceMode(false)}
                    className="font-medium text-foreground underline underline-offset-2"
                  >
                    Switch to rich editor
                  </button>
                </div>
              )}

              {/* Borderless inline page title — owned independently of body content */}
              {isEditableMarkdown ? (
                <input
                  type="text"
                  aria-label="Page title"
                  value={titleDraft}
                  maxLength={240}
                  placeholder="Untitled"
                  onChange={(e) => handleMarkdownTitleChange(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") {
                      e.preventDefault();
                      const pm = editorSurfaceRef.current?.querySelector<HTMLElement>(".guild-tiptap");
                      pm?.focus();
                    }
                  }}
                  className="guild-inline-title mb-4 w-full placeholder:text-muted-foreground/40"
                />
              ) : (
                <h1 className="guild-inline-title mb-4">{doc.title}</h1>
              )}

              {/* Lazy-loaded TipTap Rich Markdown Editor */}
              <Suspense
                fallback={
                  <div className="flex items-center gap-2 py-10 text-sm text-muted-foreground">
                    <Loader2 className="size-4 animate-spin" />
                    Loading editor…
                  </div>
                }
              >
                <RichMarkdownEditor
                  key={`${doc.id}-${versionParam ?? "latest"}-${isEditMode ? "edit" : "view"}-${editorResetKey}`}
                  libraryId={libraryId}
                  docId={doc.id}
                  initialMarkdown={isEditMode ? markdownSeed : displayMarkdown}
                  editable={isEditableMarkdown}
                  rawSourceMode={rawSourceMode}
                  libraryDocs={libraryDocs}
                  onChangeMarkdown={isEditableMarkdown ? handleEditorChange : undefined}
                  onSaveImmediate={isEditableMarkdown ? handleEditorSaveImmediate : undefined}
                  onOpenDocLink={(targetId) => onNavigate({ libraryId, docId: targetId })}
                  onHeadingsChange={setHeadings}
                  placeholder="Start writing, type '/' for commands, or click '+' to insert tables & images…"
                />
              </Suspense>
            </div>

            {/* Subtle Floating Table of Contents on Wide Screens */}
            {showFloatingToc && (
              <aside className="hidden w-48 shrink-0 xl:block">
                <div className="sticky top-8 space-y-2 border-l border-border/70 pl-3.5">
                  <div className="text-2xs font-semibold uppercase tracking-wide text-muted-foreground">
                    On this page
                  </div>
                  <nav aria-label="Table of contents" className="space-y-1">
                    {headings.map((h, idx) => (
                      <button
                        key={h.id}
                        type="button"
                        onClick={() => scrollToHeadingIndex(idx)}
                        className={`block w-full truncate text-left text-xs leading-snug text-muted-foreground transition-colors hover:text-foreground ${
                          h.level === 2 ? "pl-2" : h.level >= 3 ? "pl-4" : ""
                        }`}
                      >
                        {h.text}
                      </button>
                    ))}
                  </nav>
                </div>
              </aside>
            )}
          </div>
        </div>
      ) : kind === "pdf" ? (
        <div className="flex min-h-0 flex-1 flex-col">
          {/* Inline borderless canvas title for opaque PDF */}
          <div className="shrink-0 border-b border-border/50 bg-background px-4 py-2.5 sm:px-6">
            {isEditMode ? (
              <input
                type="text"
                aria-label="Document title"
                value={titleDraft}
                maxLength={240}
                placeholder="Untitled"
                onChange={(e) => handleOpaqueTitleChange(e.target.value)}
                onBlur={() => void saveDraftNow()}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    e.currentTarget.blur();
                  }
                }}
                className="guild-inline-title w-full placeholder:text-muted-foreground/40"
              />
            ) : (
              <h1 className="guild-inline-title truncate">{doc.title}</h1>
            )}
          </div>
          {/* Subtle citation highlight chip when jumping to a chunk on PDF */}
          {activeHighlightChunk && (
            <div className="flex shrink-0 items-center justify-between gap-2 border-b border-border/70 bg-amber-500/10 px-4 py-1.5 text-xs text-amber-800 dark:text-amber-300">
              <span>
                Highlighting chunk #{activeHighlightChunk.chunk_index}
                {activePdfPage ? ` · Page ${activePdfPage}` : ""}
              </span>
              <button
                type="button"
                onClick={clearCitation}
                className="rounded px-1.5 py-0.5 text-2xs font-medium transition-colors hover:bg-amber-500/20"
              >
                Clear
              </button>
            </div>
          )}

          {pdfLoading && !pdfBytes ? (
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
          )}
        </div>
      ) : kind === "tabular" ? (
        <div className="flex min-h-0 flex-1 flex-col">
          <div className="shrink-0 border-b border-border/50 bg-background px-4 py-2.5 sm:px-6">
            {isEditMode ? (
              <input
                type="text"
                aria-label="Document title"
                value={titleDraft}
                maxLength={240}
                placeholder="Untitled"
                onChange={(e) => handleOpaqueTitleChange(e.target.value)}
                onBlur={() => void saveDraftNow()}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    e.currentTarget.blur();
                  }
                }}
                className="guild-inline-title w-full placeholder:text-muted-foreground/40"
              />
            ) : (
              <h1 className="guild-inline-title truncate">{doc.title}</h1>
            )}
          </div>
          <SheetTableViewer
            filename={activeVersion?.filename ?? doc.filename}
            sizeBytes={activeVersion?.size_bytes ?? doc.size_bytes}
            versionNum={activeVersion?.version_num ?? doc.current_version_num}
            isDelimited={isDelimitedFile(doc)}
            delimiter={normalizedExt(doc) === "tsv" ? "\t" : ","}
            rawText={rawText}
            extractedMarkdown={displayMarkdown}
            isIndexing={isIndexingStatus(doc.status)}
            canEdit={detail.can_edit}
            replacing={replacing}
            onDownload={() =>
              void downloadLibraryOriginal(doc.id, activeVersion?.filename ?? doc.filename, versionParam)
            }
            onReplace={() => replaceInputRef.current?.click()}
          />
        </div>
      ) : kind === "image" ? (
        <div className="flex min-h-0 flex-1 flex-col">
          <div className="shrink-0 border-b border-border/50 bg-background px-4 py-2.5 sm:px-8">
            {isEditMode ? (
              <input
                type="text"
                aria-label="Document title"
                value={titleDraft}
                maxLength={240}
                placeholder="Untitled"
                onChange={(e) => handleOpaqueTitleChange(e.target.value)}
                onBlur={() => void saveDraftNow()}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    e.currentTarget.blur();
                  }
                }}
                className="guild-inline-title w-full placeholder:text-muted-foreground/40"
              />
            ) : (
              <h1 className="guild-inline-title truncate">{doc.title}</h1>
            )}
          </div>
          {/* Discreet Original Strip + Zoom */}
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border/70 bg-muted/15 px-4 py-2 sm:px-8">
            <span className="truncate text-xs text-muted-foreground">
              Original: <span className="font-medium text-foreground">{activeVersion?.filename ?? doc.filename}</span> (
              {formatBytes(activeVersion?.size_bytes ?? doc.size_bytes)})
            </span>
            <div className="flex items-center gap-1">
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="size-7"
                aria-label="Zoom out"
                onClick={() => setImageZoom((z) => Math.max(0.5, Math.round((z - 0.25) * 100) / 100))}
              >
                <ZoomOut className="size-3.5" />
              </Button>
              <button
                type="button"
                onClick={() => setImageZoom(1)}
                className="min-w-11 rounded px-1.5 py-0.5 text-center text-2xs tabular-nums text-muted-foreground hover:bg-accent hover:text-foreground"
              >
                {Math.round(imageZoom * 100)}%
              </button>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="size-7"
                aria-label="Zoom in"
                onClick={() => setImageZoom((z) => Math.min(3, Math.round((z + 0.25) * 100) / 100))}
              >
                <ZoomIn className="size-3.5" />
              </Button>
              <span aria-hidden="true" className="mx-1 h-4 w-px bg-border" />
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="h-7 gap-1 px-2 text-xs"
                onClick={() =>
                  void downloadLibraryOriginal(doc.id, activeVersion?.filename ?? doc.filename, versionParam)
                }
              >
                <Download className="size-3.5" />
                Download
              </Button>
              {detail.can_edit && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="h-7 gap-1 px-2 text-xs"
                  disabled={replacing}
                  onClick={() => replaceInputRef.current?.click()}
                >
                  <Upload className="size-3.5" />
                  Replace
                </Button>
              )}
            </div>
          </div>

          <div data-scrollable className="min-h-0 flex-1 overflow-auto p-6 sm:p-10">
            <div className="flex min-h-full items-center justify-center">
              {imageUrl ? (
                <img
                  src={imageUrl}
                  alt={doc.title}
                  onClick={() => setImageZoom((z) => (z === 1 ? 1.5 : 1))}
                  style={{ transform: `scale(${imageZoom})`, transformOrigin: "center center" }}
                  className="max-h-[76vh] max-w-full cursor-zoom-in rounded-xl border border-border bg-muted/20 object-contain shadow-xs transition-transform"
                />
              ) : (
                <div className="flex items-center gap-2 text-sm text-muted-foreground">
                  <Loader2 className="size-4 animate-spin" />
                  Loading image…
                </div>
              )}
            </div>
          </div>
        </div>
      ) : kind === "code" ? (
        <div data-scrollable className="min-h-0 flex-1 overflow-auto px-4 py-6 sm:px-8 sm:py-8">
          <div className="mx-auto min-w-0 max-w-4xl space-y-4">
            {isEditMode ? (
              <input
                type="text"
                aria-label="Document title"
                value={titleDraft}
                maxLength={240}
                placeholder="Untitled"
                onChange={(e) => handleOpaqueTitleChange(e.target.value)}
                onBlur={() => void saveDraftNow()}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    e.currentTarget.blur();
                  }
                }}
                className="guild-inline-title w-full placeholder:text-muted-foreground/40"
              />
            ) : (
              <h1 className="guild-inline-title">{doc.title}</h1>
            )}
            {citedChunk && <CitedChunkBanner chunk={citedChunk} onClear={clearCitation} />}
            <div className="overflow-hidden rounded-xl border border-border bg-card">
              <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border/80 bg-muted/25 px-4 py-2">
                <span className="truncate font-mono text-xs text-muted-foreground">
                  {activeVersion?.filename ?? doc.filename} · {formatBytes(activeVersion?.size_bytes ?? doc.size_bytes)}
                </span>
                <div className="flex items-center gap-1">
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="h-7 gap-1 px-2 text-xs"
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
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="h-7 gap-1 px-2 text-xs"
                    onClick={() =>
                      void downloadLibraryOriginal(doc.id, activeVersion?.filename ?? doc.filename, versionParam)
                    }
                  >
                    <Download className="size-3.5" />
                    Download
                  </Button>
                </div>
              </div>
              <pre className="overflow-x-auto p-4 font-mono text-sm leading-relaxed text-foreground">
                {rawText ?? displayMarkdown}
              </pre>
            </div>
          </div>
        </div>
      ) : (
        /* Office Documents (Word, PowerPoint, RTF, ODT) */
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-4 py-6 sm:px-10 sm:py-10">
          <div className="mx-auto min-w-0 max-w-3xl space-y-6">
            {isEditMode ? (
              <input
                type="text"
                aria-label="Document title"
                value={titleDraft}
                maxLength={240}
                placeholder="Untitled"
                onChange={(e) => handleOpaqueTitleChange(e.target.value)}
                onBlur={() => void saveDraftNow()}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    e.currentTarget.blur();
                  }
                }}
                className="guild-inline-title w-full placeholder:text-muted-foreground/40"
              />
            ) : (
              <h1 className="guild-inline-title">{doc.title}</h1>
            )}
            {/* Discreet Original File Strip */}
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-border/80 bg-muted/20 px-4 py-2.5 text-xs text-muted-foreground">
              <span className="min-w-0 truncate">
                Original: <span className="font-medium text-foreground">{activeVersion?.filename ?? doc.filename}</span>{" "}
                ({formatBytes(activeVersion?.size_bytes ?? doc.size_bytes)})
              </span>
              <div className="flex shrink-0 items-center gap-2">
                <button
                  type="button"
                  onClick={() =>
                    void downloadLibraryOriginal(doc.id, activeVersion?.filename ?? doc.filename, versionParam)
                  }
                  className="inline-flex items-center gap-1 font-medium text-foreground transition-colors hover:underline"
                >
                  <Download className="size-3" />
                  Download
                </button>
                {detail.can_edit && (
                  <>
                    <span aria-hidden="true">·</span>
                    <button
                      type="button"
                      disabled={replacing}
                      onClick={() => replaceInputRef.current?.click()}
                      className="inline-flex items-center gap-1 font-medium text-foreground transition-colors hover:underline disabled:opacity-50"
                    >
                      <Upload className="size-3" />
                      Replace
                    </button>
                  </>
                )}
              </div>
            </div>

            <h1 className="text-2xl font-semibold tracking-tight text-foreground">{doc.title}</h1>

            {citedChunk && <CitedChunkBanner chunk={citedChunk} onClear={clearCitation} />}

            {displayMarkdown.trim() ? (
              <ProgressiveMarkdown content={displayMarkdown} />
            ) : (
              <div className="rounded-xl border border-dashed border-border p-10 text-center">
                <p className="text-sm text-muted-foreground">
                  {isIndexingStatus(doc.status)
                    ? "Converting document for reading and search…"
                    : doc.status === "failed"
                      ? doc.status_message || "Conversion failed. You can still download the original file above."
                      : "Preview unavailable. Download the original file to view it locally."}
                </p>
              </div>
            )}
          </div>
        </div>
      )}

      {/* Slide-Over Drawers */}
      <VersionHistoryDrawer
        open={historyOpen}
        onOpenChange={setHistoryOpen}
        docTitle={doc.title}
        currentVersionId={doc.current_version_id}
        activeVersionId={activeVersion?.id ?? null}
        versions={detail.versions}
        canEdit={detail.can_edit}
        restoringId={restoringId}
        onPreviewVersion={(ver, isCurrent) => {
          onNavigate(
            {
              libraryId,
              docId: doc.id,
              ...(isCurrent ? {} : { versionId: ver.id }),
            },
            { replace: true },
          );
        }}
        onRestoreVersion={(ver) => void handleRestoreVersion(ver)}
      />

      <RagDetailsDrawer
        open={ragDrawerOpen}
        onOpenChange={setRagDrawerOpen}
        initialTab={ragDrawerInitialTab}
        libraryId={libraryId}
        detail={detail}
        isMarkdown={kind === "markdown"}
        isPdf={kind === "pdf"}
        displayMarkdown={displayMarkdown}
        activeChunkIndex={activeHighlightChunk?.chunk_index ?? chunk}
        retrying={retrying}
        onRetryIndex={() => void handleRetryIndex()}
        onHighlightPdfChunk={kind === "pdf" ? (target) => setActiveHighlightChunk(target) : undefined}
        onOpenBacklink={(targetDocId) => onNavigate({ libraryId, docId: targetDocId })}
      />

      {/* Named Checkpoint Dialog */}
      <NamedCheckpointDialog
        open={checkpointOpen}
        onOpenChange={setCheckpointOpen}
        saving={savingCheckpoint}
        onSubmit={handleSaveCheckpoint}
      />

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
