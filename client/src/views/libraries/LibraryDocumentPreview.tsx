// Compact document preview mounted inside Thread's right-hand PreviewPane
// when a member clicks an inline `guild-doc://` citation link.

import { useEffect, useMemo, useRef, useState } from "react";
import Markdown from "react-markdown";
import { AlertCircle, Bookmark, Download, ExternalLink, FileCode2, FileText, Loader2 } from "lucide-react";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import {
  downloadLibraryOriginal,
  fetchLibraryOriginalBlob,
  getLibraryDocumentByID,
  listLibraryDocumentChunksByID,
  type DocumentDetail,
  type LibraryChunk,
} from "../../lib/api/libraries";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, mdComponents } from "../markdown";
import { classifyDocument, fileExtBadgeLabel } from "./file-helpers";
import { PdfViewer } from "./PdfViewer";
import { ProgressiveMarkdown } from "./ProgressiveMarkdown";

export interface LibraryDocumentPreviewProps {
  docId: string;
  chunk?: number | null;
  page?: number | null;
  onOpenInLibrary?: (libraryId: string, docId: string, chunk?: number | null, page?: number | null) => void;
}

export function LibraryDocumentPreview({ docId, chunk, page, onOpenInLibrary }: LibraryDocumentPreviewProps) {
  const [detail, setDetail] = useState<DocumentDetail | null>(null);
  const [fetchedCitedChunk, setFetchedCitedChunk] = useState<LibraryChunk | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [pdfBytes, setPdfBytes] = useState<ArrayBuffer | null>(null);
  const [pdfTab, setPdfTab] = useState<"pdf" | "markdown">(() => (page && page >= 1 ? "pdf" : "markdown"));
  const citedRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    let dead = false;
    setLoading(true);
    setError(null);
    setPdfBytes(null);
    setFetchedCitedChunk(null);

    getLibraryDocumentByID(docId)
      .then((res) => {
        if (dead) return;
        setDetail(res);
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
      })
      .catch((err: unknown) => {
        if (!dead) setError(err instanceof Error ? err.message : "Could not load cited document.");
      })
      .finally(() => {
        if (!dead) setLoading(false);
      });

    return () => {
      dead = true;
    };
  }, [docId, page, chunk]);

  const doc = detail?.document ?? null;
  const kind = useMemo(() => (doc ? classifyDocument(doc) : null), [doc]);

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
    listLibraryDocumentChunksByID(docId, { offset: chunk, limit: 1 })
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
    if (!doc || kind !== "pdf" || pdfTab !== "pdf") return;
    let dead = false;
    fetchLibraryOriginalBlob(doc.id)
      .then(({ blob }) => blob.arrayBuffer())
      .then((buf) => {
        if (!dead) setPdfBytes(buf);
      })
      .catch(() => {
        if (!dead) setPdfTab("markdown");
      });
    return () => {
      dead = true;
    };
  }, [doc, kind, pdfTab]);

  useEffect(() => {
    if (citedChunk) {
      citedRef.current?.scrollIntoView({ behavior: "smooth", block: "nearest" });
    }
  }, [citedChunk]);

  if (loading) {
    return (
      <div className="flex h-full min-h-48 items-center justify-center gap-2 p-6 text-sm text-muted-foreground">
        <Loader2 className="size-4 animate-spin" />
        Loading cited document…
      </div>
    );
  }

  if (error || !detail || !doc) {
    return (
      <div className="flex h-full min-h-48 flex-col items-center justify-center gap-2 p-6 text-center">
        <AlertCircle className="size-5 text-destructive" />
        <p className="text-sm font-medium text-foreground">Unable to preview document</p>
        <p className="text-xs text-muted-foreground">{error ?? "You may no longer have access to this library."}</p>
      </div>
    );
  }

  return (
    <div className="flex h-full min-h-0 flex-col bg-background">
      {/* Compact Preview Header */}
      <div className="shrink-0 space-y-2 border-b border-border px-4 py-3">
        <div className="flex items-start justify-between gap-2">
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-1.5">
              <h2 className="truncate text-sm font-semibold text-foreground">{doc.title}</h2>
              <Badge variant="outline" className="shrink-0 text-3xs uppercase text-muted-foreground">
                {fileExtBadgeLabel(doc)}
              </Badge>
            </div>
            <p className="mt-0.5 truncate text-xs text-muted-foreground">
              {detail.library_name}
              {page && page >= 1 ? ` · Page ${page}` : ""}
              {chunk !== undefined && chunk !== null ? ` · Chunk #${chunk}` : ""}
            </p>
          </div>
          <div className="flex shrink-0 items-center gap-1">
            {onOpenInLibrary && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-7 gap-1 px-2 text-xs"
                onClick={() => onOpenInLibrary(doc.library_id, doc.id, chunk, page)}
              >
                <ExternalLink className="size-3" />
                Open in Library
              </Button>
            )}
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="size-7"
              title="Download original"
              aria-label="Download original"
              onClick={() => void downloadLibraryOriginal(doc.id, doc.filename)}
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
              className={`inline-flex items-center gap-1 rounded px-2 py-0.5 text-2xs font-medium transition-colors ${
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
              className={`inline-flex items-center gap-1 rounded px-2 py-0.5 text-2xs font-medium transition-colors ${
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
          initialPage={citedChunk?.bboxes?.[0]?.page ?? citedChunk?.page_number ?? page}
          highlights={citedChunk?.bboxes}
          filename={doc.filename}
        />
      ) : (
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-4 py-4">
          {citedChunk && (
            <div ref={citedRef} className="mb-4 rounded-lg border border-primary/30 bg-primary/5 p-3.5">
              <div className="mb-1.5 flex flex-wrap items-center gap-1.5 text-xs font-medium text-foreground">
                <Bookmark className="size-3.5 text-primary" />
                <span>Cited section · Chunk #{citedChunk.chunk_index}</span>
                {citedChunk.heading_path && (
                  <span className="truncate text-muted-foreground">· {citedChunk.heading_path}</span>
                )}
                {citedChunk.page_number !== null && (
                  <Badge variant="secondary" className="text-3xs">
                    p. {citedChunk.page_number}
                  </Badge>
                )}
              </div>
              <div className={`space-y-2 text-sm leading-relaxed text-foreground ${MD_CLASS} ${MD_TABLE_CLASS}`}>
                <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents}>
                  {citedChunk.content}
                </Markdown>
              </div>
            </div>
          )}

          {detail.markdown_content ? (
            <ProgressiveMarkdown
              content={detail.markdown_content}
              className={`min-w-0 space-y-3 break-words text-sm leading-relaxed text-foreground [&_pre]:max-w-full [&_pre]:overflow-x-auto ${MD_CLASS} ${MD_TABLE_CLASS}`}
            />
          ) : (
            <p className="text-sm text-muted-foreground">No text preview available for this document.</p>
          )}
        </div>
      )}
    </div>
  );
}
