// Compact document preview mounted inside Thread's right-hand PreviewPane
// when a member clicks an inline Space document citation link.

import { useEffect, useMemo, useRef, useState } from "react";
import { AlertCircleIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { FadeText } from "@guild/ui/components/fade-text";
import { NavigationProgress, Skeleton, SkeletonText } from "@guild/ui/components/skeleton";
import {
  fetchSpaceOriginalBlob,
  getSpaceDocumentByID,
  listSpaceDocumentChunksByID,
  type DocumentDetail,
  type SpaceChunk,
} from "../../lib/api/spaces";
import { ApiError } from "../../lib/api/request";
import { MD_CLASS, MD_TABLE_CLASS } from "../markdown";
import { archivedProjectsStore, projectsStore } from "../thread/chat-stores";
import { classifyDocument } from "./file-helpers";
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

export interface SpaceDocResolvedMeta {
  docId: string;
  spaceId: string;
  spaceName: string;
  title: string;
  filename: string;
  isProjectSpace: boolean;
}

export interface SpaceDocumentPreviewProps {
  docId: string;
  chunk?: number | null;
  page?: number | null;
  onResolved?: (meta: SpaceDocResolvedMeta) => void;
}

export function SpaceDocumentPreview({ docId, chunk, page, onResolved }: SpaceDocumentPreviewProps) {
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

  useEffect(() => {
    if (!detail || !doc || !onResolved) return;
    onResolved({
      docId: doc.id,
      spaceId: doc.space_id,
      spaceName: detail.space_name,
      title: doc.title,
      filename: doc.filename,
      isProjectSpace: ownerProject !== null,
    });
  }, [detail, doc, ownerProject, onResolved]);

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
      <div role="status" aria-label="Loading cited document" className="flex h-full min-h-48 flex-col px-6 pt-20">
        <Skeleton className="h-3 w-28" />
        <Skeleton className="mt-2.5 h-6 w-52" />
        <div className="mt-6 min-h-0 flex-1">
          <SkeletonText lines={6} />
        </div>
      </div>
    );
  }

  if (error || !detail || !doc) {
    return (
      <div className="flex h-full min-h-48 flex-col items-center justify-center gap-2 p-6 text-center">
        <Icon icon={AlertCircleIcon} className="size-5 text-destructive" />
        <p className="text-sm font-medium text-foreground">Unable to preview document</p>
        <p className="text-sm text-muted-foreground">{error ?? "You may no longer have access to this space."}</p>
      </div>
    );
  }

  const resolvedPage = citedChunk?.page_number ?? (page && page >= 1 ? page : null);

  const pdfSwitcher =
    kind === "pdf" ? (
      <div className="flex shrink-0 items-center gap-3 text-sm">
        <button
          type="button"
          onClick={() => setPdfTab("pdf")}
          className={`transition-colors ${
            pdfTab === "pdf" ? "font-medium text-foreground" : "text-muted-foreground hover:text-foreground"
          }`}
        >
          PDF
        </button>
        <button
          type="button"
          onClick={() => setPdfTab("markdown")}
          className={`transition-colors ${
            pdfTab === "markdown" ? "font-medium text-foreground" : "text-muted-foreground hover:text-foreground"
          }`}
        >
          Markdown
        </button>
      </div>
    ) : null;

  return (
    <div className="relative flex h-full min-h-0 flex-col">
      {navigating && <NavigationProgress label="Loading cited document" />}

      {kind === "pdf" && pdfTab === "pdf" ? (
        <>
          <div className="flex shrink-0 items-center justify-between gap-3 px-6 pb-2 pt-20 text-sm text-muted-foreground">
            <div className="flex min-w-0 items-center gap-3">
              <FadeText>{detail.space_name}</FadeText>
              {resolvedPage !== null && <span className="shrink-0">Page {resolvedPage}</span>}
            </div>
            {pdfSwitcher}
          </div>
          <PdfViewer
            data={pdfBytes}
            loading={pdfLoading}
            initialPage={citedChunk?.bboxes?.[0]?.page ?? citedChunk?.page_number ?? page}
            highlights={citedChunk?.bboxes}
            filename={doc.filename}
          />
        </>
      ) : (
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-6 pb-8 pt-20">
          <div className="flex items-center justify-between gap-3 text-sm text-muted-foreground">
            <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-0.5">
              <FadeText>{detail.space_name}</FadeText>
              {resolvedPage !== null && <span className="shrink-0">Page {resolvedPage}</span>}
              {citedChunk?.heading_path && <FadeText>{citedChunk.heading_path}</FadeText>}
            </div>
            {pdfSwitcher}
          </div>
          <h2 className="mb-5 mt-2 text-xl font-semibold tracking-tight text-foreground">{doc.title}</h2>
          {detail.markdown_content ? (
            <ProgressiveMarkdown
              content={detail.markdown_content}
              highlightText={citedChunk?.content ?? null}
              className={`min-w-0 space-y-3.5 break-words text-base leading-[1.75] text-foreground/90 [&_pre]:max-w-full [&_pre]:overflow-x-auto ${MD_CLASS} ${MD_TABLE_CLASS}`}
            />
          ) : (
            <p className="text-sm text-muted-foreground">No text preview available for this document.</p>
          )}
        </div>
      )}
    </div>
  );
}
