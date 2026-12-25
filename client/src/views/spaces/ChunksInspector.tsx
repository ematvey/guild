// Interactive Chunks Inspector tab for Space documents: lazily paginates
// indexed chunks, supports instant in-list filtering, shows token/embedding
// metadata, contextual prefixes, collapsible parent sections, and click-to-jump
// PDF bounding-box highlighting.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  AlertCircleIcon,
  ArrowDown01Icon,
  ArrowRight01Icon,
  Cancel01Icon,
  File01Icon,
  Layers01Icon,
  Loading02Icon,
  Search01Icon,
  SparklesIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { listSpaceDocumentChunks, type SpaceChunk } from "../../lib/api/spaces";

const PAGE_LIMIT = 30;

export interface ChunksInspectorProps {
  spaceId: string;
  docId: string;
  includeDeleted?: boolean;
  versionKey?: string | number;
  totalHint?: number;
  isIndexing?: boolean;
  onTotalChange?: (total: number) => void;
  isPdf: boolean;
  activeChunkIndex?: number | null;
  onHighlightPdfChunk?: (chunk: SpaceChunk) => void;
}

function ChunkCard({
  chunk,
  isPdf,
  isActive,
  onHighlightPdfChunk,
}: {
  chunk: SpaceChunk;
  isPdf: boolean;
  isActive: boolean;
  onHighlightPdfChunk?: (chunk: SpaceChunk) => void;
}) {
  const [parentOpen, setParentOpen] = useState(false);

  const bboxPages = Array.from(new Set((chunk.bboxes ?? []).map((b) => b.page).filter((p) => p >= 1))).sort(
    (a, b) => a - b,
  );
  const targetPage = bboxPages[0] ?? chunk.page_number ?? null;
  const pageLabel =
    bboxPages.length > 1
      ? `Pages ${bboxPages[0]}–${bboxPages[bboxPages.length - 1]}`
      : targetPage !== null
        ? `Page ${targetPage}`
        : null;
  const hasDistinctParent = Boolean(
    chunk.parent_content && chunk.parent_content.trim() !== "" && chunk.parent_content.trim() !== chunk.content.trim(),
  );
  const embeddingLabel = chunk.embedding_model
    ? chunk.embedding_dims > 0
      ? `${chunk.embedding_model} · ${chunk.embedding_dims} d`
      : chunk.embedding_model
    : null;

  return (
    <article
      className={`rounded-xl border bg-card p-3.5 transition-colors sm:p-4 ${
        isActive ? "border-amber-500/60 bg-amber-500/5 ring-1 ring-amber-500/30" : "border-border"
      }`}
    >
      {/* Card Header */}
      <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          <span className="shrink-0 font-mono text-sm font-medium tabular-nums text-muted-foreground">
            #{chunk.chunk_index}
          </span>
          {chunk.heading_path && (
            <FadeText className="max-w-full text-sm font-medium text-foreground">{chunk.heading_path}</FadeText>
          )}
          {targetPage !== null &&
            pageLabel &&
            (isPdf && onHighlightPdfChunk ? (
              <button
                type="button"
                onClick={() => onHighlightPdfChunk(chunk)}
                title={
                  chunk.bboxes && chunk.bboxes.length > 0
                    ? `Jump to ${pageLabel} and highlight excerpt on PDF`
                    : `Jump to ${pageLabel} on PDF`
                }
                className="inline-flex shrink-0 cursor-pointer items-center gap-1 rounded px-1.5 py-0.5 text-sm font-medium text-primary transition-colors hover:bg-accent"
              >
                <Icon icon={File01Icon} className="size-3.5" />
                {pageLabel}
              </button>
            ) : (
              <span className="shrink-0 text-sm text-muted-foreground">· {pageLabel}</span>
            ))}
          {!isPdf && onHighlightPdfChunk && (
            <button
              type="button"
              onClick={() => onHighlightPdfChunk(chunk)}
              title="Highlight this passage in the document"
              className="inline-flex shrink-0 cursor-pointer items-center gap-1 rounded px-1.5 py-0.5 text-sm font-medium text-primary transition-colors hover:bg-accent"
            >
              <Icon icon={File01Icon} className="size-3.5" />
              Highlight
            </button>
          )}
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-1.5 text-sm text-muted-foreground">
          {chunk.token_count > 0 && <span className="tabular-nums">~{chunk.token_count} tokens</span>}
          {embeddingLabel && (
            <span className="max-w-52 font-mono text-sm text-muted-foreground">
              {chunk.token_count > 0 && <span aria-hidden="true">· </span>}
              <FadeText fadeWidth={12}>{embeddingLabel}</FadeText>
            </span>
          )}
        </div>
      </div>

      {/* Contextual Retrieval Prefix Pill */}
      {chunk.context_prefix && chunk.context_prefix.trim() !== "" && (
        <div className="mb-2.5 flex items-start gap-1.5 rounded-lg border border-border/80 bg-muted/40 px-2.5 py-1.5 text-sm text-muted-foreground">
          <Icon icon={SparklesIcon} className="mt-0.5 size-3.5 shrink-0 text-primary/70" />
          <span className="min-w-0 break-words leading-snug">{chunk.context_prefix}</span>
        </div>
      )}

      {/* Chunk Text */}
      <div className="whitespace-pre-wrap break-words text-sm leading-relaxed text-foreground">{chunk.content}</div>

      {/* Collapsible Parent Section */}
      {hasDistinctParent && chunk.parent_content && (
        <div className="mt-3 border-t border-border/70 pt-2.5">
          <button
            type="button"
            onClick={() => setParentOpen((prev) => !prev)}
            className="inline-flex items-center gap-1 text-sm font-medium text-muted-foreground transition-colors hover:text-foreground"
          >
            {parentOpen ? (
              <Icon icon={ArrowDown01Icon} className="size-3.5" />
            ) : (
              <Icon icon={ArrowRight01Icon} className="size-3.5" />
            )}
            <span>Parent section</span>
          </button>
          {parentOpen && (
            <div className="mt-2 whitespace-pre-wrap break-words rounded-lg border border-border bg-muted/30 p-3 text-sm leading-relaxed text-muted-foreground">
              {chunk.parent_content}
            </div>
          )}
        </div>
      )}
    </article>
  );
}

export function ChunksInspector({
  spaceId,
  docId,
  includeDeleted = false,
  versionKey,
  totalHint = 0,
  isIndexing = false,
  onTotalChange,
  isPdf,
  activeChunkIndex,
  onHighlightPdfChunk,
}: ChunksInspectorProps) {
  const [chunks, setChunks] = useState<SpaceChunk[]>([]);
  const [total, setTotal] = useState(totalHint);
  const [loading, setLoading] = useState(true);
  const [loadingMore, setLoadingMore] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [filter, setFilter] = useState("");
  const onTotalChangeRef = useRef(onTotalChange);
  onTotalChangeRef.current = onTotalChange;

  const loadPage = useCallback(
    async (offset: number, append: boolean) => {
      if (append) {
        setLoadingMore(true);
      } else {
        setLoading(true);
      }
      setError(null);
      try {
        const res = await listSpaceDocumentChunks(spaceId, docId, {
          offset,
          limit: PAGE_LIMIT,
          ...(includeDeleted ? { includeDeleted: true } : {}),
        });
        setTotal(res.total);
        onTotalChangeRef.current?.(res.total);
        setChunks((prev) => {
          if (!append) return res.chunks;
          const seen = new Set(prev.map((item) => item.id));
          const next = [...prev];
          for (const item of res.chunks) {
            if (!seen.has(item.id)) next.push(item);
          }
          return next;
        });
      } catch (err: unknown) {
        setError(err instanceof Error ? err.message : "Could not load document chunks.");
      } finally {
        setLoading(false);
        setLoadingMore(false);
      }
    },
    [spaceId, docId, includeDeleted],
  );

  useEffect(() => {
    setChunks([]);
    setTotal(totalHint);
    setFilter("");
    void loadPage(0, false);
  }, [loadPage, versionKey, totalHint]);

  const filteredChunks = useMemo(() => {
    const q = filter.trim().toLowerCase();
    if (!q) return chunks;
    return chunks.filter((c) => {
      if (`#${c.chunk_index}`.includes(q)) return true;
      if (c.page_number !== null && `page ${c.page_number}`.includes(q)) return true;
      if (c.heading_path.toLowerCase().includes(q)) return true;
      if (c.context_prefix?.toLowerCase().includes(q)) return true;
      return c.content.toLowerCase().includes(q);
    });
  }, [chunks, filter]);

  const hasMore = chunks.length < total;

  return (
    <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-3 py-4 sm:px-6 sm:py-6">
      <div className="mx-auto min-w-0 max-w-4xl space-y-4">
        {/* Filter Bar */}
        <div className="flex flex-wrap items-center justify-between gap-2.5">
          <div className="relative min-w-48 flex-1 sm:max-w-sm">
            <Icon
              icon={Search01Icon}
              className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground"
            />
            <Input
              type="search"
              aria-label="Filter loaded chunks"
              placeholder="Filter chunks by text, heading, or page…"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              className="h-8 pl-8 pr-7 text-sm"
            />
            {filter && (
              <button
                type="button"
                aria-label="Clear chunk filter"
                onClick={() => setFilter("")}
                className="absolute right-2 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
              >
                <Icon icon={Cancel01Icon} className="size-3.5" />
              </button>
            )}
          </div>
          <span className="text-sm tabular-nums text-muted-foreground">
            {filter.trim()
              ? `${filteredChunks.length} matching of ${chunks.length} loaded (${total} total)`
              : `Loaded ${chunks.length} of ${total} ${total === 1 ? "chunk" : "chunks"}`}
          </span>
        </div>

        {/* Body */}
        {loading ? (
          <div className="flex items-center justify-center gap-2 py-12 text-sm text-muted-foreground">
            <Icon icon={Loading02Icon} className="size-4 animate-spin" />
            Loading chunks…
          </div>
        ) : error ? (
          <div className="flex flex-col items-center justify-center gap-2 rounded-xl border border-destructive/40 bg-destructive/5 p-6 text-center">
            <Icon icon={AlertCircleIcon} className="size-5 text-destructive" />
            <p className="text-sm font-medium text-foreground">Unable to load chunks</p>
            <p className="text-sm text-muted-foreground">{error}</p>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="mt-1 text-sm"
              onClick={() => void loadPage(0, false)}
            >
              Retry
            </Button>
          </div>
        ) : chunks.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-2 rounded-xl border border-dashed border-border p-10 text-center">
            {isIndexing ? (
              <Icon icon={Loading02Icon} className="size-5 animate-spin text-amber-600 dark:text-amber-400" />
            ) : (
              <Icon icon={Layers01Icon} className="size-5 text-muted-foreground" />
            )}
            <p className="text-sm font-medium text-foreground">
              {isIndexing ? "Indexing document…" : "No indexed chunks yet"}
            </p>
            <p className="text-sm text-muted-foreground">Chunks appear here once indexing completes.</p>
          </div>
        ) : filteredChunks.length === 0 ? (
          <div className="rounded-xl border border-dashed border-border p-8 text-center text-sm text-muted-foreground">
            No loaded chunks match “{filter}”.
            {hasMore && " Load more chunks below to search the rest of the document."}
          </div>
        ) : (
          <div className="space-y-3">
            {filteredChunks.map((chunk) => (
              <ChunkCard
                key={chunk.id}
                chunk={chunk}
                isPdf={isPdf}
                isActive={
                  activeChunkIndex !== undefined && activeChunkIndex !== null && chunk.chunk_index === activeChunkIndex
                }
                onHighlightPdfChunk={onHighlightPdfChunk}
              />
            ))}
          </div>
        )}

        {/* Pagination */}
        {!loading && hasMore && (
          <div className="flex justify-center pt-2">
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={loadingMore}
              className="gap-1.5 text-sm"
              onClick={() => void loadPage(chunks.length, true)}
            >
              {loadingMore && <Icon icon={Loading02Icon} className="size-3.5 animate-spin" />}
              Load more chunks ({chunks.length} of {total})
            </Button>
          </div>
        )}
      </div>
    </div>
  );
}
