// Document workspace view:
//   - Minimal top bar matching threads: sidebar toggle / mobile back,
//     breadcrumbs + document title with a single down-chevron dropdown menu
//     holding all metadata and secondary actions, and only Download / Edit
//     buttons on the right.
//   - Direct click-to-edit Markdown via lazy-loaded TipTap RichMarkdownEditor
//     with inline borderless title, debounced coalesced autosave (with 409
//     conflict recovery), named checkpoints, raw source toggle, and floating TOC.
//   - First-class viewers for PDF (full-bleed), Office docs, multi-sheet
//     Excel/CSV tables, zoomable Images, and Code/Text.
//   - Slide-over drawers for Version History and RAG & Details (Chunks,
//     Extracted Text, Backlinks & Info).

import { lazy, Suspense, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import {
  Album02Icon,
  AlertCircleIcon,
  ArrowDown01Icon,
  ArrowLeft02Icon,
  ArrowRightDoubleIcon,
  Copy01Icon,
  Delete02Icon,
  Download01Icon,
  FloppyDiskIcon,
  HistoryIcon,
  Layers01Icon,
  Link01Icon,
  PencilEdit01Icon,
  RefreshIcon,
  RotateCcwIcon,
  SearchAddIcon,
  SearchMinusIcon,
  SourceCodeIcon,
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
import { Input } from "@guild/ui/components/input";
import { NavigationProgress, Skeleton } from "@guild/ui/components/skeleton";
import { Spinner } from "@guild/ui/components/spinner";
import {
  deleteSpaceDocument,
  discardSpaceDocumentDraft,
  downloadSpaceOriginal,
  fetchSpaceOriginalBlob,
  getSpaceDocument,
  getSpaceDocumentMarkdown,
  listSpaceDocumentChunks,
  reindexSpaceDocument,
  replaceSpaceDocument,
  restoreSpaceDocument,
  restoreSpaceDocumentVersion,
  saveSpaceDocumentDraft,
  saveSpaceMarkdown,
  updateSpaceDocument,
  type DocumentDetail,
  type SpaceChunk,
  type SpaceDocument,
  type SpaceDocumentVersion,
} from "../../lib/api/spaces";
import { ApiError } from "../../lib/api/request";
import { formatBytes } from "../../lib/format";
import { useMemberProfile } from "../../lib/profile-store";
import { relativeTime } from "../../lib/relative-time";
import { AccessIcon } from "./access-pill";
import { extractImageOnlyDropFiles, isImageOnlyDrag } from "./editor/space-asset-url";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import { RagDetailsDrawer, type RagDrawerTab, VersionHistoryDrawer } from "./DocumentDrawers";
import type { TocHeading, WikiDocItem } from "./editor/RichMarkdownEditor";
import {
  classifyDocument,
  isDelimitedFile,
  isIndexingStatus,
  resolveActiveVersionMetadata,
  statusLabel,
} from "./file-helpers";
import { PdfViewer } from "./PdfViewer";
import { ProgressiveMarkdown } from "./ProgressiveMarkdown";
import { SheetTableViewer } from "./SheetTableViewer";
import type { SpaceWorkspaceNavigateTarget } from "./SpacesPage";
import { spacesRoutePath, type SpaceDocPanel } from "./spaces-route";
import {
  type DocumentSaveState,
  getCachedDocumentDetail,
  getCachedDocumentMarkdown,
  getCachedOriginalBytes,
  getCachedOriginalText,
  getInFlightDraftFlush,
  getSpacesCacheEpoch,
  invalidateCachedDocumentDetail,
  isCachedDocumentDetailFresh,
  mergeSpaceEventDocumentDetail,
  resolveHydratedDraftBaseline,
  setCachedDocumentDetail,
  setCachedDocumentMarkdown,
  setCachedOriginalBytes,
  setCachedOriginalText,
  shouldAdvanceCleanBaselineOnSpaceEvent,
  shouldPreserveLocalDraftBuffer,
  subscribeSpaceEvents,
  trackInFlightDraftFlush,
} from "./spaces-store";

const RichMarkdownEditor = lazy(() => import("./editor/RichMarkdownEditor"));

const DRAFT_AUTOSAVE_DEBOUNCE_MS = 1000;

type SaveState = DocumentSaveState;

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
  spaceId: string;
  spaceName?: string;
  surface?: "space" | "project";
  accessSummary?: string;
  docId: string;
  folderPath?: { id: string; name: string }[];
  spaceDocs?: WikiDocItem[];
  versionId?: string | null;
  mode?: "view" | "edit";
  chunk?: number | null;
  page?: number | null;
  panel?: SpaceDocPanel | null;
  showDeleted?: boolean;
  isAdmin?: boolean;
  spaceDeleted?: boolean;
  sidebarCollapsed?: boolean;
  onToggleSidebar?: () => void;
  onOpenShare?: () => void;
  onBack?: () => void;
  onNavigate: (next: SpaceWorkspaceNavigateTarget, opts?: { replace?: boolean }) => void;
  onDeleted?: () => void;
  onRestored?: (doc: SpaceDocument) => void;
  onUpdated?: () => void;
  headerActions?: React.ReactNode;
  spaceBanner?: React.ReactNode;
}

function CitedChunkChip({ chunk, onClear }: { chunk: SpaceChunk; onClear: () => void }) {
  return (
    <div className="flex shrink-0 items-center justify-between gap-2 border-b border-border/70 bg-amber-500/10 px-4 py-1.5 text-sm text-amber-800 dark:text-amber-300">
      <FadeText className="flex-1">
        Highlighting chunk #{chunk.chunk_index}
        {chunk.heading_path ? ` · ${chunk.heading_path}` : ""}
      </FadeText>
      <button
        type="button"
        onClick={onClear}
        className="shrink-0 rounded px-1.5 py-0.5 text-sm font-medium transition-colors hover:bg-amber-500/20"
      >
        Clear
      </button>
    </div>
  );
}

function HighlightedCodePre({ text, cited }: { text: string; cited: string | null }) {
  const markRef = useRef<HTMLElement | null>(null);
  const match = useMemo(() => {
    if (!cited) return null;
    const probe = cited.trim();
    if (probe.length < 6) return null;
    const exactIdx = text.indexOf(probe);
    if (exactIdx >= 0) return { start: exactIdx, end: exactIdx + probe.length };
    const firstLine = probe
      .split("\n")
      .map((l) => l.trim())
      .find((l) => l.length >= 12);
    if (firstLine) {
      const idx = text.indexOf(firstLine);
      if (idx >= 0) return { start: idx, end: Math.min(text.length, idx + probe.length) };
    }
    return null;
  }, [text, cited]);

  useEffect(() => {
    if (match && markRef.current) {
      markRef.current.scrollIntoView({ behavior: "smooth", block: "center" });
    }
  }, [match]);

  if (!match) {
    return (
      <pre
        data-scrollable
        className="overflow-x-auto overscroll-none p-4 font-mono text-sm leading-relaxed text-foreground"
      >
        {text}
      </pre>
    );
  }
  return (
    <pre
      data-scrollable
      className="overflow-x-auto overscroll-none p-4 font-mono text-sm leading-relaxed text-foreground"
    >
      {text.slice(0, match.start)}
      <mark ref={markRef} className="rounded-xs bg-amber-400/25 text-inherit ring-1 ring-amber-500/50">
        {text.slice(match.start, match.end)}
      </mark>
      {text.slice(match.end)}
    </pre>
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
          <DialogDescription className="text-sm">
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
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" size="sm" disabled={saving}>
              {saving && <Spinner className="size-3.5" />}
              Save checkpoint
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function DocumentSkeleton({
  isProject,
  rootTitle,
  sidebarCollapsed,
  onToggleSidebar,
  onBack,
  spaceBanner,
}: {
  isProject: boolean;
  rootTitle: string;
  sidebarCollapsed: boolean;
  onToggleSidebar?: () => void;
  onBack?: () => void;
  spaceBanner?: React.ReactNode;
}) {
  return (
    <div aria-busy="true" className="relative flex min-h-0 flex-1 flex-col bg-background">
      <NavigationProgress label="Loading document" />
      <div
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/70 bg-background px-3 sm:px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-1.5">
          <MobileShellHeaderLeading />
          {onBack && (
            <button
              type="button"
              onClick={onBack}
              className="inline-flex h-8 min-w-0 items-center gap-1 rounded-md px-1.5 text-sm font-medium text-muted-foreground hover:bg-accent hover:text-foreground md:hidden"
            >
              <Icon icon={ArrowLeft02Icon} className="size-4 shrink-0" />
              <FadeText>{rootTitle}</FadeText>
            </button>
          )}
          {onToggleSidebar && sidebarCollapsed && (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              onClick={onToggleSidebar}
              title={isProject ? "Show workspace tree" : "Show space tree"}
              aria-label={isProject ? "Show workspace tree" : "Show space tree"}
              className="hidden size-7 shrink-0 text-muted-foreground hover:text-foreground md:inline-flex"
            >
              <Icon icon={ArrowRightDoubleIcon} className="size-4" />
            </Button>
          )}
          <Skeleton className="hidden h-3.5 w-32 md:block" />
        </div>
      </div>
      {spaceBanner}
      <div className="min-h-0 flex-1 overflow-hidden">
        <div className="mx-auto w-full max-w-3xl space-y-6 px-4 py-8 sm:px-10 sm:py-12">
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
  );
}

export function DocumentViewer({
  spaceId,
  spaceName,
  surface = "space",
  accessSummary,
  docId,
  folderPath = [],
  spaceDocs = [],
  versionId,
  mode,
  chunk,
  page,
  panel,
  showDeleted = false,
  isAdmin,
  spaceDeleted = false,
  sidebarCollapsed = false,
  onToggleSidebar,
  onOpenShare,
  onBack,
  onNavigate,
  onDeleted,
  onRestored,
  onUpdated,
  headerActions,
  spaceBanner,
}: DocumentViewerProps) {
  const me = useMemberProfile();
  const effectiveIsAdmin = isAdmin !== undefined ? isAdmin : me?.role === "admin";
  const isProject = surface === "project";
  const showShare = !isProject && !spaceDeleted && Boolean(onOpenShare);

  const [detail, setDetail] = useState<DocumentDetail | null>(() =>
    getInFlightDraftFlush(spaceId, docId) ? null : getCachedDocumentDetail(spaceId, docId, showDeleted),
  );
  const detailRef = useRef<DocumentDetail | null>(detail);
  detailRef.current = detail;
  const [loading, setLoading] = useState(() => detail === null);
  const [navigating, setNavigating] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const displayedFolderPathRef = useRef(folderPath);
  if (!detail || detail.document.id === docId) {
    displayedFolderPathRef.current = folderPath;
  }
  const displayedFolderPath = displayedFolderPathRef.current;

  // URL-driven slide-over panels (`?panel=history|chunks|parsed`)
  const historyOpen = panel === "history";
  const ragDrawerOpen = panel === "chunks" || panel === "parsed";
  const [ragDrawerInfoOverride, setRagDrawerInfoOverride] = useState(false);
  const ragDrawerTab: RagDrawerTab = panel === "parsed" ? "extracted" : ragDrawerInfoOverride ? "info" : "chunks";

  useEffect(() => {
    if (panel !== "chunks") {
      setRagDrawerInfoOverride(false);
    }
  }, [panel]);

  const setUrlPanel = useCallback(
    (nextPanel: SpaceDocPanel | null, opts?: { replace?: boolean }) => {
      onNavigate(
        {
          spaceId,
          docId,
          folderId: null,
          versionId: versionId ?? null,
          mode,
          chunk: chunk ?? null,
          page: page ?? null,
          panel: nextPanel,
        },
        opts,
      );
    },
    [onNavigate, spaceId, docId, versionId, mode, chunk, page],
  );

  const [checkpointOpen, setCheckpointOpen] = useState(false);
  const [savingCheckpoint, setSavingCheckpoint] = useState(false);
  const [permanentDeleteConfirmOpen, setPermanentDeleteConfirmOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [restoringDoc, setRestoringDoc] = useState(false);
  const [headerContextPoint, setHeaderContextPoint] = useState<ContextMenuPoint | null>(null);

  // Markdown editor & autosave state
  const [titleDraft, setTitleDraft] = useState("");
  const [markdownSeed, setMarkdownSeed] = useState("");
  const [editorResetKey, setEditorResetKey] = useState(0);
  const [rawSourceMode, setRawSourceMode] = useState(false);
  const [saveState, setSaveState] = useState<SaveState>("idle");
  const [conflictMessage, setConflictMessage] = useState<string | null>(null);
  const [headings, setHeadings] = useState<TocHeading[]>([]);

  const contentDraftRef = useRef("");
  const titleDraftRef = useRef("");
  const publishedContentRef = useRef("");
  const publishedTitleRef = useRef("");
  const lastSavedDraftContentRef = useRef("");
  const lastSavedDraftTitleRef = useRef("");
  const lastKnownUpdatedAtRef = useRef<string | undefined>(undefined);
  const draftBaseVersionNumRef = useRef<number | null>(null);
  const autosaveTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const draftInFlightRef = useRef(false);
  const draftOpSeqRef = useRef(0);
  const draftSavePromiseRef = useRef<Promise<void> | null>(null);
  const staleOmittedMarkdownRef = useRef<{ versionNum: number; message: string } | null>(null);
  const saveStateRef = useRef<SaveState>("idle");
  saveStateRef.current = saveState;
  const isEditModeRef = useRef(false);
  const hasUnpublishedDraftRef = useRef(false);
  hasUnpublishedDraftRef.current = Boolean(detail?.draft);
  const pendingDraftRef = useRef<{
    spaceId: string;
    documentId: string;
    title: string;
    markdown: string;
    baseVersionNum: number;
    baseUpdatedAt?: string;
    dirty: boolean;
  }>({
    spaceId,
    documentId: docId,
    title: "",
    markdown: "",
    baseVersionNum: 0,
    baseUpdatedAt: undefined,
    dirty: false,
  });
  const [discardingDraft, setDiscardingDraft] = useState(false);

  // Highlight / deep-cited chunk state
  const [fetchedCitedChunk, setFetchedCitedChunk] = useState<SpaceChunk | null>(null);
  const [activeHighlightChunk, setActiveHighlightChunk] = useState<SpaceChunk | null>(null);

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
  const editorImageDropRef = useRef<((files: File[], coords?: { clientX: number; clientY: number }) => void) | null>(
    null,
  );
  const registerEditorImageDropHandler = useCallback(
    (fn: ((files: File[], coords?: { clientX: number; clientY: number }) => void) | null) => {
      editorImageDropRef.current = fn;
    },
    [],
  );
  const handleEditorImageDropHandled = useCallback(() => {
    editorImageDragDepthRef.current = 0;
    setIsDraggingEditorImage(false);
  }, []);
  const editorImageDragDepthRef = useRef(0);
  const [isDraggingEditorImage, setIsDraggingEditorImage] = useState(false);
  const detailFetchSeqRef = useRef(0);
  const docSessionSeqRef = useRef(0);

  const clearAutosaveTimer = useCallback(() => {
    if (autosaveTimerRef.current !== null) {
      clearTimeout(autosaveTimerRef.current);
      autosaveTimerRef.current = null;
    }
  }, []);

  const flushPendingDraft = useCallback(
    (opts?: { immediate?: boolean }) => {
      const pending = pendingDraftRef.current;
      if (!pending.dirty || !pending.spaceId || !pending.documentId) return;
      clearAutosaveTimer();
      const snapshot = { ...pending };
      pendingDraftRef.current = { ...pending, dirty: false };
      // Immediately drop any pre-flush cached snapshot so a rapid revisit cannot
      // hydrate stale content before the server persists this flushed draft.
      invalidateCachedDocumentDetail(snapshot.spaceId, snapshot.documentId);
      const sendFlush = () =>
        saveSpaceDocumentDraft(
          snapshot.spaceId,
          snapshot.documentId,
          {
            title: snapshot.title,
            content: snapshot.markdown,
            base_version_num: snapshot.baseVersionNum,
            ...(snapshot.baseUpdatedAt ? { base_updated_at: snapshot.baseUpdatedAt } : {}),
          },
          { keepalive: true },
        ).then(
          () => undefined,
          () => undefined,
        );
      draftOpSeqRef.current += 1;
      const prevInFlight = opts?.immediate ? null : draftSavePromiseRef.current;
      const flushPromise: Promise<void> = (
        prevInFlight ? prevInFlight.then(sendFlush, sendFlush) : sendFlush()
      ).finally(() => {
        if (draftSavePromiseRef.current === flushPromise) {
          draftSavePromiseRef.current = null;
        }
      });
      draftSavePromiseRef.current = flushPromise;
      trackInFlightDraftFlush(snapshot.spaceId, snapshot.documentId, flushPromise);
    },
    [clearAutosaveTimer],
  );

  const hydrateEditorBuffer = useCallback(
    (d: Pick<DocumentDetail, "document" | "versions" | "markdown_content" | "draft">, forceBump = false) => {
      clearAutosaveTimer();
      const publishedTitle = d.document.title;
      const publishedContent = d.markdown_content;
      const baseline = resolveHydratedDraftBaseline(d);

      publishedTitleRef.current = publishedTitle;
      publishedContentRef.current = publishedContent;
      draftBaseVersionNumRef.current = baseline.expectedVersionNum;
      lastKnownUpdatedAtRef.current = baseline.expectedUpdatedAt;

      const activeTitle = d.draft ? d.draft.title || publishedTitle : publishedTitle;
      const activeContent = d.draft ? d.draft.content : publishedContent;

      setTitleDraft(activeTitle);
      titleDraftRef.current = activeTitle;
      contentDraftRef.current = activeContent;
      lastSavedDraftTitleRef.current = activeTitle;
      lastSavedDraftContentRef.current = activeContent;
      pendingDraftRef.current = {
        spaceId,
        documentId: docId,
        title: activeTitle,
        markdown: activeContent,
        baseVersionNum: baseline.expectedVersionNum,
        baseUpdatedAt: baseline.expectedUpdatedAt,
        dirty: false,
      };
      const nextSaveState: SaveState = baseline.isStale ? "conflict" : d.draft ? "draft_saved" : "idle";
      hasUnpublishedDraftRef.current = Boolean(d.draft);
      saveStateRef.current = nextSaveState;
      setMarkdownSeed(activeContent);
      setConflictMessage(baseline.conflictMessage);
      setSaveState(nextSaveState);
      if (forceBump) {
        setEditorResetKey((k) => k + 1);
      }
    },
    [clearAutosaveTimer, spaceId, docId],
  );

  const showDeletedRef = useRef(showDeleted);
  showDeletedRef.current = showDeleted;

  const resetTransientDocView = useCallback(() => {
    setPdfBytes(null);
    setPdfLoading(false);
    setImageUrl(null);
    setRawText(null);
    setVersionMarkdown(null);
    setRawSourceMode(false);
    setHeadings([]);
    setImageZoom(1);
    setFetchedCitedChunk(null);
    setActiveHighlightChunk(null);
  }, []);

  const fetchDetail = useCallback(
    async (opts?: { forceHydrate?: boolean; resetViewOnCommit?: boolean; silent?: boolean }) => {
      const seq = ++detailFetchSeqRef.current;
      const epoch = getSpacesCacheEpoch();
      try {
        const pendingFlush = getInFlightDraftFlush(spaceId, docId);
        if (pendingFlush) {
          await pendingFlush;
          if (seq !== detailFetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
        }
        const res = showDeletedRef.current
          ? await getSpaceDocument(spaceId, docId, { includeDeleted: true })
          : await getSpaceDocument(spaceId, docId);
        if (seq !== detailFetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
        setCachedDocumentDetail(spaceId, docId, showDeletedRef.current, res, epoch);
        staleOmittedMarkdownRef.current = null;
        if (opts?.resetViewOnCommit) {
          resetTransientDocView();
        }
        setDetail(res);
        setError(null);

        const preserveLocalDraft = shouldPreserveLocalDraftBuffer({
          isEditMode: isEditModeRef.current,
          saveState: saveStateRef.current,
          hasUnpublishedDraft: hasUnpublishedDraftRef.current,
          draftInFlight: draftInFlightRef.current,
          pendingDirty: pendingDraftRef.current.dirty,
          contentDiffersFromSaved: contentDraftRef.current !== lastSavedDraftContentRef.current,
          titleDiffersFromSaved: titleDraftRef.current !== lastSavedDraftTitleRef.current,
        });

        if (opts?.forceHydrate || !preserveLocalDraft) {
          if (opts?.forceHydrate) {
            hydrateEditorBuffer(res, true);
          } else {
            const baseline = resolveHydratedDraftBaseline(res);
            publishedTitleRef.current = res.document.title;
            publishedContentRef.current = res.markdown_content;
            draftBaseVersionNumRef.current = baseline.expectedVersionNum;
            lastKnownUpdatedAtRef.current = baseline.expectedUpdatedAt;
            if (!isEditModeRef.current) {
              hydrateEditorBuffer(res, false);
            }
          }
        } else {
          publishedTitleRef.current = res.document.title;
          publishedContentRef.current = res.markdown_content;
        }
      } catch (err: unknown) {
        if (seq !== detailFetchSeqRef.current || epoch !== getSpacesCacheEpoch()) return;
        const isNotFoundOrForbidden = err instanceof ApiError && (err.status === 404 || err.status === 403);
        if (opts?.silent && !isNotFoundOrForbidden) {
          return;
        }
        if (isNotFoundOrForbidden) {
          invalidateCachedDocumentDetail(spaceId, docId);
        }
        setDetail(null);
        setError(err instanceof Error ? err.message : "Could not load document.");
      } finally {
        if (seq === detailFetchSeqRef.current) {
          setLoading(false);
          setNavigating(false);
        }
      }
    },
    [spaceId, docId, hydrateEditorBuffer, resetTransientDocView],
  );

  // If the user enables Show deleted while on an unloaded/404 document error state, retry loading it
  // without disturbing an already-loaded active document or in-progress editor buffer.
  useEffect(() => {
    if (showDeleted && error && !detail) {
      setLoading(true);
      void fetchDetail({ forceHydrate: true });
    }
  }, [showDeleted, error, detail, fetchDetail]);

  // Switch documents using the same transition pattern as thread switching:
  //   - Cache hit: swap synchronously with zero skeleton/progress bar, then silently reconcile.
  //   - Warm switch (another document already on screen): keep the previous document visible
  //     with a single top progress band until the target lands, then swap atomically.
  //   - Cold load (nothing on screen yet): render the layout skeleton until the document arrives.
  // Always flushes any pending dirty draft for the outgoing document before switching.
  useEffect(() => {
    docSessionSeqRef.current += 1;
    draftOpSeqRef.current += 1;
    clearAutosaveTimer();
    draftInFlightRef.current = false;
    draftSavePromiseRef.current = null;
    staleOmittedMarkdownRef.current = null;

    const hasPendingFlush = getInFlightDraftFlush(spaceId, docId) !== null;
    const cached = hasPendingFlush ? null : getCachedDocumentDetail(spaceId, docId, showDeletedRef.current);
    if (cached) {
      const switchingDoc = detailRef.current?.document.id !== cached.document.id;
      if (switchingDoc) {
        resetTransientDocView();
      }
      setDetail(cached);
      setError(null);
      setLoading(false);
      setNavigating(false);
      hydrateEditorBuffer(cached, switchingDoc);
      if (!isCachedDocumentDetailFresh(spaceId, docId, showDeletedRef.current)) {
        void fetchDetail({ forceHydrate: false, silent: true });
      }
    } else if (detailRef.current !== null) {
      hasUnpublishedDraftRef.current = false;
      saveStateRef.current = "idle";
      draftBaseVersionNumRef.current = null;
      lastKnownUpdatedAtRef.current = undefined;
      setError(null);
      setLoading(false);
      setNavigating(true);
      void fetchDetail({ forceHydrate: true, resetViewOnCommit: true });
    } else {
      hasUnpublishedDraftRef.current = false;
      saveStateRef.current = "idle";
      draftBaseVersionNumRef.current = null;
      lastKnownUpdatedAtRef.current = undefined;
      resetTransientDocView();
      setConflictMessage(null);
      setSaveState("idle");
      setError(null);
      setLoading(true);
      setNavigating(false);
      void fetchDetail({ forceHydrate: true, resetViewOnCommit: true });
    }

    return () => {
      docSessionSeqRef.current += 1;
      draftOpSeqRef.current += 1;
      detailFetchSeqRef.current += 1;
      flushPendingDraft();
      clearAutosaveTimer();
    };
  }, [spaceId, docId, fetchDetail, clearAutosaveTimer, flushPendingDraft, hydrateEditorBuffer, resetTransientDocView]);

  // Best-effort flush on tab close/backgrounding so recent edits inside the debounce window aren't lost.
  useEffect(() => {
    const onPageHide = () => flushPendingDraft({ immediate: true });
    window.addEventListener("pagehide", onPageHide);
    return () => window.removeEventListener("pagehide", onPageHide);
  }, [flushPendingDraft]);

  // Apply authoritative WebSocket space_event frames directly without HTTP refetches.
  useEffect(() => {
    return subscribeSpaceEvents((event) => {
      if (event.space_id !== spaceId) return;
      if (detailRef.current && detailRef.current.document.id !== docId) return;
      if (event.kind === "space_deleted") {
        clearAutosaveTimer();
        pendingDraftRef.current.dirty = false;
        hasUnpublishedDraftRef.current = false;
        if (showDeleted && event.space?.deleted_at) {
          setDetail((prev) => (prev ? mergeSpaceEventDocumentDetail(prev, event) : prev));
          if (isEditModeRef.current) {
            isEditModeRef.current = false;
            onNavigate(
              {
                spaceId,
                docId,
                folderId: null,
                versionId: versionId ?? null,
                mode: "view",
                chunk: chunk ?? null,
                page: page ?? null,
                panel: panel ?? null,
              },
              { replace: true },
            );
          }
          return;
        }
        setDetail(null);
        setError("This space was deleted.");
        return;
      }

      if (
        (event.kind === "folder_created" ||
          event.kind === "folder_updated" ||
          event.kind === "folder_deleted" ||
          event.kind === "tree_reordered") &&
        Array.isArray(event.documents)
      ) {
        const found = event.documents.find((d) => d.id === docId) as SpaceDocument | undefined;
        if (!found || (!showDeleted && found.deleted_at)) {
          clearAutosaveTimer();
          pendingDraftRef.current.dirty = false;
          hasUnpublishedDraftRef.current = false;
          setDetail(null);
          setError("This document was deleted.");
          return;
        }
        setDetail((prev) => (prev ? mergeSpaceEventDocumentDetail(prev, event) : prev));
        if (found.deleted_at && isEditModeRef.current) {
          clearAutosaveTimer();
          pendingDraftRef.current.dirty = false;
          isEditModeRef.current = false;
          onNavigate(
            {
              spaceId,
              docId,
              folderId: null,
              versionId: versionId ?? null,
              mode: "view",
              chunk: chunk ?? null,
              page: page ?? null,
              panel: panel ?? null,
            },
            { replace: true },
          );
        }
        return;
      }

      const matchesDoc = event.document_id === docId || event.document?.id === docId;
      if (event.space) {
        if (!matchesDoc) {
          setDetail((prev) =>
            prev
              ? mergeSpaceEventDocumentDetail(prev, {
                  space_id: event.space_id,
                  kind: "space_updated",
                  space: event.space,
                })
              : prev,
          );
        }
        if (event.space.can_edit === false && isEditModeRef.current) {
          clearAutosaveTimer();
          pendingDraftRef.current.dirty = false;
          isEditModeRef.current = false;
          onNavigate(
            {
              spaceId,
              docId,
              folderId: null,
              versionId: versionId ?? null,
              mode: "view",
              chunk: chunk ?? null,
              page: page ?? null,
              panel: panel ?? null,
            },
            { replace: true },
          );
        }
      }

      if (!matchesDoc) return;

      if (event.kind === "document_deleted") {
        clearAutosaveTimer();
        pendingDraftRef.current.dirty = false;
        hasUnpublishedDraftRef.current = false;
        if (showDeleted && event.document?.deleted_at) {
          setDetail((prev) => (prev ? mergeSpaceEventDocumentDetail(prev, event) : prev));
          if (isEditModeRef.current) {
            isEditModeRef.current = false;
            onNavigate(
              {
                spaceId,
                docId,
                folderId: null,
                versionId: versionId ?? null,
                mode: "view",
                chunk: chunk ?? null,
                page: page ?? null,
                panel: panel ?? null,
              },
              { replace: true },
            );
          }
          return;
        }
        setDetail(null);
        setError("This document was deleted.");
        return;
      }

      if (event.kind === "document_updated") {
        const incomingDoc = event.document as SpaceDocument | undefined;
        const incomingMarkdown = typeof event.markdown === "string" ? event.markdown : undefined;

        setDetail((prev) => (prev ? mergeSpaceEventDocumentDetail(prev, event) : prev));

        const preserveLocalDraft = shouldPreserveLocalDraftBuffer({
          isEditMode: isEditModeRef.current,
          saveState: saveStateRef.current,
          hasUnpublishedDraft: hasUnpublishedDraftRef.current,
          draftInFlight: draftInFlightRef.current,
          pendingDirty: pendingDraftRef.current.dirty,
          contentDiffersFromSaved: contentDraftRef.current !== lastSavedDraftContentRef.current,
          titleDiffersFromSaved: titleDraftRef.current !== lastSavedDraftTitleRef.current,
        });

        const canAdvanceCleanBaseline =
          !incomingDoc ||
          shouldAdvanceCleanBaselineOnSpaceEvent(incomingDoc, incomingMarkdown, draftBaseVersionNumRef.current);

        if (incomingDoc) {
          if (incomingMarkdown !== undefined) {
            staleOmittedMarkdownRef.current = null;
          }
          if (!preserveLocalDraft) {
            if (canAdvanceCleanBaseline) {
              publishedTitleRef.current = incomingDoc.title;
              lastKnownUpdatedAtRef.current = incomingDoc.updated_at;
              draftBaseVersionNumRef.current = incomingDoc.current_version_num;
            } else {
              const largeRevisionMessage = `A newer large revision (v${incomingDoc.current_version_num}) was published. Reload to view the latest content before editing.`;
              staleOmittedMarkdownRef.current = {
                versionNum: incomingDoc.current_version_num,
                message: largeRevisionMessage,
              };
              saveStateRef.current = "conflict";
              setSaveState("conflict");
              setConflictMessage(largeRevisionMessage);
            }
          } else {
            publishedTitleRef.current = incomingDoc.title;
            if (
              saveStateRef.current !== "publishing" &&
              draftBaseVersionNumRef.current !== null &&
              draftBaseVersionNumRef.current > 0 &&
              incomingDoc.current_version_num > draftBaseVersionNumRef.current
            ) {
              const largeRevisionMessage = `A newer large revision (v${incomingDoc.current_version_num}) was published. Reload to view the latest content before editing.`;
              if (!canAdvanceCleanBaseline) {
                staleOmittedMarkdownRef.current = {
                  versionNum: incomingDoc.current_version_num,
                  message: largeRevisionMessage,
                };
              }
              saveStateRef.current = "conflict";
              setSaveState("conflict");
              setConflictMessage(
                !canAdvanceCleanBaseline
                  ? largeRevisionMessage
                  : `Another collaborator published newer changes (v${incomingDoc.current_version_num}) since this draft was based on v${draftBaseVersionNumRef.current}.`,
              );
            }
          }
        }
        if (incomingMarkdown !== undefined) {
          publishedContentRef.current = incomingMarkdown;
        }

        if (!preserveLocalDraft && canAdvanceCleanBaseline) {
          const nextTitle = incomingDoc?.title ?? publishedTitleRef.current;
          const nextContent = incomingMarkdown ?? publishedContentRef.current;
          if (incomingDoc) {
            setTitleDraft(nextTitle);
            titleDraftRef.current = nextTitle;
            lastSavedDraftTitleRef.current = nextTitle;
          }
          if (incomingMarkdown !== undefined) {
            contentDraftRef.current = nextContent;
            lastSavedDraftContentRef.current = nextContent;
            setMarkdownSeed(nextContent);
          }
        }
      }
    });
  }, [spaceId, docId, showDeleted, clearAutosaveTimer, onNavigate, versionId, chunk, page, panel]);

  const doc = detail?.document ?? null;
  const isDocTrashed = Boolean(doc?.deleted_at);
  const isReadOnlyTrashed = isDocTrashed || spaceDeleted;
  const effectiveCanEdit = Boolean(detail?.can_edit && !isReadOnlyTrashed);
  const canPermanentlyDelete = effectiveIsAdmin || Boolean(detail?.can_permanently_delete);
  const includeDeletedForRead = Boolean(showDeleted || isReadOnlyTrashed);

  const activeVersion: SpaceDocumentVersion | null = useMemo(() => {
    if (!detail) return null;
    if (versionId) {
      return detail.versions.find((v) => v.id === versionId || String(v.version_num) === versionId) ?? null;
    }
    return detail.versions.find((v) => v.id === detail.document.current_version_id) ?? detail.versions[0] ?? null;
  }, [detail, versionId]);

  const isHistoricalVersion = Boolean(
    activeVersion && doc?.current_version_id && activeVersion.id !== doc.current_version_id,
  );
  const activeMeta = useMemo(
    () => (doc ? resolveActiveVersionMetadata(doc, activeVersion, isHistoricalVersion) : null),
    [doc, activeVersion, isHistoricalVersion],
  );
  const kind = useMemo(() => (activeMeta ? classifyDocument(activeMeta) : null), [activeMeta]);
  const activeIsDelimited = useMemo(() => (activeMeta ? isDelimitedFile(activeMeta) : false), [activeMeta]);
  const activeFileExt = activeMeta?.file_ext ?? "";
  const versionParam = isHistoricalVersion && activeVersion ? String(activeVersion.version_num) : undefined;
  const docReadOpts = useMemo(
    () => (includeDeletedForRead ? { versionId: versionParam, includeDeleted: true } : versionParam),
    [includeDeletedForRead, versionParam],
  );
  const canEnterEditMode = Boolean(kind === "markdown" && effectiveCanEdit && !isHistoricalVersion);
  const isEditMode = Boolean(canEnterEditMode && mode === "edit" && !navigating);
  isEditModeRef.current = isEditMode;
  const isEditableMarkdown = Boolean(kind === "markdown" && isEditMode);

  const titleTextareaRef = useRef<HTMLTextAreaElement | null>(null);
  const titleBeforeFocusRef = useRef<string | null>(null);
  const syncTitleHeight = useCallback(() => {
    const el = titleTextareaRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${el.scrollHeight}px`;
  }, []);

  useLayoutEffect(() => {
    syncTitleHeight();
  }, [titleDraft, isEditableMarkdown, doc?.id, syncTitleHeight]);

  useEffect(() => {
    const el = titleTextareaRef.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(() => syncTitleHeight());
    ro.observe(el);
    return () => ro.disconnect();
  }, [isEditableMarkdown, doc?.id, syncTitleHeight]);

  // When transitioning View <-> Edit mode, flush pending edits when leaving Edit
  // mode and hydrate cleanly from the saved draft or published document when entering.
  const prevEditModeRef = useRef(isEditMode);
  useEffect(() => {
    const enteringEdit = isEditMode && !prevEditModeRef.current;
    const exitingEdit = !isEditMode && prevEditModeRef.current;
    prevEditModeRef.current = isEditMode;
    if (exitingEdit) {
      flushPendingDraft();
    }
    if (enteringEdit && detail) {
      if (staleOmittedMarkdownRef.current) {
        saveStateRef.current = "conflict";
        setSaveState("conflict");
        setConflictMessage(staleOmittedMarkdownRef.current.message);
        setEditorResetKey((k) => k + 1);
      } else {
        hydrateEditorBuffer(detail, true);
      }
    }
  }, [detail, flushPendingDraft, hydrateEditorBuffer, isEditMode]);

  // Fetch historical version markdown if viewing an older version.
  useEffect(() => {
    if (!doc || !isHistoricalVersion || !versionParam) {
      setVersionMarkdown(null);
      return;
    }
    const cached = getCachedDocumentMarkdown(spaceId, doc.id, versionParam, includeDeletedForRead);
    if (cached !== null) {
      setVersionMarkdown(cached);
      return;
    }
    let dead = false;
    const epoch = getSpacesCacheEpoch();
    getSpaceDocumentMarkdown(spaceId, doc.id, docReadOpts)
      .then((text) => {
        if (dead || epoch !== getSpacesCacheEpoch()) return;
        setCachedDocumentMarkdown(spaceId, doc.id, versionParam, includeDeletedForRead, text, epoch);
        setVersionMarkdown(text);
      })
      .catch(() => {
        if (!dead) setVersionMarkdown(null);
      });
    return () => {
      dead = true;
    };
  }, [doc, isHistoricalVersion, versionParam, docReadOpts, spaceId, includeDeletedForRead]);

  // Fetch PDF original bytes lazily when viewing PDF.
  useEffect(() => {
    if (!doc || kind !== "pdf") {
      setPdfBytes(null);
      setPdfLoading(false);
      return;
    }
    const versionKey = versionParam ?? String(doc.current_version_num);
    const cachedBytes = getCachedOriginalBytes(doc.id, versionKey, includeDeletedForRead);
    if (cachedBytes) {
      setPdfBytes(cachedBytes);
      setPdfLoading(false);
      return;
    }
    let dead = false;
    const epoch = getSpacesCacheEpoch();
    setPdfBytes(null);
    setPdfLoading(true);
    fetchSpaceOriginalBlob(doc.id, docReadOpts)
      .then((res) => res.blob.arrayBuffer())
      .then((buf) => {
        if (dead || epoch !== getSpacesCacheEpoch()) return;
        setCachedOriginalBytes(doc.id, versionKey, includeDeletedForRead, buf, epoch);
        setPdfBytes(buf);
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
  }, [doc?.id, doc?.current_version_num, kind, docReadOpts, versionParam, includeDeletedForRead]);

  // Fetch Image original blob as object URL.
  useEffect(() => {
    if (!doc || kind !== "image") {
      setImageUrl(null);
      return;
    }
    let dead = false;
    let objectUrl: string | null = null;
    fetchSpaceOriginalBlob(doc.id, docReadOpts)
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
  }, [doc?.id, doc?.current_version_num, kind, docReadOpts]);

  // Fetch raw text for CSV/TSV and Code/Text files.
  const needsRawText = Boolean(doc && (kind === "code" || (kind === "tabular" && activeIsDelimited)));
  useEffect(() => {
    if (!doc || !needsRawText) {
      setRawText(null);
      return;
    }
    const versionKey = versionParam ?? String(doc.current_version_num);
    const cachedText = getCachedOriginalText(doc.id, versionKey, includeDeletedForRead);
    if (cachedText !== null) {
      setRawText(cachedText);
      return;
    }
    let dead = false;
    const epoch = getSpacesCacheEpoch();
    fetchSpaceOriginalBlob(doc.id, docReadOpts)
      .then(({ blob }) => blob.text())
      .then((text) => {
        if (dead || epoch !== getSpacesCacheEpoch()) return;
        setCachedOriginalText(doc.id, versionKey, includeDeletedForRead, text, epoch);
        setRawText(text);
      })
      .catch(() => {
        if (!dead) setRawText(null);
      });
    return () => {
      dead = true;
    };
  }, [doc?.id, doc?.current_version_num, needsRawText, docReadOpts, versionParam, includeDeletedForRead]);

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
    listSpaceDocumentChunks(spaceId, docId, {
      offset: chunk,
      limit: 1,
      ...(includeDeletedForRead ? { includeDeleted: true } : {}),
    })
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
  }, [chunk, detail, previewCitedChunk, spaceId, docId, includeDeletedForRead]);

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
      let nextContent = opts?.content ?? contentDraftRef.current;
      let nextTitle = opts?.title ?? titleDraftRef.current;

      // If buffer matches both the published document and has no server draft, stay clean.
      const differsFromPublished =
        nextTitle.trim() !== publishedTitleRef.current ||
        (kind === "markdown" && nextContent !== publishedContentRef.current);
      if (!differsFromPublished && !detail?.draft) {
        setSaveState("idle");
        return;
      }

      const effectiveBaseVersionNum = draftBaseVersionNumRef.current ?? doc.current_version_num;
      const effectiveBaseUpdatedAt = lastKnownUpdatedAtRef.current ?? doc.updated_at;
      const isStaleDraft =
        saveStateRef.current === "conflict" ||
        (effectiveBaseVersionNum > 0 && effectiveBaseVersionNum < doc.current_version_num);

      if (
        nextTitle === lastSavedDraftTitleRef.current &&
        nextContent === lastSavedDraftContentRef.current &&
        detail?.draft
      ) {
        if (!isStaleDraft) {
          saveStateRef.current = "draft_saved";
          setSaveState("draft_saved");
        }
        if (opts?.showToast) toast.success("Draft saved");
        return;
      }

      const sessionSeq = docSessionSeqRef.current;
      const opSeq = draftOpSeqRef.current;
      const epoch = getSpacesCacheEpoch();
      clearAutosaveTimer();
      invalidateCachedDocumentDetail(spaceId, doc.id);
      const prevInFlight = draftSavePromiseRef.current;
      // Keep dirty=true while waiting on an in-flight draft save so navigation/unmount
      // cleanup can still flush these queued edits if the editor session ends first.
      pendingDraftRef.current = {
        spaceId,
        documentId: doc.id,
        title: nextTitle,
        markdown: kind === "markdown" ? nextContent : "",
        baseVersionNum: effectiveBaseVersionNum,
        baseUpdatedAt: effectiveBaseUpdatedAt,
        dirty: Boolean(prevInFlight),
      };
      draftInFlightRef.current = true;
      if (!isStaleDraft && saveStateRef.current !== "publishing") {
        saveStateRef.current = "saving_draft";
        setSaveState("saving_draft");
      }

      let resolveTracked!: () => void;
      const trackedPromise = new Promise<void>((resolve) => {
        resolveTracked = resolve;
      });
      draftSavePromiseRef.current = trackedPromise;
      trackInFlightDraftFlush(spaceId, doc.id, trackedPromise);

      try {
        if (prevInFlight) {
          await prevInFlight;
          if (sessionSeq !== docSessionSeqRef.current || opSeq !== draftOpSeqRef.current) return;
          nextTitle = titleDraftRef.current;
          nextContent = contentDraftRef.current;
          pendingDraftRef.current = {
            spaceId,
            documentId: doc.id,
            title: nextTitle,
            markdown: kind === "markdown" ? nextContent : "",
            baseVersionNum: effectiveBaseVersionNum,
            baseUpdatedAt: effectiveBaseUpdatedAt,
            dirty: false,
          };
        }

        const savedDraft = await saveSpaceDocumentDraft(spaceId, doc.id, {
          title: nextTitle,
          content: kind === "markdown" ? nextContent : "",
          base_version_num: effectiveBaseVersionNum,
          ...(effectiveBaseUpdatedAt ? { base_updated_at: effectiveBaseUpdatedAt } : {}),
        });
        if (sessionSeq !== docSessionSeqRef.current || opSeq !== draftOpSeqRef.current) {
          invalidateCachedDocumentDetail(spaceId, doc.id);
          return;
        }

        lastSavedDraftTitleRef.current = nextTitle;
        lastSavedDraftContentRef.current = nextContent;
        hasUnpublishedDraftRef.current = true;
        setDetail((prev) => {
          if (!prev || prev.document.id !== doc.id) return prev;
          const next = { ...prev, draft: savedDraft };
          setCachedDocumentDetail(spaceId, doc.id, showDeletedRef.current, next, epoch);
          return next;
        });

        if (saveStateRef.current === "publishing") {
          return;
        }
        if (contentDraftRef.current !== nextContent || titleDraftRef.current !== nextTitle) {
          if (!isStaleDraft) {
            saveStateRef.current = "dirty";
            setSaveState("dirty");
          }
          autosaveTimerRef.current = setTimeout(() => {
            if (sessionSeq !== docSessionSeqRef.current || opSeq !== draftOpSeqRef.current) return;
            void saveDraftNow();
          }, DRAFT_AUTOSAVE_DEBOUNCE_MS);
        } else if (!isStaleDraft) {
          saveStateRef.current = "draft_saved";
          setSaveState("draft_saved");
        }
        if (opts?.showToast) {
          toast.success("Draft saved");
        }
      } catch (err: unknown) {
        if (sessionSeq !== docSessionSeqRef.current || opSeq !== draftOpSeqRef.current) return;
        if (
          titleDraftRef.current !== lastSavedDraftTitleRef.current ||
          (kind === "markdown" && contentDraftRef.current !== lastSavedDraftContentRef.current)
        ) {
          pendingDraftRef.current = {
            spaceId,
            documentId: doc.id,
            title: titleDraftRef.current,
            markdown: kind === "markdown" ? contentDraftRef.current : "",
            baseVersionNum: effectiveBaseVersionNum,
            baseUpdatedAt: effectiveBaseUpdatedAt,
            dirty: true,
          };
        }
        if (!isStaleDraft && saveStateRef.current !== "publishing") {
          saveStateRef.current = "error";
          setSaveState("error");
        }
        if (opts?.showToast) {
          toast.error("Could not save draft", {
            description: err instanceof Error ? err.message : String(err),
          });
        }
      } finally {
        resolveTracked();
        if (draftSavePromiseRef.current === trackedPromise) {
          draftSavePromiseRef.current = null;
          draftInFlightRef.current = false;
        } else if (sessionSeq === docSessionSeqRef.current && opSeq === draftOpSeqRef.current) {
          draftInFlightRef.current = false;
        }
      }
    },
    [doc, isEditMode, kind, detail?.draft, clearAutosaveTimer, spaceId],
  );

  const scheduleDraftAutosave = useCallback(() => {
    if (!isEditMode || saveStateRef.current === "publishing") return;
    if (saveStateRef.current !== "conflict") {
      saveStateRef.current = "dirty";
      setSaveState("dirty");
    }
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
      const sessionSeq = docSessionSeqRef.current;
      const epoch = getSpacesCacheEpoch();
      clearAutosaveTimer();

      const nextContent = contentDraftRef.current;
      const nextTitle = titleDraftRef.current.trim() || doc.title;
      const expectedBaseVersionNum = draftBaseVersionNumRef.current ?? doc.current_version_num;
      const expectedBaseUpdatedAt = lastKnownUpdatedAtRef.current ?? doc.updated_at;
      const coalesce = opts?.coalesce ?? true;
      const forceOverwrite = Boolean(opts?.forceOverwrite);

      const contentChanged = kind === "markdown" && nextContent !== publishedContentRef.current;
      const titleChanged = nextTitle !== publishedTitleRef.current;

      if (coalesce && !contentChanged && !titleChanged) {
        pendingDraftRef.current.dirty = false;
        draftOpSeqRef.current += 1;
        const inFlightPromise = draftSavePromiseRef.current;
        const hadInFlight = inFlightPromise !== null;
        if (inFlightPromise) {
          await inFlightPromise.catch(() => {});
        }
        if (detail?.draft || hasUnpublishedDraftRef.current || hadInFlight) {
          await discardSpaceDocumentDraft(spaceId, doc.id).catch(() => {});
          if (sessionSeq === docSessionSeqRef.current) {
            setDetail((prev) => (prev && prev.document.id === doc.id ? { ...prev, draft: null } : prev));
          }
        }
        if (sessionSeq !== docSessionSeqRef.current) return true;
        draftBaseVersionNumRef.current = doc.current_version_num;
        lastKnownUpdatedAtRef.current = doc.updated_at;
        hasUnpublishedDraftRef.current = false;
        saveStateRef.current = "idle";
        setConflictMessage(null);
        setSaveState("idle");
        if (opts?.exitAfter) {
          setRawSourceMode(false);
          onNavigate({ spaceId, docId: doc.id, folderId: null, mode: "view" });
        }
        return true;
      }

      const staleBaseline =
        !forceOverwrite &&
        draftBaseVersionNumRef.current !== null &&
        draftBaseVersionNumRef.current > 0 &&
        draftBaseVersionNumRef.current < doc.current_version_num;

      saveStateRef.current = "publishing";
      setSaveState("publishing");
      try {
        if (draftSavePromiseRef.current) {
          await draftSavePromiseRef.current.catch(() => {});
        }
        let updatedDoc = doc;
        if (kind === "markdown" && (!coalesce || contentChanged)) {
          updatedDoc = await saveSpaceMarkdown(spaceId, doc.id, {
            content: nextContent,
            title: titleChanged ? nextTitle : undefined,
            note: opts?.note,
            coalesce,
            expected_updated_at: forceOverwrite ? undefined : expectedBaseUpdatedAt,
            expected_version_num: forceOverwrite || !expectedBaseVersionNum ? undefined : expectedBaseVersionNum,
          });
        } else if (titleChanged) {
          if (staleBaseline) {
            throw new ApiError("conflict", "Document changed elsewhere", 409);
          }
          updatedDoc = await updateSpaceDocument(spaceId, doc.id, { title: nextTitle });
        }

        if (sessionSeq !== docSessionSeqRef.current) {
          invalidateCachedDocumentDetail(spaceId, doc.id);
          onUpdated?.();
          return true;
        }
        const hasMidPublishEdits =
          titleDraftRef.current.trim() !== nextTitle ||
          (kind === "markdown" && contentDraftRef.current !== nextContent);
        draftOpSeqRef.current += 1;
        staleOmittedMarkdownRef.current = null;
        publishedContentRef.current = kind === "markdown" ? nextContent : publishedContentRef.current;
        publishedTitleRef.current = updatedDoc.title;
        lastSavedDraftContentRef.current = publishedContentRef.current;
        lastSavedDraftTitleRef.current = updatedDoc.title;
        lastKnownUpdatedAtRef.current = updatedDoc.updated_at;
        draftBaseVersionNumRef.current = updatedDoc.current_version_num;
        if (hasMidPublishEdits) {
          pendingDraftRef.current = {
            spaceId,
            documentId: doc.id,
            title: titleDraftRef.current,
            markdown: kind === "markdown" ? contentDraftRef.current : "",
            baseVersionNum: updatedDoc.current_version_num,
            baseUpdatedAt: updatedDoc.updated_at,
            dirty: true,
          };
          hasUnpublishedDraftRef.current = true;
          saveStateRef.current = "dirty";
        } else {
          pendingDraftRef.current.dirty = false;
          setTitleDraft(updatedDoc.title);
          titleDraftRef.current = updatedDoc.title;
          hasUnpublishedDraftRef.current = false;
          saveStateRef.current = "idle";
        }
        setConflictMessage(null);
        setDetail((prev) => {
          if (!prev) return prev;
          const next = {
            ...prev,
            document: updatedDoc,
            markdown_content: kind === "markdown" ? nextContent : prev.markdown_content,
            draft: null,
          };
          setCachedDocumentDetail(spaceId, updatedDoc.id, showDeletedRef.current, next, epoch);
          return next;
        });
        setSaveState(hasMidPublishEdits ? "dirty" : "idle");
        onUpdated?.();
        void fetchDetail();

        if (opts?.showToast) {
          toast.success(coalesce ? "Changes published" : "Checkpoint saved");
        }
        if (opts?.exitAfter) {
          setRawSourceMode(false);
          onNavigate({ spaceId, docId: doc.id, folderId: null, mode: "view" });
        }
        return true;
      } catch (err: unknown) {
        if (sessionSeq !== docSessionSeqRef.current) {
          if (!coalesce) throw err;
          return false;
        }
        if (
          titleDraftRef.current !== lastSavedDraftTitleRef.current ||
          (kind === "markdown" && contentDraftRef.current !== lastSavedDraftContentRef.current)
        ) {
          pendingDraftRef.current = {
            ...pendingDraftRef.current,
            spaceId,
            documentId: doc.id,
            title: titleDraftRef.current,
            markdown: kind === "markdown" ? contentDraftRef.current : "",
            baseVersionNum: draftBaseVersionNumRef.current ?? doc.current_version_num,
            baseUpdatedAt: lastKnownUpdatedAtRef.current ?? doc.updated_at,
            dirty: true,
          };
        }
        if (err instanceof ApiError && err.status === 409) {
          saveStateRef.current = "conflict";
          setSaveState("conflict");
          setConflictMessage(
            (prev) =>
              prev ??
              (draftBaseVersionNumRef.current && draftBaseVersionNumRef.current < doc.current_version_num
                ? `Another collaborator published newer changes (v${doc.current_version_num}) since this draft was based on v${draftBaseVersionNumRef.current}.`
                : "Another collaborator published newer changes. Reload the latest version, discard this draft, or overwrite anyway."),
          );
          toast.error("Document changed elsewhere", {
            description: "You can publish your draft anyway or discard it to reload the latest version.",
          });
        } else {
          saveStateRef.current = "error";
          setSaveState("error");
          toast.error("Could not publish changes", {
            description: err instanceof Error ? err.message : String(err),
          });
        }
        if (!coalesce) throw err;
        return false;
      }
    },
    [doc, canEnterEditMode, clearAutosaveTimer, kind, detail?.draft, spaceId, onNavigate, onUpdated, fetchDetail],
  );

  const handleDiscardDraft = useCallback(
    async (opts?: { exitEditMode?: boolean; reloadLatest?: boolean }) => {
      if (!doc) return;
      const epoch = getSpacesCacheEpoch();
      draftOpSeqRef.current += 1;
      clearAutosaveTimer();
      invalidateCachedDocumentDetail(spaceId, doc.id);
      pendingDraftRef.current.dirty = false;
      const inFlightPromise = draftSavePromiseRef.current;
      const hadInFlight = inFlightPromise !== null;
      setDiscardingDraft(true);
      try {
        if (inFlightPromise) {
          await inFlightPromise.catch(() => {});
        }
        draftInFlightRef.current = false;
        if (detail?.draft || hasUnpublishedDraftRef.current || hadInFlight) {
          try {
            await discardSpaceDocumentDraft(spaceId, doc.id);
          } catch (discardErr: unknown) {
            if (!(discardErr instanceof ApiError && discardErr.status === 404)) {
              throw discardErr;
            }
          }
        }
        hasUnpublishedDraftRef.current = false;
        setDetail((prev) => {
          if (!prev) return prev;
          const next = { ...prev, draft: null };
          setCachedDocumentDetail(spaceId, prev.document.id, showDeletedRef.current, next, epoch);
          return next;
        });
        hydrateEditorBuffer(
          {
            document: { ...doc, title: publishedTitleRef.current },
            versions: detail?.versions ?? [],
            markdown_content: publishedContentRef.current,
            draft: null,
          },
          true,
        );
        if (opts?.reloadLatest || staleOmittedMarkdownRef.current) {
          await fetchDetail({ forceHydrate: true });
        }
        if (opts?.exitEditMode) {
          setRawSourceMode(false);
          onNavigate({ spaceId, docId: doc.id, folderId: null, mode: "view" });
        }
        toast.success(opts?.reloadLatest ? "Reloaded latest version" : "Draft discarded");
      } catch (err: unknown) {
        toast.error("Could not discard draft", {
          description: err instanceof Error ? err.message : String(err),
        });
      } finally {
        setDiscardingDraft(false);
      }
    },
    [doc, clearAutosaveTimer, detail?.draft, detail?.versions, spaceId, hydrateEditorBuffer, fetchDetail, onNavigate],
  );

  const handleMarkdownTitleChange = useCallback(
    (nextTitle: string) => {
      setTitleDraft(nextTitle);
      titleDraftRef.current = nextTitle;
      pendingDraftRef.current = {
        spaceId,
        documentId: docId,
        title: nextTitle,
        markdown: contentDraftRef.current,
        baseVersionNum:
          draftBaseVersionNumRef.current ?? doc?.current_version_num ?? pendingDraftRef.current.baseVersionNum,
        baseUpdatedAt: lastKnownUpdatedAtRef.current ?? doc?.updated_at ?? pendingDraftRef.current.baseUpdatedAt,
        dirty: true,
      };
      scheduleDraftAutosave();
    },
    [scheduleDraftAutosave, spaceId, docId, doc?.current_version_num],
  );

  const handleEditorChange = useCallback(
    (nextMarkdown: string) => {
      contentDraftRef.current = nextMarkdown;
      pendingDraftRef.current = {
        spaceId,
        documentId: docId,
        title: titleDraftRef.current,
        markdown: nextMarkdown,
        baseVersionNum:
          draftBaseVersionNumRef.current ?? doc?.current_version_num ?? pendingDraftRef.current.baseVersionNum,
        baseUpdatedAt: lastKnownUpdatedAtRef.current ?? doc?.updated_at ?? pendingDraftRef.current.baseUpdatedAt,
        dirty: true,
      };
      scheduleDraftAutosave();
    },
    [scheduleDraftAutosave, spaceId, docId, doc?.current_version_num],
  );

  const handleEditorSaveImmediate = useCallback(
    (currentMarkdown: string) => {
      contentDraftRef.current = currentMarkdown;
      void saveDraftNow({ content: currentMarkdown, showToast: true });
    },
    [saveDraftNow],
  );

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
      await replaceSpaceDocument(spaceId, doc.id, file);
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

  const handleRestoreVersion = async (ver: SpaceDocumentVersion) => {
    if (!doc) return;
    setRestoringId(ver.id);
    try {
      await restoreSpaceDocumentVersion(spaceId, doc.id, ver.id);
      onNavigate({ spaceId, docId: doc.id, folderId: null, versionId: null, panel: null }, { replace: true });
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
      await reindexSpaceDocument(spaceId, doc.id);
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
    let url: string;
    if (isProject && typeof window !== "undefined") {
      url = window.location.href;
    } else {
      const path = spacesRoutePath({
        spaceId,
        docId,
        versionId: versionId ?? undefined,
        chunk: chunk ?? undefined,
        page: page ?? undefined,
        ...(includeDeletedForRead ? { showDeleted: true } : {}),
      });
      url = typeof window !== "undefined" ? `${window.location.origin}${path}` : path;
    }
    try {
      await navigator.clipboard.writeText(url);
      toast.success("Link copied");
    } catch {
      toast.error("Could not copy link");
    }
  };

  const handleRestoreDoc = async () => {
    if (!doc) return;
    setRestoringDoc(true);
    try {
      const restored = await restoreSpaceDocument(spaceId, doc.id);
      await fetchDetail({ forceHydrate: true });
      onRestored?.(restored);
      onUpdated?.();
      toast.success("Page restored", { description: doc.title });
    } catch (err: unknown) {
      toast.error("Could not restore page", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setRestoringDoc(false);
    }
  };

  const handleMoveToTrash = async () => {
    if (!doc) return;
    const deletedDoc = doc;
    setDeleting(true);
    try {
      await deleteSpaceDocument(spaceId, deletedDoc.id);
      invalidateCachedDocumentDetail(spaceId, deletedDoc.id);
      toast.success("Moved to trash", {
        description: deletedDoc.title,
        action: {
          label: "Undo",
          onClick: () => {
            void restoreSpaceDocument(spaceId, deletedDoc.id)
              .then((restored) => {
                onRestored?.(restored);
                onUpdated?.();
                toast.success("Page restored", { description: deletedDoc.title });
              })
              .catch((err: unknown) => {
                toast.error("Could not restore page", {
                  description: err instanceof Error ? err.message : String(err),
                });
              });
          },
        },
      });
      onDeleted?.();
      onNavigate(
        deletedDoc.folder_id
          ? { spaceId, folderId: deletedDoc.folder_id, docId: null }
          : { spaceId, folderId: null, docId: null },
        { replace: true },
      );
    } catch (err: unknown) {
      toast.error("Could not move page to trash", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeleting(false);
    }
  };

  const handlePermanentDelete = async () => {
    if (!doc) return;
    const deletedDoc = doc;
    setDeleting(true);
    try {
      await deleteSpaceDocument(spaceId, deletedDoc.id, { permanent: true });
      invalidateCachedDocumentDetail(spaceId, deletedDoc.id);
      setPermanentDeleteConfirmOpen(false);
      toast.success("Permanently deleted", { description: deletedDoc.title });
      onDeleted?.();
      onNavigate(
        deletedDoc.folder_id
          ? { spaceId, folderId: deletedDoc.folder_id, docId: null }
          : { spaceId, folderId: null, docId: null },
        { replace: true },
      );
    } catch (err: unknown) {
      toast.error("Could not permanently delete page", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeleting(false);
    }
  };

  const openRagDrawer = (initialTab: RagDrawerTab = "chunks") => {
    if (initialTab === "extracted" && kind !== "markdown") {
      setRagDrawerInfoOverride(false);
      setUrlPanel("parsed");
      return;
    }
    setRagDrawerInfoOverride(initialTab === "info");
    setUrlPanel("chunks");
  };

  const handleToggleEditMode = useCallback(async () => {
    if (!doc || !canEnterEditMode) return;
    if (isEditMode) {
      await publishEdits({ coalesce: true, exitAfter: true });
    } else {
      onNavigate({ spaceId, docId: doc.id, folderId: null, mode: "edit" });
    }
  }, [canEnterEditMode, doc, isEditMode, spaceId, onNavigate, publishEdits]);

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

  const rootTitle = spaceName || detail?.space_name || (isProject ? "Workspace" : "Space");

  if (loading && !detail) {
    return (
      <DocumentSkeleton
        isProject={isProject}
        rootTitle={rootTitle}
        sidebarCollapsed={sidebarCollapsed}
        onToggleSidebar={onToggleSidebar}
        onBack={onBack}
        spaceBanner={spaceBanner}
      />
    );
  }

  if (error || !detail || !doc) {
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background">
        <header
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center gap-1.5 border-b border-border/70 px-3 sm:px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
        >
          <MobileShellHeaderLeading />
          {onBack && (
            <button
              type="button"
              onClick={onBack}
              className="inline-flex items-center gap-1.5 text-sm font-medium text-muted-foreground hover:text-foreground md:hidden"
            >
              <Icon icon={ArrowLeft02Icon} className="size-4" />
              <FadeText>{rootTitle}</FadeText>
            </button>
          )}
        </header>
        {spaceBanner}
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-6 text-center sm:p-8">
          <Icon icon={AlertCircleIcon} className="size-6 text-destructive" />
          <p className="text-base font-semibold text-foreground">Document unavailable</p>
          <p className="max-w-sm text-sm text-muted-foreground">{error ?? "This document may have been deleted."}</p>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => (onBack ? onBack() : onNavigate({ spaceId, folderId: null, docId: null }))}
          >
            {isProject ? "Back to workspace" : "Back to space"}
          </Button>
        </div>
      </div>
    );
  }

  const clearCitation = () => {
    setActiveHighlightChunk(null);
    onNavigate(
      { spaceId, docId: doc.id, folderId: null, versionId: versionId ?? null, chunk: null, page: null },
      { replace: true },
    );
  };

  const activeHighlightPages = Array.from(
    new Set((activeHighlightChunk?.bboxes ?? []).map((b) => b.page).filter((p) => p >= 1)),
  ).sort((a, b) => a - b);

  const activePdfPage =
    page && activeHighlightPages.includes(page)
      ? page
      : (activeHighlightPages[0] ?? activeHighlightChunk?.page_number ?? page);
  const activePdfPageLabel =
    activeHighlightPages.length > 1
      ? `Pages ${activeHighlightPages[0]}–${activeHighlightPages[activeHighlightPages.length - 1]}`
      : activePdfPage
        ? `Page ${activePdfPage}`
        : "";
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

  const ragStatusText = isIndexingStatus(doc.status)
    ? statusLabel(doc.status)
    : doc.status === "failed"
      ? "Failed"
      : `${doc.chunk_count} ${doc.chunk_count === 1 ? "chunk" : "chunks"}`;

  const docActionMenuItems = (
    <>
      <div className="space-y-1 px-2 py-1.5 text-sm text-muted-foreground" title={headerMetaTooltip || undefined}>
        {updatedDateLabel && (
          <FadeText as="p">
            Edited {updatedDateLabel}
            {lastAuthorName ? ` · ${lastAuthorName}` : ""}
          </FadeText>
        )}
        <FadeText as="p">
          v{doc.current_version_num} · {formatBytes(doc.size_bytes)}
          {showShare && accessSummary ? ` · ${accessSummary}` : ""}
        </FadeText>
        {(isIndexingStatus(doc.status) || doc.status === "failed") && (
          <FadeText
            as="p"
            className={
              doc.status === "failed"
                ? "font-medium text-destructive"
                : "font-medium text-amber-600 dark:text-amber-400"
            }
          >
            {doc.status === "failed" ? doc.status_message || "Indexing failed" : `${statusLabel(doc.status)}…`}
          </FadeText>
        )}
      </div>

      <DropdownMenuSeparator />

      <DropdownMenuItem onSelect={() => setUrlPanel("history")} className="text-sm">
        <Icon icon={HistoryIcon} className="size-4" />
        Version history
        <span className="ml-auto font-mono text-sm text-muted-foreground">v{doc.current_version_num}</span>
      </DropdownMenuItem>
      <DropdownMenuItem onSelect={() => openRagDrawer(doc.status === "failed" ? "info" : "chunks")} className="text-sm">
        <Icon icon={Layers01Icon} className="size-4" />
        RAG &amp; Chunks
        <span
          className={`ml-auto text-sm ${
            doc.status === "failed"
              ? "text-destructive"
              : isIndexingStatus(doc.status)
                ? "text-amber-600 dark:text-amber-400"
                : "text-muted-foreground"
          }`}
        >
          {ragStatusText}
        </span>
      </DropdownMenuItem>
      {showShare && onOpenShare && (
        <DropdownMenuItem onSelect={onOpenShare} className="text-sm">
          <AccessIcon label={shareLabel} className="size-4" />
          Share &amp; settings
        </DropdownMenuItem>
      )}

      <DropdownMenuSeparator />

      {kind === "markdown" ? (
        <>
          {isEditableMarkdown && (
            <DropdownMenuItem onSelect={() => setCheckpointOpen(true)} className="text-sm">
              <Icon icon={FloppyDiskIcon} className="size-4" />
              Save named checkpoint…
            </DropdownMenuItem>
          )}
          <DropdownMenuItem onSelect={() => setRawSourceMode((prev) => !prev)} className="text-sm">
            <Icon icon={SourceCodeIcon} className="size-4" />
            {rawSourceMode ? "Rich editor view" : "Raw Markdown source"}
          </DropdownMenuItem>
          <DropdownMenuItem
            onSelect={() => void downloadSpaceOriginal(doc.id, activeVersion?.filename ?? doc.filename, docReadOpts)}
            className="text-sm"
          >
            <Icon icon={Download01Icon} className="size-4" />
            Download
          </DropdownMenuItem>
        </>
      ) : (
        <>
          {effectiveCanEdit && !isHistoricalVersion && (
            <DropdownMenuItem
              disabled={replacing}
              onSelect={() => replaceInputRef.current?.click()}
              className="text-sm"
            >
              <Icon icon={Upload01Icon} className="size-4" />
              Replace file
            </DropdownMenuItem>
          )}
          <DropdownMenuItem
            onSelect={() => void downloadSpaceOriginal(doc.id, activeVersion?.filename ?? doc.filename, docReadOpts)}
            className="text-sm"
          >
            <Icon icon={Download01Icon} className="size-4" />
            Download original
          </DropdownMenuItem>
        </>
      )}

      <DropdownMenuSeparator />

      {effectiveCanEdit && (
        <DropdownMenuItem
          disabled={retrying || isIndexingStatus(doc.status)}
          onSelect={() => void handleRetryIndex()}
          className="text-sm"
        >
          <Icon icon={RefreshIcon} className="size-4" />
          Re-index
        </DropdownMenuItem>
      )}
      <DropdownMenuItem onSelect={() => void handleCopyLink()} className="text-sm">
        <Icon icon={Link01Icon} className="size-4" />
        Copy link
      </DropdownMenuItem>
      {isDocTrashed ? (
        <>
          {detail.can_edit && !spaceDeleted && (
            <>
              <DropdownMenuSeparator />
              <DropdownMenuItem disabled={restoringDoc} onSelect={() => void handleRestoreDoc()} className="text-sm">
                <Icon icon={RotateCcwIcon} className="size-4" />
                Restore
              </DropdownMenuItem>
            </>
          )}
          {canPermanentlyDelete && (
            <>
              {!(detail.can_edit && !spaceDeleted) && <DropdownMenuSeparator />}
              <DropdownMenuItem
                onSelect={() => setPermanentDeleteConfirmOpen(true)}
                className="text-sm text-destructive focus:text-destructive"
              >
                <Icon icon={Delete02Icon} className="size-4" />
                Delete permanently
              </DropdownMenuItem>
            </>
          )}
        </>
      ) : (
        !spaceDeleted &&
        detail.can_delete && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem
              disabled={deleting}
              onSelect={() => void handleMoveToTrash()}
              className="text-sm text-destructive focus:text-destructive"
            >
              <Icon icon={Delete02Icon} className="size-4" />
              Move to trash
            </DropdownMenuItem>
          </>
        )
      )}
    </>
  );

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

      {/* Minimal Top Bar matching ThreadHeader: breadcrumbs + title + single chevron dropdown; only Download / Edit on right */}
      <header
        {...titleBarDragDeep}
        onContextMenu={(e) => {
          e.preventDefault();
          setHeaderContextPoint({ x: e.clientX, y: e.clientY });
        }}
        className={`flex shrink-0 items-center justify-between gap-2 overflow-hidden border-b border-border/70 bg-background px-3 sm:px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        {/* Left: Mobile drawer / macOS traffic-light spacer + Mobile back / Desktop sidebar toggle + Breadcrumbs + Title + Chevron Menu */}
        <div className="flex min-w-0 flex-1 items-center gap-1.5 overflow-hidden">
          <MobileShellHeaderLeading />
          {onBack && (
            <button
              type="button"
              onClick={onBack}
              aria-label={isProject ? "Back to workspace" : "Back to space"}
              className="inline-flex h-8 shrink-0 items-center gap-1 rounded-md px-1.5 text-sm font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:hidden"
            >
              <Icon icon={ArrowLeft02Icon} className="size-4 shrink-0" />
            </button>
          )}

          {onToggleSidebar && sidebarCollapsed && (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              onClick={onToggleSidebar}
              title={isProject ? "Show workspace tree" : "Show space tree"}
              aria-label={isProject ? "Show workspace tree" : "Show space tree"}
              className="hidden size-7 shrink-0 text-muted-foreground hover:text-foreground md:inline-flex"
            >
              <Icon icon={ArrowRightDoubleIcon} className="size-4" />
            </Button>
          )}

          <nav
            aria-label="Breadcrumb"
            className="hidden min-w-0 items-center gap-1.5 text-sm text-muted-foreground md:flex"
          >
            <button
              type="button"
              onClick={() => onNavigate({ spaceId, folderId: null, docId: null })}
              className="max-w-36 rounded-sm text-muted-foreground transition-colors hover:text-foreground hover:underline"
            >
              <FadeText fadeWidth={14}>{rootTitle}</FadeText>
            </button>
            <span aria-hidden="true" className="shrink-0 text-muted-foreground">
              /
            </span>
            {displayedFolderPath.map((folder) => (
              <span key={folder.id} className="inline-flex min-w-0 items-center gap-1.5">
                <button
                  type="button"
                  onClick={() => onNavigate({ spaceId, folderId: folder.id, docId: null })}
                  className="max-w-32 rounded-sm text-muted-foreground transition-colors hover:text-foreground hover:underline"
                >
                  <FadeText fadeWidth={14}>{folder.name}</FadeText>
                </button>
                <span aria-hidden="true" className="shrink-0 text-muted-foreground">
                  /
                </span>
              </span>
            ))}
          </nav>

          <span className="flex min-w-0 font-bold text-foreground">
            <FadeText fadeWidth={14}>{doc.title}</FadeText>
          </span>

          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="-ml-1 size-8 shrink-0 text-muted-foreground pointer-coarse:size-10"
                aria-label="Document actions"
              >
                <Icon icon={ArrowDown01Icon} className="size-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="w-64">
              {docActionMenuItems}
            </DropdownMenuContent>
          </DropdownMenu>
          <PointerContextMenu point={headerContextPoint} onClose={() => setHeaderContextPoint(null)} className="w-64">
            {docActionMenuItems}
          </PointerContextMenu>
        </div>

        {/* Right: Download and Edit buttons only (plus minimal draft/conflict actions while editing) */}
        <div className="flex shrink-0 items-center gap-1.5">
          {isEditMode && (
            <div className="flex items-center gap-1.5">
              {saveState === "conflict" ? (
                <>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void publishEdits({ coalesce: true, forceOverwrite: true, exitAfter: true })}
                    className="h-7 gap-1 border-amber-500/40 bg-amber-500/10 px-2 text-sm text-amber-700 hover:bg-amber-500/20 dark:text-amber-300"
                  >
                    Overwrite
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => void handleDiscardDraft({ exitEditMode: true, reloadLatest: true })}
                    className="h-7 gap-1 px-2 text-sm text-muted-foreground hover:text-foreground"
                  >
                    <Icon icon={RefreshIcon} className="size-3.5" />
                    Reload
                  </Button>
                </>
              ) : saveState === "publishing" ? (
                <span className="inline-flex items-center gap-1 px-1.5 text-sm text-muted-foreground">
                  <Spinner className="size-3.5" />
                  <span className="hidden sm:inline">Publishing…</span>
                </span>
              ) : saveState === "saving_draft" ? (
                <span className="inline-flex items-center gap-1 px-1.5 text-sm text-muted-foreground">
                  <Spinner className="size-3.5" />
                  <span className="hidden sm:inline">Saving draft…</span>
                </span>
              ) : saveState === "dirty" ? (
                <button
                  type="button"
                  onClick={() => void saveDraftNow({ showToast: true })}
                  className="hidden rounded px-1.5 py-0.5 text-sm text-muted-foreground transition-colors hover:bg-accent hover:text-foreground sm:inline-block"
                >
                  Draft unsaved
                </button>
              ) : saveState === "draft_saved" ? (
                <span className="hidden px-1.5 text-sm text-muted-foreground/80 sm:inline">Draft saved</span>
              ) : saveState === "error" ? (
                <button
                  type="button"
                  onClick={() => void saveDraftNow({ showToast: true })}
                  className="rounded px-1.5 py-0.5 text-sm text-destructive hover:bg-destructive/10"
                >
                  Retry draft
                </button>
              ) : null}

              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={discardingDraft || saveState === "publishing"}
                onClick={() => {
                  if (
                    detail.draft ||
                    hasUnpublishedDraftRef.current ||
                    draftSavePromiseRef.current !== null ||
                    saveState === "dirty" ||
                    saveState === "saving_draft" ||
                    saveState === "draft_saved" ||
                    saveState === "conflict" ||
                    saveState === "error" ||
                    titleDraftRef.current.trim() !== publishedTitleRef.current ||
                    (kind === "markdown" && contentDraftRef.current !== publishedContentRef.current)
                  ) {
                    void handleDiscardDraft({ exitEditMode: true, reloadLatest: saveState === "conflict" });
                  } else {
                    setRawSourceMode(false);
                    onNavigate({ spaceId, docId: doc.id, folderId: null, mode: "view" });
                  }
                }}
                className="h-7 px-2 text-sm text-muted-foreground hover:text-foreground"
              >
                {detail.draft ||
                saveState === "dirty" ||
                saveState === "saving_draft" ||
                saveState === "draft_saved" ||
                saveState === "conflict"
                  ? "Discard"
                  : "Cancel"}
              </Button>
            </div>
          )}

          {kind !== "markdown" && (
            <button
              type="button"
              onClick={() => void downloadSpaceOriginal(doc.id, activeVersion?.filename ?? doc.filename, docReadOpts)}
              title="Download"
              aria-label="Download"
              className="inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2 text-sm font-medium text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
            >
              <Icon icon={Download01Icon} className="size-4" />
              <span className="hidden sm:inline">Download</span>
            </button>
          )}

          {kind === "markdown" && canEnterEditMode && (
            <button
              type="button"
              disabled={saveState === "publishing" || (isEditMode && saveState === "conflict")}
              onClick={() => void handleToggleEditMode()}
              title={
                isEditMode && saveState === "conflict"
                  ? "Resolve conflict before publishing"
                  : isEditMode
                    ? "Publish draft & finish editing (Ctrl/Cmd+E)"
                    : "Edit document (Ctrl/Cmd+E)"
              }
              className={`inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2.5 text-sm font-medium transition-colors disabled:opacity-50 ${
                isEditMode
                  ? "bg-foreground text-background hover:bg-foreground/90"
                  : "bg-muted/65 text-foreground hover:bg-muted"
              }`}
            >
              {isEditMode ? (
                <>
                  {saveState === "publishing" ? (
                    <Spinner className="size-3.5" />
                  ) : (
                    <Icon icon={Tick02Icon} className="size-3.5" />
                  )}
                  <span>Done</span>
                </>
              ) : (
                <>
                  <Icon icon={PencilEdit01Icon} className="size-3.5 text-muted-foreground" />
                  <span>{detail.draft ? "Resume edit" : "Edit"}</span>
                </>
              )}
            </button>
          )}
          {headerActions}
        </div>
      </header>

      <div className="relative flex min-h-0 flex-1 flex-col">
        {navigating && <NavigationProgress label="Loading document" />}

        {spaceBanner}

        {/* Trash Banner (read-only view for soft-deleted page) */}
        {isDocTrashed && (
          <div
            role="status"
            className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-destructive/25 bg-destructive/5 px-4 py-2 text-sm text-foreground"
          >
            <div className="flex min-w-0 items-center gap-2">
              <Icon icon={Delete02Icon} className="size-4 shrink-0 text-destructive" aria-hidden="true" />
              <span className="min-w-0">
                This page is in trash
                {doc.deleted_at ? ` · Deleted ${relativeTime(doc.deleted_at)}` : ""}
                {doc.deleted_by_name ? ` by ${doc.deleted_by_name}` : ""}
              </span>
            </div>
            <div className="flex shrink-0 items-center gap-2">
              {detail.can_edit && !spaceDeleted && (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={restoringDoc}
                  onClick={() => void handleRestoreDoc()}
                  className="h-7 gap-1.5 px-2.5 text-sm"
                >
                  {restoringDoc ? <Spinner className="size-3.5" /> : <Icon icon={RotateCcwIcon} className="size-3.5" />}
                  Restore
                </Button>
              )}
              {canPermanentlyDelete && (
                <Button
                  type="button"
                  variant="destructive"
                  size="sm"
                  disabled={deleting}
                  onClick={() => setPermanentDeleteConfirmOpen(true)}
                  className="h-7 gap-1.5 px-2.5 text-sm"
                >
                  <Icon icon={Delete02Icon} className="size-3.5" />
                  Delete permanently
                </Button>
              )}
            </div>
          </div>
        )}

        {/* Stale Draft / Publish Conflict Banner (Edit mode) */}
        {isEditMode && (saveState === "conflict" || conflictMessage) && (
          <div
            role="alert"
            className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-amber-500/30 bg-amber-500/10 px-4 py-2 text-sm text-amber-800 dark:text-amber-300"
          >
            <span>
              {conflictMessage ??
                "Another collaborator published newer changes. Reload the latest version, discard this draft, or overwrite anyway."}
            </span>
            <div className="flex items-center gap-1.5">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={discardingDraft || saveState === "publishing"}
                className="h-6 gap-1 px-2 text-sm"
                onClick={() => void handleDiscardDraft({ exitEditMode: true, reloadLatest: true })}
              >
                <Icon icon={RefreshIcon} className="size-3" />
                Reload latest
              </Button>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={discardingDraft || saveState === "publishing"}
                className="h-6 border-amber-500/40 bg-amber-500/10 px-2 text-sm text-amber-800 hover:bg-amber-500/20 dark:text-amber-300"
                onClick={() => void publishEdits({ coalesce: true, forceOverwrite: true, exitAfter: true })}
              >
                Overwrite anyway
              </Button>
            </div>
          </div>
        )}

        {/* Unpublished Draft Banner (View mode only — View always renders published version) */}
        {!isEditMode && canEnterEditMode && detail.draft && (
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border/70 bg-muted/35 px-4 py-2 text-sm text-muted-foreground">
            <span>
              {conflictMessage
                ? `${conflictMessage} Showing the published version.`
                : `You have an unpublished draft (saved ${relativeTime(detail.draft.updated_at)}). Showing the published version.`}
            </span>
            <div className="flex items-center gap-1.5">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={discardingDraft}
                className="h-6 px-2 text-sm text-muted-foreground hover:text-foreground"
                onClick={() => void handleDiscardDraft()}
              >
                Discard draft
              </Button>
              <button
                type="button"
                className="inline-flex h-6 items-center rounded-md bg-muted/80 px-2.5 text-sm font-medium text-foreground transition-colors hover:bg-muted"
                onClick={() => onNavigate({ spaceId, docId: doc.id, folderId: null, mode: "edit" })}
              >
                Resume editing
              </button>
            </div>
          </div>
        )}

        {/* Stale Large Revision Banner (View mode when a >512 KiB Markdown body was omitted from live frame) */}
        {!isEditMode && !detail.draft && conflictMessage && (
          <div
            role="alert"
            className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-amber-500/30 bg-amber-500/10 px-4 py-2 text-sm text-amber-800 dark:text-amber-300"
          >
            <span>{conflictMessage}</span>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-6 gap-1 px-2 text-sm"
              onClick={() => void fetchDetail({ forceHydrate: true })}
            >
              <Icon icon={RefreshIcon} className="size-3" />
              Reload latest
            </Button>
          </div>
        )}

        {/* Historical Version Banner */}
        {isHistoricalVersion && activeVersion && (
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-amber-500/30 bg-amber-500/10 px-4 py-2 text-sm text-amber-800 dark:text-amber-300">
            <span>
              Previewing version <strong>v{activeVersion.version_num}</strong> ({relativeTime(activeVersion.created_at)}
              {activeVersion.note ? ` · ${activeVersion.note}` : ""}).
            </span>
            <div className="flex items-center gap-2">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="h-6 px-2 text-sm"
                onClick={() =>
                  onNavigate({ spaceId, docId: doc.id, folderId: null, versionId: null }, { replace: true })
                }
              >
                Back to latest
              </Button>
              {effectiveCanEdit && (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={restoringId === activeVersion.id}
                  className="h-6 gap-1 px-2 text-sm"
                  onClick={() => void handleRestoreVersion(activeVersion)}
                >
                  {restoringId === activeVersion.id ? (
                    <Spinner className="size-3" />
                  ) : (
                    <Icon icon={RotateCcwIcon} className="size-3" />
                  )}
                  Restore this version
                </Button>
              )}
            </div>
          </div>
        )}

        {/* Main Content Surface by Document Kind */}
        {kind === "markdown" ? (
          <div
            className="relative flex min-h-0 flex-1 flex-col"
            onDragEnter={(e) => {
              if (!isEditableMarkdown || !isImageOnlyDrag(e.dataTransfer)) return;
              e.preventDefault();
              e.stopPropagation();
              editorImageDragDepthRef.current += 1;
              setIsDraggingEditorImage(true);
            }}
            onDragOver={(e) => {
              if (!isEditableMarkdown || !isImageOnlyDrag(e.dataTransfer)) return;
              e.preventDefault();
              e.stopPropagation();
              e.dataTransfer.dropEffect = "copy";
            }}
            onDragLeave={(e) => {
              if (editorImageDragDepthRef.current === 0) return;
              e.preventDefault();
              e.stopPropagation();
              editorImageDragDepthRef.current = Math.max(0, editorImageDragDepthRef.current - 1);
              if (editorImageDragDepthRef.current === 0) setIsDraggingEditorImage(false);
            }}
            onDrop={(e) => {
              editorImageDragDepthRef.current = 0;
              setIsDraggingEditorImage(false);
              if (!isEditableMarkdown) return;
              const imageFiles = extractImageOnlyDropFiles(e.dataTransfer);
              if (imageFiles.length === 0) return;
              e.preventDefault();
              e.stopPropagation();
              editorImageDropRef.current?.(imageFiles, { clientX: e.clientX, clientY: e.clientY });
            }}
          >
            {isDraggingEditorImage && isEditableMarkdown && (
              <div className="pointer-events-none absolute inset-3 z-30 flex items-center justify-center rounded-xl border-2 border-dashed border-primary/70 bg-background/80 backdrop-blur-xs">
                <div className="flex items-center gap-2 rounded-lg border border-border bg-card px-4 py-2.5 text-sm font-medium text-foreground shadow-sm">
                  <Icon icon={Album02Icon} className="size-4 text-primary" aria-hidden="true" />
                  <span>Drop image to embed in page</span>
                </div>
              </div>
            )}
            {activeHighlightChunk && !isEditMode && (
              <CitedChunkChip chunk={activeHighlightChunk} onClear={clearCitation} />
            )}
            <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
              <div className="mx-auto flex w-full max-w-6xl justify-center gap-10 px-4 py-8 sm:px-10 sm:py-12">
                {/* Primary Reading / Editing Column */}
                <div ref={editorSurfaceRef} className="min-w-0 w-full max-w-3xl flex-1">
                  {rawSourceMode && (
                    <div className="mb-4 flex items-center gap-2 text-sm text-muted-foreground">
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
                    <textarea
                      ref={titleTextareaRef}
                      rows={1}
                      aria-label="Page title"
                      value={titleDraft}
                      maxLength={240}
                      placeholder="Untitled"
                      onFocus={() => {
                        titleBeforeFocusRef.current = titleDraft;
                      }}
                      onChange={(e) => {
                        const next = e.target.value.replace(/[\r\n]+/g, " ");
                        handleMarkdownTitleChange(next);
                      }}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") {
                          e.preventDefault();
                          const pm = editorSurfaceRef.current?.querySelector<HTMLElement>(".guild-tiptap");
                          if (pm) {
                            pm.focus();
                          } else {
                            e.currentTarget.blur();
                          }
                        } else if (e.key === "Escape") {
                          e.preventDefault();
                          const revertTitle =
                            titleBeforeFocusRef.current ?? lastSavedDraftTitleRef.current ?? doc.title;
                          if (revertTitle !== titleDraft) {
                            handleMarkdownTitleChange(revertTitle);
                          }
                          e.currentTarget.blur();
                        }
                      }}
                      className="guild-inline-title mb-4 block w-full resize-none overflow-hidden whitespace-pre-wrap break-words text-2xl outline-none placeholder:text-muted-foreground/40"
                    />
                  ) : (
                    <h1 className="guild-inline-title mb-4 break-words text-2xl">{doc.title}</h1>
                  )}

                  {/* Lazy-loaded TipTap Rich Markdown Editor */}
                  <Suspense
                    fallback={
                      <div className="space-y-2.5 py-4">
                        <Skeleton className="h-3 w-4/5 max-w-full" />
                        <Skeleton className="h-3 w-3/5 max-w-full" />
                        <Skeleton className="h-3 w-4/5 max-w-full" />
                        <Skeleton className="h-3 w-3/5 max-w-full" />
                        <Skeleton className="h-3 w-2/5 max-w-full" />
                      </div>
                    }
                  >
                    <RichMarkdownEditor
                      key={`${doc.id}-${versionParam ?? "latest"}-${isEditMode ? "edit" : "view"}-${includeDeletedForRead ? "deleted" : "active"}-${editorResetKey}`}
                      spaceId={spaceId}
                      docId={doc.id}
                      initialMarkdown={isEditMode ? markdownSeed : displayMarkdown}
                      editable={isEditableMarkdown}
                      rawSourceMode={rawSourceMode}
                      includeDeleted={includeDeletedForRead}
                      spaceDocs={spaceDocs}
                      onChangeMarkdown={isEditableMarkdown ? handleEditorChange : undefined}
                      onSaveImmediate={isEditableMarkdown ? handleEditorSaveImmediate : undefined}
                      onOpenDocLink={(targetId, opts) =>
                        onNavigate({
                          spaceId: opts?.spaceId ?? spaceId,
                          docId: targetId,
                          folderId: null,
                          ...(opts?.chunk !== undefined ? { chunk: opts.chunk } : {}),
                          ...(opts?.page !== undefined ? { page: opts.page } : {}),
                        })
                      }
                      onHeadingsChange={setHeadings}
                      highlightText={!isEditMode ? (activeHighlightChunk?.content ?? null) : null}
                      onRegisterImageDropHandler={registerEditorImageDropHandler}
                      onImageDropHandled={handleEditorImageDropHandled}
                      placeholder="Start writing, type '/' for commands, or click '+' to insert tables & images…"
                    />
                  </Suspense>
                </div>

                {/* Subtle Floating Table of Contents on Wide Screens */}
                {showFloatingToc && (
                  <aside className="hidden w-48 shrink-0 xl:block">
                    <div className="sticky top-8 space-y-2 border-l border-border/70 pl-3.5">
                      <div className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                        On this page
                      </div>
                      <nav aria-label="Table of contents" className="space-y-1">
                        {headings.map((h, idx) => (
                          <button
                            key={h.id}
                            type="button"
                            onClick={() => scrollToHeadingIndex(idx)}
                            className={`block w-full text-left text-sm leading-snug text-muted-foreground transition-colors hover:text-foreground ${
                              h.level === 2 ? "pl-2" : h.level >= 3 ? "pl-4" : ""
                            }`}
                          >
                            <FadeText fadeWidth={14}>{h.text}</FadeText>
                          </button>
                        ))}
                      </nav>
                    </div>
                  </aside>
                )}
              </div>
            </div>
          </div>
        ) : kind === "pdf" ? (
          <div className="flex min-h-0 flex-1 flex-col">
            {/* Subtle citation highlight chip when jumping to a chunk on PDF */}
            {activeHighlightChunk && (
              <div className="flex shrink-0 items-center justify-between gap-2 border-b border-border/70 bg-amber-500/10 px-4 py-1.5 text-sm text-amber-800 dark:text-amber-300">
                <span>
                  Highlighting chunk #{activeHighlightChunk.chunk_index}
                  {activePdfPageLabel ? ` · ${activePdfPageLabel}` : ""}
                </span>
                <button
                  type="button"
                  onClick={clearCitation}
                  className="rounded px-1.5 py-0.5 text-sm font-medium transition-colors hover:bg-amber-500/20"
                >
                  Clear
                </button>
              </div>
            )}

            <PdfViewer
              data={pdfBytes}
              loading={pdfLoading}
              initialPage={activePdfPage}
              highlights={activeHighlightChunk?.bboxes}
              filename={activeMeta?.filename ?? doc.filename}
              onPageChange={(nextPage, opts) => {
                const keepChunk =
                  Boolean(opts?.replace) &&
                  activeHighlightChunk !== null &&
                  (activeHighlightChunk.bboxes?.some((b) => b.page === nextPage) ||
                    activeHighlightChunk.page_number === nextPage);
                onNavigate(
                  {
                    spaceId,
                    docId,
                    folderId: null,
                    versionId: versionId ?? null,
                    mode,
                    chunk: keepChunk ? (chunk ?? null) : null,
                    page: nextPage,
                    panel: panel ?? null,
                  },
                  opts,
                );
              }}
            />
          </div>
        ) : kind === "tabular" ? (
          <div className="flex min-h-0 flex-1 flex-col">
            <SheetTableViewer
              filename={activeMeta?.filename ?? doc.filename}
              sizeBytes={activeVersion?.size_bytes ?? doc.size_bytes}
              versionNum={activeVersion?.version_num ?? doc.current_version_num}
              isDelimited={activeIsDelimited}
              delimiter={
                activeFileExt === "tsv" ||
                activeMeta?.content_type.toLowerCase().startsWith("text/tab-separated-values")
                  ? "\t"
                  : ","
              }
              rawText={rawText}
              extractedMarkdown={displayMarkdown}
              isIndexing={isIndexingStatus(doc.status)}
              canEdit={effectiveCanEdit}
              replacing={replacing}
              onDownload={() => void downloadSpaceOriginal(doc.id, activeMeta?.filename ?? doc.filename, docReadOpts)}
              onReplace={() => replaceInputRef.current?.click()}
            />
          </div>
        ) : kind === "image" ? (
          <div className="flex min-h-0 flex-1 flex-col">
            {/* Discreet Original Strip + Zoom */}
            <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border/70 bg-muted/15 px-4 py-2 sm:px-8">
              <FadeText className="flex-1 text-sm text-muted-foreground">
                Original: <span className="font-medium text-foreground">{activeVersion?.filename ?? doc.filename}</span>{" "}
                ({formatBytes(activeVersion?.size_bytes ?? doc.size_bytes)})
              </FadeText>
              <div className="flex items-center gap-1">
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="size-7"
                  aria-label="Zoom out"
                  onClick={() => setImageZoom((z) => Math.max(0.5, Math.round((z - 0.25) * 100) / 100))}
                >
                  <Icon icon={SearchMinusIcon} className="size-3.5" />
                </Button>
                <button
                  type="button"
                  onClick={() => setImageZoom(1)}
                  className="min-w-11 rounded px-1.5 py-0.5 text-center text-sm tabular-nums text-muted-foreground hover:bg-accent hover:text-foreground"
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
                  <Icon icon={SearchAddIcon} className="size-3.5" />
                </Button>
                <span aria-hidden="true" className="mx-1 h-4 w-px bg-border" />
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="h-7 gap-1 px-2 text-sm"
                  onClick={() =>
                    void downloadSpaceOriginal(doc.id, activeVersion?.filename ?? doc.filename, docReadOpts)
                  }
                >
                  <Icon icon={Download01Icon} className="size-3.5" />
                  Download
                </Button>
                {effectiveCanEdit && (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="h-7 gap-1 px-2 text-sm"
                    disabled={replacing}
                    onClick={() => replaceInputRef.current?.click()}
                  >
                    <Icon icon={Upload01Icon} className="size-3.5" />
                    Replace
                  </Button>
                )}
              </div>
            </div>

            <div data-scrollable className="relative min-h-0 flex-1 overflow-auto overscroll-none p-6 sm:p-10">
              {!imageUrl && <NavigationProgress label="Loading image" />}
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
                  <Skeleton className="h-64 w-96 max-w-full rounded-xl" />
                )}
              </div>
            </div>
          </div>
        ) : kind === "code" ? (
          <div className="flex min-h-0 flex-1 flex-col">
            {activeHighlightChunk && <CitedChunkChip chunk={activeHighlightChunk} onClear={clearCitation} />}
            <div data-scrollable className="min-h-0 flex-1 overflow-auto overscroll-none px-4 py-6 sm:px-8 sm:py-8">
              <div className="mx-auto min-w-0 max-w-4xl space-y-4">
                <div className="overflow-hidden rounded-xl border border-border bg-card">
                  <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border/80 bg-muted/25 px-4 py-2">
                    <FadeText className="flex-1 font-mono text-sm text-muted-foreground">
                      {activeVersion?.filename ?? doc.filename} ·{" "}
                      {formatBytes(activeVersion?.size_bytes ?? doc.size_bytes)}
                    </FadeText>
                    <div className="flex items-center gap-1">
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        className="h-7 gap-1 px-2 text-sm"
                        onClick={() => {
                          void navigator.clipboard.writeText(rawText ?? displayMarkdown).then(() => {
                            setCopiedCode(true);
                            setTimeout(() => setCopiedCode(false), 1600);
                          });
                        }}
                      >
                        {copiedCode ? (
                          <Icon icon={Tick02Icon} className="size-3.5 text-emerald-600" />
                        ) : (
                          <Icon icon={Copy01Icon} className="size-3.5" />
                        )}
                        {copiedCode ? "Copied" : "Copy"}
                      </Button>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        className="h-7 gap-1 px-2 text-sm"
                        onClick={() =>
                          void downloadSpaceOriginal(doc.id, activeVersion?.filename ?? doc.filename, docReadOpts)
                        }
                      >
                        <Icon icon={Download01Icon} className="size-3.5" />
                        Download
                      </Button>
                    </div>
                  </div>
                  <HighlightedCodePre text={rawText ?? displayMarkdown} cited={activeHighlightChunk?.content ?? null} />
                </div>
              </div>
            </div>
          </div>
        ) : (
          /* Office Documents (Word, PowerPoint, RTF, ODT) */
          <div className="flex min-h-0 flex-1 flex-col">
            {activeHighlightChunk && <CitedChunkChip chunk={activeHighlightChunk} onClear={clearCitation} />}
            <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none px-4 py-6 sm:px-10 sm:py-10">
              <div className="mx-auto min-w-0 max-w-3xl space-y-6">
                {/* Discreet Original File Strip */}
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-border/80 bg-muted/20 px-4 py-2.5 text-sm text-muted-foreground">
                  <FadeText className="flex-1">
                    Original:{" "}
                    <span className="font-medium text-foreground">{activeVersion?.filename ?? doc.filename}</span> (
                    {formatBytes(activeVersion?.size_bytes ?? doc.size_bytes)})
                  </FadeText>
                  <div className="flex shrink-0 items-center gap-2">
                    <button
                      type="button"
                      onClick={() =>
                        void downloadSpaceOriginal(doc.id, activeVersion?.filename ?? doc.filename, docReadOpts)
                      }
                      className="inline-flex items-center gap-1 font-medium text-foreground transition-colors hover:underline"
                    >
                      <Icon icon={Download01Icon} className="size-3" />
                      Download
                    </button>
                    {effectiveCanEdit && (
                      <>
                        <span aria-hidden="true">·</span>
                        <button
                          type="button"
                          disabled={replacing}
                          onClick={() => replaceInputRef.current?.click()}
                          className="inline-flex items-center gap-1 font-medium text-foreground transition-colors hover:underline disabled:opacity-50"
                        >
                          <Icon icon={Upload01Icon} className="size-3" />
                          Replace
                        </button>
                      </>
                    )}
                  </div>
                </div>

                {displayMarkdown.trim() ? (
                  <ProgressiveMarkdown
                    content={displayMarkdown}
                    highlightText={activeHighlightChunk?.content ?? null}
                    includeDeleted={includeDeletedForRead}
                  />
                ) : (
                  <div className="rounded-xl border border-dashed border-border p-10 text-center">
                    <p className="text-sm text-muted-foreground">
                      {isIndexingStatus(doc.status)
                        ? "Indexing document for reading and search…"
                        : doc.status === "failed"
                          ? doc.status_message || "Conversion failed. You can still download the original file above."
                          : "Preview unavailable. Download the original file to view it locally."}
                    </p>
                  </div>
                )}
              </div>
            </div>
          </div>
        )}
      </div>

      {/* Slide-Over Drawers */}
      <VersionHistoryDrawer
        open={historyOpen}
        onOpenChange={(open) => setUrlPanel(open ? "history" : null)}
        docTitle={doc.title}
        currentVersionId={doc.current_version_id}
        activeVersionId={activeVersion?.id ?? null}
        versions={detail.versions}
        canEdit={effectiveCanEdit}
        restoringId={restoringId}
        onPreviewVersion={(ver, isCurrent) => {
          onNavigate(
            {
              spaceId,
              docId: doc.id,
              folderId: null,
              versionId: isCurrent ? null : ver.id,
              panel: null,
            },
            { replace: true },
          );
        }}
        onRestoreVersion={(ver) => void handleRestoreVersion(ver)}
      />

      <RagDetailsDrawer
        open={ragDrawerOpen}
        includeDeleted={includeDeletedForRead}
        onOpenChange={(open) => {
          if (!open) {
            setRagDrawerInfoOverride(false);
            setUrlPanel(null);
          } else {
            setUrlPanel(ragDrawerTab === "extracted" ? "parsed" : "chunks");
          }
        }}
        tab={ragDrawerTab}
        onTabChange={(nextTab) => {
          if (nextTab === "extracted" && kind !== "markdown") {
            setRagDrawerInfoOverride(false);
            setUrlPanel("parsed");
          } else if (nextTab === "info") {
            setRagDrawerInfoOverride(true);
            if (panel !== "chunks") setUrlPanel("chunks", { replace: true });
          } else {
            setRagDrawerInfoOverride(false);
            if (panel !== "chunks") setUrlPanel("chunks");
          }
        }}
        spaceId={spaceId}
        detail={detail}
        isMarkdown={kind === "markdown"}
        isPdf={kind === "pdf"}
        displayMarkdown={displayMarkdown}
        activeChunkIndex={activeHighlightChunk?.chunk_index ?? chunk}
        retrying={retrying}
        onRetryIndex={() => void handleRetryIndex()}
        onHighlightPdfChunk={(target) => {
          if (isEditMode) {
            setRawSourceMode(false);
            onNavigate({ spaceId, docId: doc.id, folderId: null, mode: "view", chunk: target.chunk_index });
          }
          setActiveHighlightChunk(target);
        }}
        onOpenBacklink={(targetDocId) => onNavigate({ spaceId, docId: targetDocId, folderId: null })}
      />

      {/* Named Checkpoint Dialog */}
      <NamedCheckpointDialog
        open={checkpointOpen}
        onOpenChange={setCheckpointOpen}
        saving={savingCheckpoint}
        onSubmit={handleSaveCheckpoint}
      />

      {/* Permanent Delete Confirmation Dialog (Admin-only) */}
      <AlertDialog open={permanentDeleteConfirmOpen} onOpenChange={setPermanentDeleteConfirmOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Permanently delete “{doc.title}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently erases this page, all of its versions, and its search index entries and cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void handlePermanentDelete();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deleting && <Spinner className="size-3.5" />}
              Delete permanently
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
