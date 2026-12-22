// Self-hosted PDF viewer powered by pdfjs-dist with a Vite-bundled worker
// (zero external CDN requests), HiDPI canvas rendering, zoom controls, and
// smooth page jumps for inline citation links.

import { useEffect, useMemo, useRef, useState } from "react";
import * as pdfjsLib from "pdfjs-dist";
import type { PDFDocumentProxy, RenderTask } from "pdfjs-dist/types/src/display/api";
import { AlertCircle, ChevronLeft, ChevronRight, Loader2, Maximize2, Minus, Plus } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import type { ChunkBBox } from "../../lib/api/spaces";

pdfjsLib.GlobalWorkerOptions.workerSrc = new URL("pdfjs-dist/build/pdf.worker.min.mjs", import.meta.url).toString();

const MIN_SCALE = 0.5;
const MAX_SCALE = 3.0;
const ZOOM_STEP = 0.2;

export interface PdfViewerProps {
  data: ArrayBuffer | Uint8Array | null;
  initialPage?: number | null;
  highlights?: ChunkBBox[];
  filename?: string;
  className?: string;
  onPageChange?: (page: number) => void;
}

export function PdfViewer({ data, initialPage, highlights, filename, className = "", onPageChange }: PdfViewerProps) {
  const [pdfDoc, setPdfDoc] = useState<PDFDocumentProxy | null>(null);
  const [numPages, setNumPages] = useState(0);
  const [page, setPage] = useState(() => (initialPage && initialPage >= 1 ? initialPage : 1));
  const [pageInput, setPageInput] = useState(() => String(initialPage && initialPage >= 1 ? initialPage : 1));
  const [scale, setScale] = useState(1.1);
  const [fitWidth, setFitWidth] = useState(true);
  const [containerWidth, setContainerWidth] = useState(0);
  const [loading, setLoading] = useState(false);
  const [rendering, setRendering] = useState(false);
  const [renderedPage, setRenderedPage] = useState(0);
  const [renderSeq, setRenderSeq] = useState(0);
  const [error, setError] = useState<string | null>(null);

  const viewportRef = useRef<HTMLDivElement | null>(null);
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const firstHighlightRef = useRef<HTMLDivElement | null>(null);
  const lastScrolledHighlightKeyRef = useRef<string>("");
  const renderTaskRef = useRef<RenderTask | null>(null);
  const prevInitialPageRef = useRef<number | null | undefined>(initialPage);

  const pageHighlights = useMemo(() => (highlights ?? []).filter((h) => h.page === page), [highlights, page]);
  const highlightedPages = useMemo(() => {
    const set = new Set<number>();
    for (const h of highlights ?? []) {
      if (h.page >= 1) set.add(h.page);
    }
    return Array.from(set).sort((a, b) => a - b);
  }, [highlights]);

  // Measure the scrollable viewport width for "Fit width" scaling.
  useEffect(() => {
    const el = viewportRef.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const update = () => {
      const padding = el.clientWidth < 640 ? 24 : 48;
      setContainerWidth(Math.max(0, el.clientWidth - padding));
    };
    update();
    const ro = new ResizeObserver(update);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  // Load PDF document from a copied byte buffer so worker transfer never detaches the caller's buffer.
  useEffect(() => {
    if (!data) {
      setPdfDoc(null);
      setNumPages(0);
      setError(null);
      setLoading(false);
      return;
    }

    let cancelled = false;
    setLoading(true);
    setError(null);
    setRenderedPage(0);
    lastScrolledHighlightKeyRef.current = "";

    const bytes = data instanceof ArrayBuffer ? new Uint8Array(data.slice(0)) : new Uint8Array(data);
    const loadingTask = pdfjsLib.getDocument({ data: bytes });

    loadingTask.promise
      .then((doc) => {
        if (cancelled) {
          void doc.cleanup();
          return;
        }
        setPdfDoc(doc);
        setNumPages(doc.numPages);
        const start = initialPage && initialPage >= 1 ? Math.min(initialPage, doc.numPages) : 1;
        setPage(start);
        setPageInput(String(start));
        setLoading(false);
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        setError(err instanceof Error ? err.message : "Could not render PDF document.");
        setLoading(false);
      });

    return () => {
      cancelled = true;
      void loadingTask.destroy();
    };
  }, [data]);

  // Jump smoothly when the caller updates initialPage or selects a new citation highlight.
  useEffect(() => {
    const prevInitialPage = prevInitialPageRef.current;
    prevInitialPageRef.current = initialPage;
    if (numPages === 0) return;
    if (initialPage && initialPage >= 1) {
      const clamped = Math.min(initialPage, numPages);
      lastScrolledHighlightKeyRef.current = "";
      setPage(clamped);
      setPageInput(String(clamped));
    } else if (prevInitialPage && prevInitialPage >= 1) {
      lastScrolledHighlightKeyRef.current = "";
      setPage(1);
      setPageInput("1");
    }
  }, [initialPage, highlights, numPages]);

  // Render the active page onto the HiDPI canvas.
  useEffect(() => {
    if (!pdfDoc || !canvasRef.current || page < 1 || page > pdfDoc.numPages) return;
    let cancelled = false;

    const renderPage = async () => {
      if (renderTaskRef.current) {
        try {
          renderTaskRef.current.cancel();
        } catch {
          // Ignore cancellation errors from an already-completed render task.
        }
        renderTaskRef.current = null;
      }

      setRendering(true);
      try {
        const pdfPage = await pdfDoc.getPage(page);
        if (cancelled) return;

        const baseViewport = pdfPage.getViewport({ scale: 1 });
        let targetScale = scale;
        if (fitWidth && containerWidth > 120 && baseViewport.width > 0) {
          targetScale = Math.min(MAX_SCALE, Math.max(0.25, containerWidth / baseViewport.width));
          if (Math.abs(targetScale - scale) > 0.02) {
            setScale(targetScale);
          }
        }

        const viewport = pdfPage.getViewport({ scale: targetScale });
        const canvas = canvasRef.current;
        if (!canvas || cancelled) return;

        const dpr = typeof window !== "undefined" ? Math.min(window.devicePixelRatio || 1, 2.5) : 1;
        canvas.width = Math.max(1, Math.floor(viewport.width * dpr));
        canvas.height = Math.max(1, Math.floor(viewport.height * dpr));
        canvas.style.width = `${Math.floor(viewport.width)}px`;
        canvas.style.height = "auto";

        const task = pdfPage.render({
          canvas,
          viewport,
          transform: dpr !== 1 ? [dpr, 0, 0, dpr, 0, 0] : undefined,
        });
        renderTaskRef.current = task;
        await task.promise;
        if (!cancelled) {
          setRenderedPage(page);
          setRenderSeq((n) => n + 1);
        }
      } catch (err: unknown) {
        if (cancelled) return;
        const name = err && typeof err === "object" && "name" in err ? String((err as { name: unknown }).name) : "";
        if (name !== "RenderingCancelledException") {
          setError(err instanceof Error ? err.message : "Failed to render PDF page.");
        }
      } finally {
        if (!cancelled) setRendering(false);
      }
    };

    void renderPage();
    return () => {
      cancelled = true;
      if (renderTaskRef.current) {
        try {
          renderTaskRef.current.cancel();
        } catch {
          // Ignore cancellation errors.
        }
        renderTaskRef.current = null;
      }
    };
  }, [pdfDoc, page, scale, fitWidth, containerWidth]);

  // Smoothly scroll the first active citation highlight into view after canvas paint.
  useEffect(() => {
    if (renderSeq === 0 || renderedPage !== page || pageHighlights.length === 0) return;
    const first = pageHighlights[0];
    const key = `${page}:${pageHighlights.length}:${first.l}:${first.t}:${first.r}:${first.b}`;
    if (lastScrolledHighlightKeyRef.current === key) return;
    lastScrolledHighlightKeyRef.current = key;
    const frame = requestAnimationFrame(() => {
      firstHighlightRef.current?.scrollIntoView({ block: "center", behavior: "smooth" });
    });
    return () => cancelAnimationFrame(frame);
  }, [renderSeq, renderedPage, page, pageHighlights]);

  const goToPage = (next: number) => {
    if (numPages === 0) return;
    const clamped = Math.max(1, Math.min(numPages, next));
    setPage(clamped);
    setPageInput(String(clamped));
    if (viewportRef.current) {
      viewportRef.current.scrollTo({ top: 0, behavior: "smooth" });
    }
    if (clamped !== page) {
      onPageChange?.(clamped);
    }
  };

  const commitPageInput = () => {
    const parsed = Number.parseInt(pageInput.trim(), 10);
    if (!Number.isNaN(parsed)) {
      goToPage(parsed);
    } else {
      setPageInput(String(page));
    }
  };

  const zoomBy = (delta: number) => {
    setFitWidth(false);
    setScale((prev) => Math.round(Math.min(MAX_SCALE, Math.max(MIN_SCALE, prev + delta)) * 100) / 100);
  };

  const resetZoom = () => {
    setFitWidth(false);
    setScale(1.0);
  };

  const zoomPercent = Math.round(scale * 100);

  return (
    <div className={`flex min-h-0 flex-1 flex-col bg-muted/30 ${className}`}>
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-1.5 border-b border-border bg-background/90 px-3 py-1.5 backdrop-blur-sm">
        <div className="flex items-center gap-1">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-8 pointer-coarse:size-10"
            disabled={page <= 1 || numPages === 0}
            aria-label="Previous page"
            onClick={() => goToPage(page - 1)}
          >
            <ChevronLeft className="size-4" />
          </Button>
          <div className="flex items-center gap-1.5 text-sm text-muted-foreground">
            <Input
              type="text"
              inputMode="numeric"
              aria-label="Page number"
              value={pageInput}
              disabled={numPages === 0}
              onChange={(e) => setPageInput(e.target.value)}
              onBlur={commitPageInput}
              onKeyDown={(e) => {
                if (e.key === "Enter") commitPageInput();
              }}
              className="h-7 w-11 px-1.5 text-center text-sm tabular-nums"
            />
            <span className="tabular-nums">/ {numPages || "—"}</span>
          </div>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-8 pointer-coarse:size-10"
            disabled={page >= numPages || numPages === 0}
            aria-label="Next page"
            onClick={() => goToPage(page + 1)}
          >
            <ChevronRight className="size-4" />
          </Button>
          {highlightedPages.length > 1 ? (
            <div className="ml-1 inline-flex flex-wrap items-center gap-1 rounded-full border border-amber-500/40 bg-amber-500/12 px-2 py-0.5 text-sm font-medium text-amber-800 dark:text-amber-300">
              <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
              <span className="hidden sm:inline">Highlighted:</span>
              {highlightedPages.map((p) => (
                <button
                  key={p}
                  type="button"
                  onClick={() => goToPage(p)}
                  className={`rounded-full px-1.5 py-0.2 tabular-nums transition-colors ${
                    p === page
                      ? "bg-amber-500/30 font-semibold text-amber-950 dark:text-amber-100"
                      : "hover:bg-amber-500/20"
                  }`}
                >
                  p. {p}
                </button>
              ))}
            </div>
          ) : highlightedPages.length === 1 ? (
            pageHighlights.length > 0 ? (
              <span className="ml-1 inline-flex items-center gap-1.5 rounded-full border border-amber-500/40 bg-amber-500/15 px-2.5 py-0.5 text-sm font-medium text-amber-800 dark:text-amber-300">
                <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
                Highlighted excerpt
              </span>
            ) : (
              <button
                type="button"
                onClick={() => goToPage(highlightedPages[0])}
                className="ml-1 inline-flex items-center gap-1.5 rounded-full border border-amber-500/40 bg-amber-500/10 px-2.5 py-0.5 text-sm font-medium text-amber-800 transition-colors hover:bg-amber-500/20 dark:text-amber-300"
              >
                <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
                Highlight on p. {highlightedPages[0]}
              </button>
            )
          ) : null}
        </div>

        <div className="flex items-center gap-1">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-8 pointer-coarse:size-10"
            disabled={scale <= MIN_SCALE}
            aria-label="Zoom out"
            onClick={() => zoomBy(-ZOOM_STEP)}
          >
            <Minus className="size-3.5" />
          </Button>
          <button
            type="button"
            onClick={resetZoom}
            title="Reset zoom to 100%"
            className="min-w-12 rounded-md px-2 py-1 text-center text-sm tabular-nums text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
          >
            {zoomPercent}%
          </button>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-8 pointer-coarse:size-10"
            disabled={scale >= MAX_SCALE}
            aria-label="Zoom in"
            onClick={() => zoomBy(ZOOM_STEP)}
          >
            <Plus className="size-3.5" />
          </Button>
          <Button
            type="button"
            variant={fitWidth ? "secondary" : "ghost"}
            size="sm"
            className="h-7 gap-1 px-2 text-sm"
            onClick={() => setFitWidth((prev) => !prev)}
            title="Fit page width"
          >
            <Maximize2 className="size-3" />
            Fit
          </Button>
        </div>
      </div>

      <div
        ref={viewportRef}
        data-scrollable
        className="relative flex min-h-0 flex-1 flex-col items-center overflow-auto p-3 sm:p-6"
      >
        {loading ? (
          <div className="flex flex-1 flex-col items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
            <Loader2 className="size-5 animate-spin" />
            <span>Loading {filename || "PDF"}…</span>
          </div>
        ) : error ? (
          <div className="flex max-w-md flex-1 flex-col items-center justify-center gap-2 py-16 text-center">
            <AlertCircle className="size-5 text-destructive" />
            <p className="text-sm font-medium text-foreground">Unable to display PDF</p>
            <p className="text-sm text-muted-foreground">{error}</p>
          </div>
        ) : !data ? (
          <div className="flex flex-1 items-center justify-center py-16 text-sm text-muted-foreground">
            No PDF data available.
          </div>
        ) : (
          <div
            className="relative inline-block max-w-full rounded-md border border-border bg-white shadow-sm"
            style={{ lineHeight: 0 }}
          >
            <canvas ref={canvasRef} className="block h-auto max-w-full rounded-md" />
            {pageHighlights.map((h, idx) => (
              <div
                key={`${h.page}-${h.l}-${h.t}-${h.r}-${h.b}-${idx}`}
                ref={idx === 0 ? firstHighlightRef : undefined}
                aria-hidden="true"
                className="pointer-events-none absolute rounded-xs bg-amber-400/30 ring-1 ring-amber-500/70 transition-opacity"
                style={{
                  left: `${Math.max(0, Math.min(1, h.l)) * 100}%`,
                  top: `${Math.max(0, Math.min(1, h.t)) * 100}%`,
                  width: `${Math.max(0.01, Math.min(1, h.r - h.l)) * 100}%`,
                  height: `${Math.max(0.01, Math.min(1, h.b - h.t)) * 100}%`,
                }}
              />
            ))}
            {rendering && (
              <div className="pointer-events-none absolute right-2 top-2 rounded-full bg-background/85 p-1.5 shadow-sm">
                <Loader2 className="size-3.5 animate-spin text-muted-foreground" />
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
