// Slide-over drawers for DocumentViewer:
//   1. VersionHistoryDrawer — timeline of immutable versions with preview & restore.
//   2. RagDetailsDrawer — Chunks Inspector, Extracted Text (for non-Markdown),
//      and Backlinks & Document Info with Re-index trigger.

import { useEffect, useState } from "react";
import {
  Copy01Icon,
  File01Icon,
  FileCodeIcon,
  HistoryIcon,
  InformationCircleIcon,
  Layers01Icon,
  Link01Icon,
  Loading02Icon,
  RefreshIcon,
  RotateCcwIcon,
  Tick02Icon,
  ViewIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Sheet, SheetContent, SheetDescription, SheetTitle } from "@guild/ui/components/sheet";
import type { DocumentDetail, SpaceChunk, SpaceDocumentVersion } from "../../lib/api/spaces";
import { count, formatBytes } from "../../lib/format";
import { relativeTime } from "../../lib/relative-time";
import { RIGHT_SHEET_TOP_INSET } from "../../lib/titlebar";
import { ChunksInspector } from "./ChunksInspector";
import { isIndexingStatus, statusLabel } from "./file-helpers";
import { ProgressiveMarkdown } from "./ProgressiveMarkdown";

// --- Version History Slide-Over Drawer ---

export interface VersionHistoryDrawerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  docTitle: string;
  currentVersionId: string | null;
  activeVersionId: string | null;
  versions: SpaceDocumentVersion[];
  canEdit: boolean;
  restoringId: string | null;
  onPreviewVersion: (ver: SpaceDocumentVersion, isCurrent: boolean) => void;
  onRestoreVersion: (ver: SpaceDocumentVersion) => void;
}

export function VersionHistoryDrawer({
  open,
  onOpenChange,
  docTitle,
  currentVersionId,
  activeVersionId,
  versions,
  canEdit,
  restoringId,
  onPreviewVersion,
  onRestoreVersion,
}: VersionHistoryDrawerProps) {
  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent
        side="right"
        className={`flex w-full flex-col gap-0 p-0 sm:w-[25rem] sm:max-w-md ${RIGHT_SHEET_TOP_INSET}`}
      >
        <div className="shrink-0 border-b border-border/70 px-5 py-4 pr-11">
          <SheetTitle className="flex items-center gap-2 text-base font-semibold">
            <Icon icon={HistoryIcon} className="size-4 text-muted-foreground" />
            Version history
          </SheetTitle>
          <SheetDescription className="mt-0.5 min-w-0 text-sm">
            <FadeText>{`${docTitle} · ${count(versions.length, "version")}`}</FadeText>
          </SheetDescription>
        </div>

        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-5 py-4">
          {versions.length === 0 ? (
            <p className="py-8 text-center text-sm text-muted-foreground">No saved versions yet.</p>
          ) : (
            <ol className="relative space-y-3 border-l border-border/80 pl-4">
              {versions.map((ver) => {
                const isCurrent = ver.id === currentVersionId;
                const isViewing = ver.id === activeVersionId;
                return (
                  <li key={ver.id} className="relative">
                    <span
                      aria-hidden="true"
                      className={`absolute -left-[21px] top-3 size-2.5 rounded-full border-2 border-card ${
                        isCurrent ? "bg-primary" : isViewing ? "bg-amber-500" : "bg-muted-foreground/40"
                      }`}
                    />
                    <div
                      className={`rounded-xl border p-3.5 transition-colors ${
                        isViewing
                          ? "border-primary/40 bg-primary/5"
                          : "border-border bg-background hover:border-foreground/20"
                      }`}
                    >
                      <div className="flex items-start justify-between gap-2">
                        <div className="min-w-0 space-y-1">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="font-mono text-sm font-semibold text-foreground">v{ver.version_num}</span>
                            {isCurrent && <span className="text-sm text-muted-foreground">· Latest</span>}
                            {isViewing && !isCurrent && (
                              <span className="text-sm font-medium text-amber-700 dark:text-amber-300">
                                · Previewing
                              </span>
                            )}
                          </div>
                          {ver.note && <p className="break-words text-sm font-medium text-foreground">{ver.note}</p>}
                          <p className="text-sm text-muted-foreground">
                            {relativeTime(ver.created_at)}
                            {ver.created_by_name ? ` · ${ver.created_by_name}` : ""} · {formatBytes(ver.size_bytes)}
                          </p>
                        </div>
                      </div>

                      <div className="mt-3 flex flex-wrap items-center gap-1.5">
                        <Button
                          type="button"
                          variant={isViewing ? "secondary" : "outline"}
                          size="sm"
                          className="h-7 gap-1 px-2.5 text-sm"
                          onClick={() => {
                            onPreviewVersion(ver, isCurrent);
                            onOpenChange(false);
                          }}
                        >
                          <Icon icon={ViewIcon} className="size-3" />
                          {isCurrent ? "View latest" : "Preview"}
                        </Button>
                        {!isCurrent && canEdit && (
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            disabled={restoringId === ver.id}
                            className="h-7 gap-1 px-2.5 text-sm"
                            onClick={() => onRestoreVersion(ver)}
                          >
                            {restoringId === ver.id ? (
                              <Icon icon={Loading02Icon} className="size-3 animate-spin" />
                            ) : (
                              <Icon icon={RotateCcwIcon} className="size-3" />
                            )}
                            Restore
                          </Button>
                        )}
                      </div>
                    </div>
                  </li>
                );
              })}
            </ol>
          )}
        </div>
      </SheetContent>
    </Sheet>
  );
}

// --- RAG & Details Slide-Over Drawer ---

export type RagDrawerTab = "chunks" | "extracted" | "info";

export interface RagDetailsDrawerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  initialTab?: RagDrawerTab;
  tab?: RagDrawerTab;
  onTabChange?: (tab: RagDrawerTab) => void;
  spaceId: string;
  detail: DocumentDetail;
  includeDeleted?: boolean;
  isMarkdown: boolean;
  isPdf: boolean;
  displayMarkdown: string;
  activeChunkIndex?: number | null;
  retrying: boolean;
  onRetryIndex: () => void;
  onHighlightPdfChunk?: (chunk: SpaceChunk) => void;
  onOpenBacklink: (docId: string) => void;
}

export function RagDetailsDrawer({
  open,
  onOpenChange,
  initialTab = "chunks",
  tab: controlledTab,
  onTabChange,
  spaceId,
  detail,
  includeDeleted = false,
  isMarkdown,
  isPdf,
  displayMarkdown,
  activeChunkIndex,
  retrying,
  onRetryIndex,
  onHighlightPdfChunk,
  onOpenBacklink,
}: RagDetailsDrawerProps) {
  const [uncontrolledTab, setUncontrolledTab] = useState<RagDrawerTab>(initialTab);
  const rawTab = controlledTab ?? uncontrolledTab;
  const tab: RagDrawerTab = rawTab === "extracted" && isMarkdown ? "chunks" : rawTab;
  const selectTab = (next: RagDrawerTab) => {
    const normalized: RagDrawerTab = next === "extracted" && isMarkdown ? "chunks" : next;
    setUncontrolledTab(normalized);
    onTabChange?.(normalized);
  };
  const [copiedSha, setCopiedSha] = useState(false);
  const [liveChunkTotal, setLiveChunkTotal] = useState<number | null>(null);

  useEffect(() => {
    if (open && controlledTab === undefined) {
      setUncontrolledTab(initialTab === "extracted" && isMarkdown ? "chunks" : initialTab);
    }
  }, [open, initialTab, isMarkdown, controlledTab]);

  const doc = detail.document;
  const includeDeletedRead = Boolean(includeDeleted || doc.deleted_at);
  const backlinks = detail.backlinks ?? [];
  const chunksVersionKey = `${doc.current_version_num}-${doc.chunk_count}-${doc.status}-${doc.updated_at}`;
  const displayedChunkCount = liveChunkTotal ?? (isIndexingStatus(doc.status) ? 0 : doc.chunk_count);

  useEffect(() => {
    setLiveChunkTotal(null);
  }, [doc.id, chunksVersionKey]);

  const copySha = () => {
    if (!doc.sha256) return;
    void navigator.clipboard.writeText(doc.sha256).then(() => {
      setCopiedSha(true);
      setTimeout(() => setCopiedSha(false), 1600);
    });
  };

  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent
        side="right"
        className={`flex w-full flex-col gap-0 p-0 sm:w-[32rem] sm:max-w-xl ${RIGHT_SHEET_TOP_INSET}`}
      >
        {/* Header */}
        <div className="shrink-0 space-y-3 border-b border-border/70 px-5 pb-3 pt-4 pr-11">
          <div className="min-w-0">
            <SheetTitle className="min-w-0 text-base font-semibold">
              <FadeText>RAG &amp; Details</FadeText>
            </SheetTitle>
            <SheetDescription className="mt-0.5 min-w-0 text-sm">
              <FadeText>
                {doc.title} · {statusLabel(doc.status)}
                {displayedChunkCount > 0 ? ` · ${count(displayedChunkCount, "chunk")}` : ""}
              </FadeText>
            </SheetDescription>
          </div>

          {/* Drawer Tabs */}
          <div className="inline-flex max-w-full items-center gap-1 rounded-lg border border-border bg-muted/30 p-0.5">
            <button
              type="button"
              onClick={() => selectTab("chunks")}
              className={`inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-sm font-medium transition-colors ${
                tab === "chunks"
                  ? "bg-background text-foreground shadow-2xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <Icon icon={Layers01Icon} className="size-3.5" />
              Chunks ({displayedChunkCount})
            </button>
            {!isMarkdown && (
              <button
                type="button"
                onClick={() => selectTab("extracted")}
                className={`inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-sm font-medium transition-colors ${
                  tab === "extracted"
                    ? "bg-background text-foreground shadow-2xs"
                    : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <Icon icon={FileCodeIcon} className="size-3.5" />
                Extracted text
              </button>
            )}
            <button
              type="button"
              onClick={() => selectTab("info")}
              className={`inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-sm font-medium transition-colors ${
                tab === "info"
                  ? "bg-background text-foreground shadow-2xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <Icon icon={InformationCircleIcon} className="size-3.5" />
              Backlinks &amp; Info
              {backlinks.length > 0 && (
                <span className="rounded-full bg-muted px-1.5 py-0.2 text-sm tabular-nums text-foreground">
                  {backlinks.length}
                </span>
              )}
            </button>
          </div>
        </div>

        {/* Drawer Body */}
        {tab === "chunks" ? (
          <ChunksInspector
            spaceId={spaceId}
            docId={doc.id}
            includeDeleted={includeDeletedRead}
            versionKey={chunksVersionKey}
            totalHint={isIndexingStatus(doc.status) ? 0 : doc.chunk_count}
            isIndexing={isIndexingStatus(doc.status)}
            onTotalChange={setLiveChunkTotal}
            isPdf={isPdf}
            activeChunkIndex={activeChunkIndex}
            onHighlightPdfChunk={
              onHighlightPdfChunk
                ? (target) => {
                    onHighlightPdfChunk(target);
                    onOpenChange(false);
                  }
                : undefined
            }
          />
        ) : tab === "extracted" && !isMarkdown ? (
          <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-5 py-5">
            {displayMarkdown.trim() ? (
              <ProgressiveMarkdown content={displayMarkdown} includeDeleted={includeDeletedRead} />
            ) : (
              <div className="rounded-xl border border-dashed border-border p-8 text-center text-sm text-muted-foreground">
                {isIndexingStatus(doc.status)
                  ? "Text extraction is in progress…"
                  : "No extracted text is available for this file."}
              </div>
            )}
          </div>
        ) : (
          <div data-scrollable className="min-h-0 flex-1 space-y-6 overflow-y-auto px-5 py-5">
            {/* Backlinks */}
            <section className="space-y-2.5">
              <div className="flex items-center justify-between gap-2">
                <h3 className="flex items-center gap-1.5 text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                  <Icon icon={Link01Icon} className="size-3.5" />
                  Backlinks ({backlinks.length})
                </h3>
              </div>
              {backlinks.length === 0 ? (
                <p className="rounded-xl border border-dashed border-border px-4 py-5 text-center text-sm text-muted-foreground">
                  No other pages link here yet. Type <code className="rounded bg-muted px-1 py-0.5 font-mono">[[</code>{" "}
                  in any Markdown page to link to this document.
                </p>
              ) : (
                <div className="divide-y divide-border overflow-hidden rounded-xl border border-border bg-background">
                  {backlinks.map((bl) => (
                    <button
                      key={bl.id}
                      type="button"
                      onClick={() => {
                        onOpenBacklink(bl.id);
                        onOpenChange(false);
                      }}
                      className="flex w-full items-center justify-between gap-3 px-3.5 py-2.5 text-left transition-colors hover:bg-accent/50"
                    >
                      <span className="flex min-w-0 items-center gap-2">
                        <Icon icon={File01Icon} className="size-3.5 shrink-0 text-muted-foreground" />
                        <FadeText className="flex-1 text-sm font-medium text-foreground">
                          {bl.title || bl.filename}
                        </FadeText>
                      </span>
                      <span className="shrink-0 text-sm text-muted-foreground">{relativeTime(bl.updated_at)}</span>
                    </button>
                  ))}
                </div>
              )}
            </section>

            {/* Indexing & File Metadata */}
            <section className="space-y-2.5">
              <div className="flex items-center justify-between gap-2">
                <h3 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">Document info</h3>
                {detail.can_edit && !doc.deleted_at && (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={retrying || isIndexingStatus(doc.status)}
                    onClick={onRetryIndex}
                    className="h-7 gap-1.5 px-2.5 text-sm"
                  >
                    {retrying || isIndexingStatus(doc.status) ? (
                      <Icon icon={Loading02Icon} className="size-3 animate-spin" />
                    ) : (
                      <Icon icon={RefreshIcon} className="size-3" />
                    )}
                    Re-index
                  </Button>
                )}
              </div>

              {doc.status === "failed" && doc.status_message && (
                <div className="rounded-lg border border-destructive/40 bg-destructive/10 px-3.5 py-2.5 text-sm text-destructive">
                  {doc.status_message}
                </div>
              )}

              <dl className="divide-y divide-border/70 overflow-hidden rounded-xl border border-border bg-background text-sm">
                <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                  <dt className="text-muted-foreground">Filename</dt>
                  <FadeText as="dd" className="font-mono text-foreground">
                    {doc.filename}
                  </FadeText>
                </div>
                <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                  <dt className="text-muted-foreground">Size</dt>
                  <dd className="tabular-nums text-foreground">{formatBytes(doc.size_bytes)}</dd>
                </div>
                <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                  <dt className="text-muted-foreground">Current version</dt>
                  <dd className="tabular-nums text-foreground">
                    v{doc.current_version_num} ({count(detail.versions.length, "saved version")})
                  </dd>
                </div>
                {doc.page_count > 0 && (
                  <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                    <dt className="text-muted-foreground">Pages / Sheets</dt>
                    <dd className="tabular-nums text-foreground">{doc.page_count}</dd>
                  </div>
                )}
                <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                  <dt className="text-muted-foreground">Chunks</dt>
                  <dd className="tabular-nums text-foreground">{doc.chunk_count}</dd>
                </div>
                <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                  <dt className="text-muted-foreground">Embedding</dt>
                  <FadeText as="dd" className="font-mono text-foreground">
                    {doc.embedding_model
                      ? doc.embedding_dims > 0
                        ? `${doc.embedding_model} (${doc.embedding_dims}d)`
                        : doc.embedding_model
                      : "Keyword FTS only"}
                  </FadeText>
                </div>
                {doc.sha256 && (
                  <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                    <dt className="text-muted-foreground">SHA-256</dt>
                    <dd className="flex min-w-0 items-center gap-1.5">
                      <FadeText className="font-mono text-sm text-foreground">{doc.sha256.slice(0, 16)}</FadeText>
                      <button
                        type="button"
                        onClick={copySha}
                        aria-label="Copy SHA-256"
                        title="Copy full SHA-256"
                        className="rounded p-1 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                      >
                        {copiedSha ? (
                          <Icon icon={Tick02Icon} className="size-3 text-emerald-600" />
                        ) : (
                          <Icon icon={Copy01Icon} className="size-3" />
                        )}
                      </button>
                    </dd>
                  </div>
                )}
                <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                  <dt className="text-muted-foreground">Created</dt>
                  <FadeText as="dd" className="text-foreground">
                    {new Intl.DateTimeFormat(undefined, {
                      month: "short",
                      day: "numeric",
                      year: "numeric",
                    }).format(new Date(doc.created_at))}
                    {doc.created_by_name ? ` · ${doc.created_by_name}` : ""}
                  </FadeText>
                </div>
                <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                  <dt className="text-muted-foreground">Last edited</dt>
                  <FadeText as="dd" className="text-foreground">
                    {new Intl.DateTimeFormat(undefined, {
                      month: "short",
                      day: "numeric",
                      year: "numeric",
                    }).format(new Date(doc.updated_at))}
                    {doc.updated_by_name ? ` · ${doc.updated_by_name}` : ""}
                  </FadeText>
                </div>
              </dl>
            </section>
          </div>
        )}
      </SheetContent>
    </Sheet>
  );
}
