// Self-hosted continuous-scroll PDF viewer powered by pdfjs-dist with a
// Vite-bundled worker (zero external CDN requests), lazy IntersectionObserver
// page rendering with offscreen canvas eviction, initial 100% width cap,
// HiDPI canvas rendering, zoom controls, and smooth citation highlight jumps.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import * as pdfjsLib from "pdfjs-dist";
import type { PDFDocumentProxy, RenderTask } from "pdfjs-dist/types/src/display/api";
import { AlertCircle, Loader2, Maximize2, Minus, Plus } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import type { ChunkBBox } from "../../lib/api/spaces";

pdfjsLib.GlobalWorkerOptions.workerSrc = new URL("pdfjs-dist/build/pdf.worker.min.mjs", import.meta.url).toString();

// Standard PDF points (72 DPI) -> CSS pixels (96 DPI) conversion so 100% zoom
// matches physical document size in browsers (e.g. US Letter 612pt -> 816px).
const PDF_CSS_UNITS = 96 / 72;
const MIN_SCALE = 0.25;
const MAX_SCALE = 3.0;
const ZOOM_STEP = 0.2;
const DEFAULT_PAGE_SIZE = { width: 612, height: 792 };
const RENDER_BUFFER_PAGES = 1;
const OBSERVER_ROOT_MARGIN = "900px 0px";

export interface PdfViewerProps {
  data: ArrayBuffer | Uint8Array | null;
  initialPage?: number | null;
  highlights?: ChunkBBox[];
  filename?: string;
  className?: string;
  onPageChange?: (page: number, opts?: { replace?: boolean }) => void;
}

interface PageSize {
  width: number;
  height: number;
}

interface PdfPageRowProps {
  pdfDoc: PDFDocumentProxy;
  pageNumber: number;
  baseSize: PageSize;
  scale: number;
  fitWidth: boolean;
  containerWidth: number;
  isActive: boolean;
  highlights: ChunkBBox[];
  isHighlightScrollTarget: boolean;
  registerPageEl: (pageNumber: number, el: HTMLDivElement | null) => void;
  onMeasuredSize: (pageNumber: number, size: PageSize) => void;
  onPageRendered: (pageNumber: number) => void;
  firstHighlightRef: React.MutableRefObject<HTMLDivElement | null>;
}

/** Computes a page's effective zoom scale, capping initial fit-width at 100%
 * (scale <= 1.0) and never exceeding the available container width. */
export function computeFitScale(containerWidth: number, baseWidth: number): number {
  if (containerWidth <= 0 || baseWidth <= 0) return 1.0;
  const naturalWidth = baseWidth * PDF_CSS_UNITS;
  return Math.min(1.0, Math.max(MIN_SCALE, containerWidth / naturalWidth));
}

function PdfPageRow({
  pdfDoc,
  pageNumber,
  baseSize,
  scale,
  fitWidth,
  containerWidth,
  isActive,
  highlights,
  isHighlightScrollTarget,
  registerPageEl,
  onMeasuredSize,
  onPageRendered,
  firstHighlightRef,
}: PdfPageRowProps) {
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const renderTaskRef = useRef<RenderTask | null>(null);
  const [rendering, setRendering] = useState(false);
  const [hasRendered, setHasRendered] = useState(false);
  const [pageError, setPageError] = useState<string | null>(null);

  const setCanvasRef = useCallback((el: HTMLCanvasElement | null) => {
    if (!el && canvasRef.current) {
      canvasRef.current.width = 0;
      canvasRef.current.height = 0;
    }
    canvasRef.current = el;
  }, []);

  const pageScale = useMemo(() => {
    if (!fitWidth) return scale;
    return Math.min(scale, computeFitScale(containerWidth, baseSize.width));
  }, [fitWidth, scale, containerWidth, baseSize.width]);

  const displayWidth = Math.max(1, Math.floor(baseSize.width * PDF_CSS_UNITS * pageScale));

  useEffect(() => {
    if (!isActive) {
      setHasRendered(false);
      setRendering(false);
      setPageError(null);
      return;
    }

    let cancelled = false;
    const render = async () => {
      if (renderTaskRef.current) {
        try {
          renderTaskRef.current.cancel();
        } catch {
          // Ignore cancellation errors from an already-completed render task.
        }
        renderTaskRef.current = null;
      }

      setRendering(true);
      setPageError(null);
      try {
        const pdfPage = await pdfDoc.getPage(pageNumber);
        if (cancelled) return;

        const baseVp = pdfPage.getViewport({ scale: 1 });
        if (Math.abs(baseVp.width - baseSize.width) > 1 || Math.abs(baseVp.height - baseSize.height) > 1) {
          onMeasuredSize(pageNumber, { width: baseVp.width, height: baseVp.height });
        }

        const effectivePageScale = fitWidth ? Math.min(scale, computeFitScale(containerWidth, baseVp.width)) : scale;
        const viewport = pdfPage.getViewport({ scale: effectivePageScale * PDF_CSS_UNITS });
        const canvas = canvasRef.current;
        if (!canvas || cancelled) return;

        const dpr = typeof window !== "undefined" ? Math.min(window.devicePixelRatio || 1, 2.5) : 1;
        canvas.width = Math.max(1, Math.floor(viewport.width * dpr));
        canvas.height = Math.max(1, Math.floor(viewport.height * dpr));

        const task = pdfPage.render({
          canvas,
          viewport,
          transform: dpr !== 1 ? [dpr, 0, 0, dpr, 0, 0] : undefined,
        });
        renderTaskRef.current = task;
        await task.promise;
        if (!cancelled) {
          setHasRendered(true);
          onPageRendered(pageNumber);
        }
      } catch (err: unknown) {
        if (cancelled) return;
        const name = err && typeof err === "object" && "name" in err ? String((err as { name: unknown }).name) : "";
        if (name !== "RenderingCancelledException") {
          setPageError(err instanceof Error ? err.message : "Failed to render PDF page.");
        }
      } finally {
        if (!cancelled) setRendering(false);
      }
    };

    void render();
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
  }, [
    isActive,
    pdfDoc,
    pageNumber,
    pageScale,
    fitWidth,
    scale,
    containerWidth,
    baseSize.width,
    baseSize.height,
    onMeasuredSize,
    onPageRendered,
  ]);

  const setRef = useCallback(
    (el: HTMLDivElement | null) => {
      registerPageEl(pageNumber, el);
    },
    [pageNumber, registerPageEl],
  );

  return (
    <div
      ref={setRef}
      data-pdf-page={pageNumber}
      className="relative mx-auto shrink-0 overflow-hidden rounded-md border border-border bg-white shadow-sm"
      style={{
        width: `${displayWidth}px`,
        maxWidth: fitWidth ? "100%" : undefined,
        aspectRatio: `${baseSize.width} / ${baseSize.height}`,
        lineHeight: 0,
      }}
    >
      {isActive ? <canvas ref={setCanvasRef} className="block h-full w-full rounded-md" /> : null}

      {highlights.map((h, idx) => (
        <div
          key={`${h.page}-${h.l}-${h.t}-${h.r}-${h.b}-${idx}`}
          ref={isHighlightScrollTarget && idx === 0 ? firstHighlightRef : undefined}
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

      {isActive && pageError && (
        <div
          role="alert"
          className="absolute inset-0 flex flex-col items-center justify-center gap-1.5 bg-background/95 p-4 text-center"
        >
          <AlertCircle className="size-4 text-destructive" aria-hidden="true" />
          <p className="text-sm font-medium text-foreground">Unable to render page {pageNumber}</p>
          <p className="max-w-xs text-sm text-muted-foreground">{pageError}</p>
        </div>
      )}

      {isActive && rendering && !hasRendered && !pageError && (
        <div className="pointer-events-none absolute inset-0 flex items-center justify-center bg-white/80">
          <Loader2 className="size-5 animate-spin text-muted-foreground" />
        </div>
      )}
    </div>
  );
}

function buildActiveWindow(centerPages: Iterable<number>, numPages: number): Set<number> {
  const next = new Set<number>();
  for (const p of centerPages) {
    for (let d = -RENDER_BUFFER_PAGES; d <= RENDER_BUFFER_PAGES; d++) {
      const candidate = p + d;
      if (candidate >= 1 && candidate <= numPages) {
        next.add(candidate);
      }
    }
  }
  return next;
}

function setsEqual(a: Set<number>, b: Set<number>): boolean {
  if (a.size !== b.size) return false;
  for (const item of a) {
    if (!b.has(item)) return false;
  }
  return true;
}

export function PdfViewer({ data, initialPage, highlights, filename, className = "", onPageChange }: PdfViewerProps) {
  const [pdfDoc, setPdfDoc] = useState<PDFDocumentProxy | null>(null);
  const [numPages, setNumPages] = useState(0);
  const [currentPage, setCurrentPage] = useState(() => (initialPage && initialPage >= 1 ? initialPage : 1));
  const [pageInput, setPageInput] = useState(() => String(initialPage && initialPage >= 1 ? initialPage : 1));
  const [manualScale, setManualScale] = useState(1.0);
  const [fitWidth, setFitWidth] = useState(true);
  const [containerWidth, setContainerWidth] = useState(0);
  const [defaultPageSize, setDefaultPageSize] = useState<PageSize>(DEFAULT_PAGE_SIZE);
  const [pageSizes, setPageSizes] = useState<Record<number, PageSize>>({});
  const [activePages, setActivePages] = useState<Set<number>>(() => new Set([1]));
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [renderedSeqByPage, setRenderedSeqByPage] = useState<Record<number, number>>({});

  const viewportRef = useRef<HTMLDivElement | null>(null);
  const pageElsRef = useRef<Map<number, HTMLDivElement>>(new Map());
  const visiblePagesRef = useRef<Set<number>>(new Set());
  const pinnedPageRef = useRef<number | null>(initialPage && initialPage >= 1 ? initialPage : 1);
  const inputFocusedRef = useRef(false);
  const firstHighlightRef = useRef<HTMLDivElement | null>(null);
  const lastScrolledHighlightKeyRef = useRef<string>("");
  const prevInitialPageRef = useRef<number | null | undefined>(initialPage);
  const lastReportedPageRef = useRef<number | null>(null);
  const suppressHighlightScrollRef = useRef<boolean>(false);
  const syncedUrlPageRef = useRef<number>(initialPage && initialPage >= 1 ? initialPage : 1);
  const currentPageRef = useRef<number>(currentPage);
  currentPageRef.current = currentPage;
  const programmaticScrollUntilRef = useRef<number>(0);
  const reconcileScrollTimerRef = useRef<number | null>(null);
  const scrollRafRef = useRef<number | null>(null);
  const observerRef = useRef<IntersectionObserver | null>(null);

  const highlightsByPage = useMemo(() => {
    const map = new Map<number, ChunkBBox[]>();
    for (const h of highlights ?? []) {
      if (h.page < 1) continue;
      const list = map.get(h.page);
      if (list) list.push(h);
      else map.set(h.page, [h]);
    }
    return map;
  }, [highlights]);

  const highlightedPages = useMemo(() => Array.from(highlightsByPage.keys()).sort((a, b) => a - b), [highlightsByPage]);

  const highlightTargetPage = useMemo(() => {
    if (highlightedPages.length === 0) return null;
    if (initialPage && highlightsByPage.has(initialPage)) return initialPage;
    return highlightedPages[0];
  }, [highlightedPages, highlightsByPage, initialPage]);

  const effectiveScale = useMemo(() => {
    if (!fitWidth) return manualScale;
    return computeFitScale(containerWidth, defaultPageSize.width);
  }, [fitWidth, manualScale, containerWidth, defaultPageSize.width]);

  const refreshActivePages = useCallback((total: number) => {
    if (total <= 0) return;
    const seeds = new Set<number>(visiblePagesRef.current);
    if (pinnedPageRef.current && pinnedPageRef.current >= 1 && pinnedPageRef.current <= total) {
      seeds.add(pinnedPageRef.current);
    }
    if (seeds.size === 0) {
      seeds.add(1);
    }
    const next = buildActiveWindow(seeds, total);
    setActivePages((prev) => (setsEqual(prev, next) ? prev : next));
  }, []);

  // Measure the scrollable viewport width for capped 100% fit-width scaling.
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

  // Load PDF document and measure page 1 base viewport for immediate continuous layout.
  useEffect(() => {
    if (!data) {
      setPdfDoc(null);
      setNumPages(0);
      setPageSizes({});
      setRenderedSeqByPage({});
      setError(null);
      setLoading(false);
      return;
    }

    let cancelled = false;
    setLoading(true);
    setError(null);
    setPageSizes({});
    setRenderedSeqByPage({});
    visiblePagesRef.current = new Set();
    lastScrolledHighlightKeyRef.current = "";

    const bytes = data instanceof ArrayBuffer ? new Uint8Array(data.slice(0)) : new Uint8Array(data);
    const loadingTask = pdfjsLib.getDocument({ data: bytes });

    loadingTask.promise
      .then(async (doc) => {
        if (cancelled) {
          void doc.cleanup();
          return;
        }
        let firstSize = DEFAULT_PAGE_SIZE;
        try {
          const firstPage = await doc.getPage(1);
          if (!cancelled) {
            const vp = firstPage.getViewport({ scale: 1 });
            if (vp.width > 0 && vp.height > 0) {
              firstSize = { width: vp.width, height: vp.height };
            }
          }
        } catch {
          // Fall back to standard Letter dimensions if page 1 probe fails.
        }
        if (cancelled) {
          void doc.cleanup();
          return;
        }

        const start = initialPage && initialPage >= 1 ? Math.min(initialPage, doc.numPages) : 1;
        pinnedPageRef.current = start;
        setDefaultPageSize(firstSize);
        setPageSizes({ 1: firstSize });
        setPdfDoc(doc);
        setNumPages(doc.numPages);
        setCurrentPage(start);
        setPageInput(String(start));
        setActivePages(buildActiveWindow([start], doc.numPages));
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

  const scrollToPage = useCallback(
    (targetPage: number, behavior: ScrollBehavior = "smooth") => {
      if (numPages === 0) return;
      const clamped = Math.max(1, Math.min(numPages, targetPage));
      programmaticScrollUntilRef.current = Date.now() + 400;
      pinnedPageRef.current = clamped;
      refreshActivePages(numPages);
      setCurrentPage(clamped);
      setPageInput(String(clamped));
      const pageEl = pageElsRef.current.get(clamped);
      const viewport = viewportRef.current;
      if (pageEl && viewport) {
        const top = Math.max(0, pageEl.offsetTop - 16);
        if (typeof viewport.scrollTo === "function") {
          viewport.scrollTo({ top, behavior });
        } else {
          viewport.scrollTop = top;
        }
      } else {
        pageEl?.scrollIntoView?.({ block: "start", behavior });
      }
    },
    [numPages, refreshActivePages],
  );

  // Sync when caller updates initialPage or selects a new citation highlight (e.g. URL navigation / Go to chunk).
  useEffect(() => {
    const prevInitialPage = prevInitialPageRef.current;
    prevInitialPageRef.current = initialPage;
    if (numPages === 0) return;
    if (initialPage && initialPage >= 1) {
      const clamped = Math.min(initialPage, numPages);
      syncedUrlPageRef.current = clamped;
      if (lastReportedPageRef.current === clamped) {
        lastReportedPageRef.current = null;
        return;
      }
      suppressHighlightScrollRef.current = false;
      lastScrolledHighlightKeyRef.current = "";
      scrollToPage(clamped, "auto");
    } else if (prevInitialPage && prevInitialPage >= 1) {
      syncedUrlPageRef.current = 1;
      lastReportedPageRef.current = null;
      suppressHighlightScrollRef.current = false;
      lastScrolledHighlightKeyRef.current = "";
      scrollToPage(1, "auto");
    }
  }, [initialPage, highlights, numPages, scrollToPage]);

  // Observe page slots as the user scrolls so only visible pages (+ buffer) render.
  useEffect(() => {
    const viewport = viewportRef.current;
    if (!viewport || numPages === 0 || typeof IntersectionObserver === "undefined") {
      return;
    }

    const observer = new IntersectionObserver(
      (entries) => {
        let changed = false;
        for (const entry of entries) {
          const raw = (entry.target as HTMLElement).dataset.pdfPage;
          const pageNum = raw ? Number.parseInt(raw, 10) : Number.NaN;
          if (Number.isNaN(pageNum)) continue;
          if (entry.isIntersecting) {
            if (!visiblePagesRef.current.has(pageNum)) {
              visiblePagesRef.current.add(pageNum);
              changed = true;
            }
          } else if (visiblePagesRef.current.delete(pageNum)) {
            changed = true;
          }
        }
        if (changed) {
          refreshActivePages(numPages);
        }
      },
      {
        root: viewport,
        rootMargin: OBSERVER_ROOT_MARGIN,
        threshold: 0.01,
      },
    );

    observerRef.current = observer;
    for (const el of pageElsRef.current.values()) {
      observer.observe(el);
    }

    return () => {
      observer.disconnect();
      observerRef.current = null;
    };
  }, [numPages, pdfDoc, refreshActivePages]);

  const registerPageEl = useCallback((pageNumber: number, el: HTMLDivElement | null) => {
    const prev = pageElsRef.current.get(pageNumber);
    if (prev && observerRef.current) {
      observerRef.current.unobserve(prev);
    }
    if (el) {
      pageElsRef.current.set(pageNumber, el);
      observerRef.current?.observe(el);
    } else {
      pageElsRef.current.delete(pageNumber);
    }
  }, []);

  const handleMeasuredSize = useCallback((pageNumber: number, size: PageSize) => {
    setPageSizes((prev) => {
      const existing = prev[pageNumber];
      if (existing && Math.abs(existing.width - size.width) <= 1 && Math.abs(existing.height - size.height) <= 1) {
        return prev;
      }
      return { ...prev, [pageNumber]: size };
    });
  }, []);

  const handlePageRendered = useCallback((pageNumber: number) => {
    setRenderedSeqByPage((prev) => ({ ...prev, [pageNumber]: (prev[pageNumber] ?? 0) + 1 }));
  }, []);

  // Track which page is currently in view while scrolling (without mutating URL history).
  const handleScroll = useCallback(() => {
    if (scrollRafRef.current !== null) return;
    scrollRafRef.current = requestAnimationFrame(() => {
      scrollRafRef.current = null;
      const viewport = viewportRef.current;
      if (!viewport || numPages === 0) return;

      const anchorY = viewport.scrollTop + viewport.clientHeight * 0.3;
      let bestPage = currentPage;
      let bestDistance = Number.POSITIVE_INFINITY;

      for (const [pageNum, el] of pageElsRef.current.entries()) {
        const top = el.offsetTop;
        const bottom = top + el.offsetHeight;
        if (anchorY >= top && anchorY <= bottom) {
          bestPage = pageNum;
          bestDistance = 0;
          break;
        }
        const dist = anchorY < top ? top - anchorY : anchorY - bottom;
        if (dist < bestDistance) {
          bestDistance = dist;
          bestPage = pageNum;
        }
      }

      if (bestPage !== currentPage) {
        pinnedPageRef.current = bestPage;
        setCurrentPage(bestPage);
        if (!inputFocusedRef.current) {
          setPageInput(String(bestPage));
        }
        refreshActivePages(numPages);
        const remainingGuardMs = programmaticScrollUntilRef.current - Date.now();
        if (remainingGuardMs <= 0) {
          if (reconcileScrollTimerRef.current !== null) {
            window.clearTimeout(reconcileScrollTimerRef.current);
            reconcileScrollTimerRef.current = null;
          }
          suppressHighlightScrollRef.current = true;
          lastReportedPageRef.current = bestPage;
          syncedUrlPageRef.current = bestPage;
          onPageChange?.(bestPage, { replace: true });
        } else {
          if (reconcileScrollTimerRef.current !== null) {
            window.clearTimeout(reconcileScrollTimerRef.current);
          }
          reconcileScrollTimerRef.current = window.setTimeout(() => {
            reconcileScrollTimerRef.current = null;
            const settledPage = currentPageRef.current;
            if (settledPage !== syncedUrlPageRef.current) {
              suppressHighlightScrollRef.current = true;
              lastReportedPageRef.current = settledPage;
              syncedUrlPageRef.current = settledPage;
              onPageChange?.(settledPage, { replace: true });
            }
          }, remainingGuardMs + 20);
        }
      }
    });
  }, [currentPage, numPages, onPageChange, refreshActivePages]);

  useEffect(() => {
    return () => {
      if (scrollRafRef.current !== null) {
        cancelAnimationFrame(scrollRafRef.current);
      }
      if (reconcileScrollTimerRef.current !== null) {
        window.clearTimeout(reconcileScrollTimerRef.current);
      }
    };
  }, []);

  const targetRenderedSeq = highlightTargetPage ? (renderedSeqByPage[highlightTargetPage] ?? 0) : 0;

  // Smoothly scroll the first active citation highlight into view after its page paints.
  useEffect(() => {
    if (!highlightTargetPage || targetRenderedSeq === 0 || suppressHighlightScrollRef.current) return;
    const targetHighlights = highlightsByPage.get(highlightTargetPage);
    if (!targetHighlights || targetHighlights.length === 0) return;
    const first = targetHighlights[0];
    const key = `${highlightTargetPage}:${targetHighlights.length}:${first.l}:${first.t}:${first.r}:${first.b}`;
    if (lastScrolledHighlightKeyRef.current === key) return;
    const frame = requestAnimationFrame(() => {
      if (suppressHighlightScrollRef.current) return;
      const target = firstHighlightRef.current;
      if (!target) return;
      programmaticScrollUntilRef.current = Date.now() + 400;
      lastScrolledHighlightKeyRef.current = key;
      target.scrollIntoView?.({ block: "center", behavior: "smooth" });
    });
    return () => cancelAnimationFrame(frame);
  }, [highlightTargetPage, highlightsByPage, targetRenderedSeq]);

  const jumpToPage = (next: number) => {
    if (numPages === 0) return;
    const clamped = Math.max(1, Math.min(numPages, next));
    const changed = clamped !== currentPage;
    suppressHighlightScrollRef.current = false;
    if (reconcileScrollTimerRef.current !== null) {
      window.clearTimeout(reconcileScrollTimerRef.current);
      reconcileScrollTimerRef.current = null;
    }
    scrollToPage(clamped, "smooth");
    if (changed) {
      lastReportedPageRef.current = clamped;
      syncedUrlPageRef.current = clamped;
      onPageChange?.(clamped);
    }
  };

  const commitPageInput = () => {
    const parsed = Number.parseInt(pageInput.trim(), 10);
    if (!Number.isNaN(parsed)) {
      jumpToPage(parsed);
    } else {
      setPageInput(String(currentPage));
    }
  };

  const zoomBy = (delta: number) => {
    const base = effectiveScale;
    setFitWidth(false);
    setManualScale(Math.round(Math.min(MAX_SCALE, Math.max(MIN_SCALE, base + delta)) * 100) / 100);
  };

  const resetZoom = () => {
    setFitWidth(false);
    setManualScale(1.0);
  };

  const toggleFitWidth = () => {
    if (fitWidth) {
      setManualScale(Math.round(effectiveScale * 100) / 100);
      setFitWidth(false);
    } else {
      setFitWidth(true);
    }
  };

  const zoomPercent = Math.round(effectiveScale * 100);
  const pageNumbers = useMemo(() => Array.from({ length: numPages }, (_, i) => i + 1), [numPages]);

  return (
    <div className={`flex min-h-0 flex-1 flex-col bg-muted/30 ${className}`}>
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-1.5 border-b border-border bg-background/90 px-3 py-1.5 backdrop-blur-sm">
        <div className="flex items-center gap-1.5">
          <div className="flex items-center gap-1.5 text-sm text-muted-foreground">
            <Input
              type="text"
              inputMode="numeric"
              aria-label="Page number"
              value={pageInput}
              disabled={numPages === 0}
              onFocus={() => {
                inputFocusedRef.current = true;
              }}
              onChange={(e) => setPageInput(e.target.value)}
              onBlur={() => {
                inputFocusedRef.current = false;
                commitPageInput();
              }}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  commitPageInput();
                  e.currentTarget.blur();
                }
              }}
              className="h-7 w-11 px-1.5 text-center text-sm tabular-nums"
            />
            <span className="tabular-nums">/ {numPages || "—"}</span>
          </div>

          {highlightedPages.length > 1 ? (
            <div className="ml-1 inline-flex flex-wrap items-center gap-1 rounded-full border border-amber-500/40 bg-amber-500/12 px-2 py-0.5 text-sm font-medium text-amber-800 dark:text-amber-300">
              <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
              <span className="hidden sm:inline">Highlighted:</span>
              {highlightedPages.map((p) => (
                <button
                  key={p}
                  type="button"
                  onClick={() => jumpToPage(p)}
                  className={`rounded-full px-1.5 py-0.2 tabular-nums transition-colors ${
                    p === currentPage
                      ? "bg-amber-500/30 font-semibold text-amber-950 dark:text-amber-100"
                      : "hover:bg-amber-500/20"
                  }`}
                >
                  p. {p}
                </button>
              ))}
            </div>
          ) : highlightedPages.length === 1 ? (
            highlightsByPage.has(currentPage) ? (
              <span className="ml-1 inline-flex items-center gap-1.5 rounded-full border border-amber-500/40 bg-amber-500/15 px-2.5 py-0.5 text-sm font-medium text-amber-800 dark:text-amber-300">
                <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
                Highlighted excerpt
              </span>
            ) : (
              <button
                type="button"
                onClick={() => jumpToPage(highlightedPages[0])}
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
            disabled={effectiveScale <= MIN_SCALE}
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
            disabled={effectiveScale >= MAX_SCALE}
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
            onClick={toggleFitWidth}
            title="Fit page width (up to 100%)"
          >
            <Maximize2 className="size-3" />
            Fit
          </Button>
        </div>
      </div>

      <div
        ref={viewportRef}
        data-scrollable
        onScroll={handleScroll}
        className="relative flex min-h-0 flex-1 flex-col overflow-auto p-3 sm:p-6"
      >
        {loading ? (
          <div className="flex flex-1 flex-col items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
            <Loader2 className="size-5 animate-spin" />
            <span>Loading {filename || "PDF"}…</span>
          </div>
        ) : error ? (
          <div className="mx-auto flex max-w-md flex-1 flex-col items-center justify-center gap-2 py-16 text-center">
            <AlertCircle className="size-5 text-destructive" />
            <p className="text-sm font-medium text-foreground">Unable to display PDF</p>
            <p className="text-sm text-muted-foreground">{error}</p>
          </div>
        ) : !data ? (
          <div className="flex flex-1 items-center justify-center py-16 text-sm text-muted-foreground">
            No PDF data available.
          </div>
        ) : pdfDoc ? (
          <div className="flex min-w-full flex-col gap-4">
            {pageNumbers.map((pageNumber) => (
              <PdfPageRow
                key={pageNumber}
                pdfDoc={pdfDoc}
                pageNumber={pageNumber}
                baseSize={pageSizes[pageNumber] ?? defaultPageSize}
                scale={effectiveScale}
                fitWidth={fitWidth}
                containerWidth={containerWidth}
                isActive={activePages.has(pageNumber)}
                highlights={highlightsByPage.get(pageNumber) ?? []}
                isHighlightScrollTarget={highlightTargetPage === pageNumber}
                registerPageEl={registerPageEl}
                onMeasuredSize={handleMeasuredSize}
                onPageRendered={handlePageRendered}
                firstHighlightRef={firstHighlightRef}
              />
            ))}
          </div>
        ) : null}
      </div>
    </div>
  );
}
