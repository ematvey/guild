// Compact document preview mounted inside Thread's right-hand PreviewPane
// when a member clicks an inline Space document citation link.

import { useEffect, useMemo, useRef, useState } from "react";
import { AlertCircle, Download, ExternalLink, FileCode2, FileText } from "lucide-react";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { NavigationProgress, Skeleton, SkeletonText } from "@guild/ui/components/skeleton";
import {
  downloadSpaceOriginal,
  fetchSpaceOriginalBlob,
  getSpaceDocumentByID,
  listSpaceDocumentChunksByID,
  type DocumentDetail,
  type SpaceChunk,
} from "../../lib/api/spaces";
import { ApiError } from "../../lib/api/request";
import { MD_CLASS, MD_TABLE_CLASS } from "../markdown";
import { archivedProjectsStore, projectsStore } from "../thread/chat-stores";
import { classifyDocument, fileExtBadgeLabel } from "./file-helpers";
import { PdfViewer } from "./PdfViewer";
import { ProgressiveMarkdown } from "./ProgressiveMarkdown";
import {
  getCachedDocumentDetailById,
  getCachedOriginalBytes,
  getSpacesCacheEpoch,
  invalidateCachedDocumentDetail,
  invalidateCachedDocumentDetailById,
  setCachedDocumentDetail,
  setCachedOriginalBytes,
} from "./spaces-store";

export interface SpaceDocumentPreviewProps {
  docId: string;
  chunk?: number | null;
  page?: number | null;
  onOpenInSpace?: (spaceId: string, docId: string, chunk?: number | null, page?: number | null) => void;
}

export function SpaceDocumentPreview({ docId, chunk, page, onOpenInSpace }: SpaceDocumentPreviewProps) {
  const projects = projectsStore.use();
  const archivedProjects = archivedProjectsStore.use();
  const [detail, setDetail] = useState<DocumentDetail | null>(() => getCachedDocumentDetailById(docId));
  const detailRef = useRef<DocumentDetail | null>(detail);
  detailRef.current = detail;
  const [fetchedCitedChunk, setFetchedCitedChunk] = useState<SpaceChunk | null>(null);
  const [loading, setLoading] = useState(() => detail === null);
  const [navigating, setNavigating] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [pdfBytes, setPdfBytes] = useState<ArrayBuffer | null>(null);
  const [pdfLoading, setPdfLoading] = useState(false);
  const [pdfTab, setPdfTab] = useState<"pdf" | "markdown">(() => (page && page >= 1 ? "pdf" : "markdown"));

  useEffect(() => {
    let dead = false;
    const epoch = getSpacesCacheEpoch();
    const cached = getCachedDocumentDetailById(docId);
    const applyResolved = (res: DocumentDetail) => {
      setDetail(res);
      setError(null);
      const docKind = classifyDocument(res.document);
      if (docKind === "pdf") {
        const previewChunk =
          chunk !== undefined && chunk !== null
            ? (res.chunks_preview.find((c) => c.chunk_index === chunk) ?? null)
            : null;
        const hasPageOrBBox = Boolean(
          (page && page >= 1) ||
            (previewChunk?.page_number !== null && previewChunk?.page_number !== undefined) ||
            (previewChunk?.bboxes && previewChunk.bboxes.length > 0),
        );
        setPdfTab(hasPageOrBBox ? "pdf" : chunk !== undefined && chunk !== null ? "markdown" : "pdf");
      }
    };

    if (cached) {
      applyResolved(cached);
      setLoading(false);
      setNavigating(false);
      setFetchedCitedChunk(null);
    } else if (detailRef.current !== null) {
      setNavigating(true);
      setError(null);
    } else {
      setLoading(true);
      setNavigating(false);
      setError(null);
    }

    getSpaceDocumentByID(docId)
      .then((res) => {
        if (dead || epoch !== getSpacesCacheEpoch()) return;
        setCachedDocumentDetail(res.document.space_id, res.document.id, false, res, epoch);
        setFetchedCitedChunk(null);
        applyResolved(res);
      })
      .catch((err: unknown) => {
        if (dead || epoch !== getSpacesCacheEpoch()) return;
        const isNotFoundOrForbidden = err instanceof ApiError && (err.status === 404 || err.status === 403);
        if (isNotFoundOrForbidden) {
          if (cached) {
            invalidateCachedDocumentDetail(cached.document.space_id, cached.document.id);
          } else {
            invalidateCachedDocumentDetailById(docId);
          }
          setDetail(null);
          setPdfBytes(null);
          setFetchedCitedChunk(null);
          setError(err.message || "You may no longer have access to this space.");
          return;
        }
        if (!cached) {
          setDetail(null);
          setError(err instanceof Error ? err.message : "Could not load cited document.");
        }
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
  }, [docId, page, chunk]);

  const doc = detail?.document ?? null;
  const kind = useMemo(() => (doc ? classifyDocument(doc) : null), [doc]);
  const ownerProject = useMemo(() => {
    if (!doc?.space_id) return null;
    return (
      projects?.find((p) => p.space_id === doc.space_id) ??
      archivedProjects?.find((p) => p.space_id === doc.space_id) ??
      null
    );
  }, [doc?.space_id, projects, archivedProjects]);

  const previewCitedChunk = useMemo(() => {
    if (chunk === undefined || chunk === null || !detail) return null;
    return detail.chunks_preview.find((c) => c.chunk_index === chunk) ?? null;
  }, [chunk, detail]);

  // Lazily fetch cited chunk if it sits outside chunks_preview so BBox highlights still work.
  useEffect(() => {
    if (chunk === undefined || chunk === null || !detail || previewCitedChunk) {
      setFetchedCitedChunk(null);
      return;
    }
    let dead = false;
    listSpaceDocumentChunksByID(docId, { offset: chunk, limit: 1 })
      .then((res) => {
        if (dead) return;
        const match = res.chunks.find((c) => c.chunk_index === chunk) ?? res.chunks[0] ?? null;
        setFetchedCitedChunk(match);
        if (kind === "pdf" && match && (match.page_number !== null || (match.bboxes && match.bboxes.length > 0))) {
          setPdfTab("pdf");
        }
      })
      .catch(() => {
        if (!dead) setFetchedCitedChunk(null);
      });
    return () => {
      dead = true;
    };
  }, [chunk, detail, previewCitedChunk, docId, kind]);

  const citedChunk = previewCitedChunk ?? fetchedCitedChunk;

  // Fetch PDF original when viewing PDF tab.
  useEffect(() => {
    if (!doc || kind !== "pdf" || pdfTab !== "pdf") {
      setPdfLoading(false);
      return;
    }
    const versionKey = String(doc.current_version_num);
    const cachedBytes = getCachedOriginalBytes(doc.id, versionKey, false);
    if (cachedBytes) {
      setPdfBytes(cachedBytes);
      setPdfLoading(false);
      return;
    }
    let dead = false;
    const epoch = getSpacesCacheEpoch();
    setPdfBytes(null);
    setPdfLoading(true);
    fetchSpaceOriginalBlob(doc.id)
      .then(({ blob }) => blob.arrayBuffer())
      .then((buf) => {
        if (dead || epoch !== getSpacesCacheEpoch()) return;
        setCachedOriginalBytes(doc.id, versionKey, false, buf, epoch);
        setPdfBytes(buf);
      })
      .catch(() => {
        if (!dead) setPdfTab("markdown");
      })
      .finally(() => {
        if (!dead) setPdfLoading(false);
      });
    return () => {
      dead = true;
    };
  }, [doc, kind, pdfTab]);

  if (loading && !detail) {
    return (
      <div role="status" aria-label="Loading cited document" className="flex h-full min-h-48 flex-col bg-background">
        <div className="shrink-0 space-y-2 border-b border-border px-4 py-3">
          <Skeleton className="h-4 w-44" />
          <Skeleton className="h-3 w-28" />
        </div>
        <div className="min-h-0 flex-1 p-4">
          <SkeletonText lines={5} />
        </div>
      </div>
    );
  }

  if (error || !detail || !doc) {
    return (
      <div className="flex h-full min-h-48 flex-col items-center justify-center gap-2 p-6 text-center">
        <AlertCircle className="size-5 text-destructive" />
        <p className="text-sm font-medium text-foreground">Unable to preview document</p>
        <p className="text-sm text-muted-foreground">{error ?? "You may no longer have access to this space."}</p>
      </div>
    );
  }

  return (
    <div className="relative flex h-full min-h-0 flex-col bg-background">
      {navigating && <NavigationProgress label="Loading cited document" />}
      {/* Compact Preview Header */}
      <div className="shrink-0 space-y-2 border-b border-border px-4 py-3">
        <div className="flex items-start justify-between gap-2">
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-1.5">
              <FadeText as="h2" className="text-sm font-semibold text-foreground">
                {doc.title}
              </FadeText>
              <Badge variant="outline" className="shrink-0 text-sm uppercase text-muted-foreground">
                {fileExtBadgeLabel(doc)}
              </Badge>
            </div>
            <FadeText as="p" className="mt-0.5 text-sm text-muted-foreground">
              {detail.space_name}
              {page && page >= 1 ? ` · Page ${page}` : ""}
              {chunk !== undefined && chunk !== null ? ` · Chunk #${chunk}` : ""}
            </FadeText>
          </div>
          <div className="flex shrink-0 items-center gap-1">
            {onOpenInSpace && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-7 gap-1 px-2 text-sm"
                onClick={() => onOpenInSpace(doc.space_id, doc.id, chunk, page)}
              >
                <ExternalLink className="size-3" />
                {ownerProject ? "Open in Workspace" : "Open in Space"}
              </Button>
            )}
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="size-7"
              title="Download original"
              aria-label="Download original"
              onClick={() => void downloadSpaceOriginal(doc.id, doc.filename)}
            >
              <Download className="size-3.5" />
            </Button>
          </div>
        </div>

        {kind === "pdf" && (
          <div className="inline-flex items-center rounded-md border border-border bg-muted/30 p-0.5">
            <button
              type="button"
              onClick={() => setPdfTab("pdf")}
              className={`inline-flex items-center gap-1 rounded px-2 py-0.5 text-sm font-medium transition-colors ${
                pdfTab === "pdf"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <FileText className="size-3" />
              Original PDF
            </button>
            <button
              type="button"
              onClick={() => setPdfTab("markdown")}
              className={`inline-flex items-center gap-1 rounded px-2 py-0.5 text-sm font-medium transition-colors ${
                pdfTab === "markdown"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <FileCode2 className="size-3" />
              Cited Markdown
            </button>
          </div>
        )}
      </div>

      {/* Preview Body */}
      {kind === "pdf" && pdfTab === "pdf" ? (
        <PdfViewer
          data={pdfBytes}
          loading={pdfLoading}
          initialPage={citedChunk?.bboxes?.[0]?.page ?? citedChunk?.page_number ?? page}
          highlights={citedChunk?.bboxes}
          filename={doc.filename}
        />
      ) : (
        <div className="flex min-h-0 flex-1 flex-col">
          {citedChunk && (
            <div className="flex shrink-0 items-center justify-between gap-2 border-b border-border/70 bg-amber-500/10 px-4 py-1.5 text-sm text-amber-800 dark:text-amber-300">
              <FadeText className="flex-1">
                Highlighting chunk #{citedChunk.chunk_index}
                {citedChunk.heading_path ? ` · ${citedChunk.heading_path}` : ""}
                {citedChunk.page_number !== null ? ` · p. ${citedChunk.page_number}` : ""}
              </FadeText>
            </div>
          )}
          <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-4 py-4">
            {detail.markdown_content ? (
              <ProgressiveMarkdown
                content={detail.markdown_content}
                highlightText={citedChunk?.content ?? null}
                className={`min-w-0 space-y-3 break-words text-sm leading-relaxed text-foreground [&_pre]:max-w-full [&_pre]:overflow-x-auto ${MD_CLASS} ${MD_TABLE_CLASS}`}
              />
            ) : (
              <p className="text-sm text-muted-foreground">No text preview available for this document.</p>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
