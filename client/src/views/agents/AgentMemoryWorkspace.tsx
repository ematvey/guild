// First-class per-agent Memory document workspace:
// - Left pane: MEMORY.md pinned at top, topic notes below with relative time & size,
//   instant filename filter, and compact Dreaming status + trigger.
// - Right pane: filename header, dirty indicator, Preview / Edit / Split mode toggle,
//   Cmd/Ctrl+S keyboard save, Save button, and styled AlertDialog delete confirmation.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Cancel01Icon,
  Delete02Icon,
  File01Icon,
  PencilEdit01Icon,
  PinIcon,
  Search01Icon,
  SparklesIcon,
  ViewIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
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
import { MemoryReview } from "./MemoryReview";
import { modKey } from "../../components/hotkey-hint";
import { relativeTime } from "../../lib/relative-time";
import { MessageMarkdown } from "../markdown";
import type { AgentDreamRun, AgentMemoryFile } from "../org/runtime/runtime-api";

export type MemoryViewMode = "preview" | "edit" | "split";
type ViewMode = MemoryViewMode;

function formatBytes(text: string): string {
  const bytes = new TextEncoder().encode(text).length;
  if (bytes < 1024) return `${bytes} B`;
  const kb = bytes / 1024;
  return kb < 10 ? `${kb.toFixed(1)} KB` : `${Math.round(kb)} KB`;
}

function isPinnedMemoryFile(path: string): boolean {
  return path.trim().toUpperCase() === "MEMORY.MD";
}

export function AgentMemoryWorkspace({
  files,
  dreamRuns,
  lastDreamAt,
  loading,
  dreaming,
  isAdmin,
  selectedPath: controlledSelectedPath,
  viewMode: controlledViewMode,
  onSelectPath,
  onChangeViewMode,
  onSaveFile,
  onDeleteFile,
  onDreamNow,
}: {
  files: AgentMemoryFile[];
  dreamRuns: AgentDreamRun[];
  lastDreamAt: string | null;
  loading: boolean;
  dreaming: boolean;
  isAdmin: boolean;
  selectedPath?: string | null;
  viewMode?: MemoryViewMode;
  onSelectPath?: (path: string | null) => void;
  onChangeViewMode?: (mode: MemoryViewMode) => void;
  onSaveFile: (path: string, content: string, title?: string, original?: AgentMemoryFile) => Promise<void>;
  onDeleteFile: (path: string) => Promise<void>;
  onDreamNow: () => Promise<void>;
}) {
  const [filter, setFilter] = useState("");
  const [localSelectedPath, setLocalSelectedPath] = useState<string | null>(null);
  const [draftContent, setDraftContent] = useState("");
  const [localMode, setLocalMode] = useState<ViewMode>("preview");
  const [savingFile, setSavingFile] = useState(false);

  const selectedPath = controlledSelectedPath !== undefined ? controlledSelectedPath : localSelectedPath;
  const setSelectedPath = useCallback(
    (next: string | null) => {
      if (onSelectPath) {
        onSelectPath(next);
      } else {
        setLocalSelectedPath(next);
      }
    },
    [onSelectPath],
  );
  const mode: ViewMode = controlledViewMode ?? localMode;
  const setMode = useCallback(
    (next: ViewMode) => {
      if (onChangeViewMode) {
        onChangeViewMode(next);
      } else {
        setLocalMode(next);
      }
    },
    [onChangeViewMode],
  );

  // Retain unsaved drafts per file ID when switching between memory notes so
  // navigating away and back never silently discards edits.
  const dirtyDraftsByIdRef = useRef<Map<string, string>>(new Map());

  const [deleteTarget, setDeleteTarget] = useState<AgentMemoryFile | null>(null);
  const [deletingFile, setDeletingFile] = useState(false);

  const workspaceRef = useRef<HTMLDivElement>(null);
  const editorRef = useRef<HTMLTextAreaElement>(null);

  // Pin MEMORY.md at top, then topic notes sorted by most recently updated.
  const sortedFiles = useMemo(() => {
    const copy = [...files];
    copy.sort((a, b) => {
      const aPinned = isPinnedMemoryFile(a.path);
      const bPinned = isPinnedMemoryFile(b.path);
      if (aPinned && !bPinned) return -1;
      if (!aPinned && bPinned) return 1;
      const aTs = Date.parse(a.updated_at || "") || 0;
      const bTs = Date.parse(b.updated_at || "") || 0;
      if (aTs !== bTs) return bTs - aTs;
      return a.path.localeCompare(b.path);
    });
    return copy;
  }, [files]);

  const filteredFiles = useMemo(() => {
    const q = filter.trim().toLowerCase();
    if (!q) return sortedFiles;
    return sortedFiles.filter(
      (f) => f.path.toLowerCase().includes(q) || (f.title && f.title.toLowerCase().includes(q)),
    );
  }, [sortedFiles, filter]);

  const activeFile = useMemo(() => {
    if (sortedFiles.length === 0) return null;
    if (selectedPath) {
      const found = files.find((f) => f.path === selectedPath);
      if (found) return found;
    }
    return sortedFiles[0] ?? null;
  }, [files, sortedFiles, selectedPath]);

  // Sync draft when switching files or receiving fresh server content while clean.
  // Never overwrite an unsaved local draft when live workspace_sync updates arrive.
  const draftContentRef = useRef(draftContent);
  draftContentRef.current = draftContent;
  const lastLoadedRef = useRef<{ id: string; path: string; content: string } | null>(null);
  useEffect(() => {
    if (!activeFile) {
      lastLoadedRef.current = null;
      setDraftContent("");
      return;
    }
    const prev = lastLoadedRef.current;
    if (!prev || prev.id !== activeFile.id || prev.path !== activeFile.path) {
      if (prev && draftContentRef.current !== prev.content) {
        dirtyDraftsByIdRef.current.set(prev.id, draftContentRef.current);
      }
      const restored = dirtyDraftsByIdRef.current.get(activeFile.id);
      setDraftContent(restored !== undefined ? restored : activeFile.content);
      lastLoadedRef.current = { id: activeFile.id, path: activeFile.path, content: activeFile.content };
      return;
    }
    if (prev.content !== activeFile.content) {
      if (draftContentRef.current === prev.content) {
        dirtyDraftsByIdRef.current.delete(activeFile.id);
        setDraftContent(activeFile.content);
      }
      lastLoadedRef.current = { id: activeFile.id, path: activeFile.path, content: activeFile.content };
    }
  }, [activeFile?.id, activeFile?.path, activeFile?.content]);

  const isDirty = Boolean(activeFile && draftContent !== activeFile.content);

  const editingVersion = useRef<AgentMemoryFile | null>(null);
  if (!isDirty || editingVersion.current?.id !== activeFile?.id) editingVersion.current = activeFile;
  const stale = isDirty && editingVersion.current?.updated_at !== activeFile?.updated_at;
  const handleSave = useCallback(async () => {
    if (!isAdmin || !activeFile || !isDirty || savingFile || stale) return;
    const savedId = activeFile.id;
    const submittedContent = draftContent;
    setSavingFile(true);
    try {
      await onSaveFile(activeFile.path, submittedContent, activeFile.title, editingVersion.current ?? activeFile);
      if (dirtyDraftsByIdRef.current.get(savedId) === submittedContent) {
        dirtyDraftsByIdRef.current.delete(savedId);
      }
    } finally {
      setSavingFile(false);
    }
  }, [isAdmin, activeFile, isDirty, savingFile, onSaveFile, draftContent, stale]);

  // Cmd+S / Ctrl+S inside the memory workspace saves the active memory file.
  const handleWorkspaceKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    if ((e.metaKey || e.ctrlKey) && e.code === "KeyS") {
      if (isAdmin && activeFile) {
        e.preventDefault();
        e.stopPropagation();
        e.nativeEvent.stopPropagation();
        e.nativeEvent.stopImmediatePropagation();
        if (isDirty) void handleSave();
      }
    }
  };

  const handleConfirmDelete = async () => {
    if (!deleteTarget || deletingFile) return;
    setDeletingFile(true);
    try {
      const path = deleteTarget.path;
      const deletedId = deleteTarget.id;
      await onDeleteFile(path);
      dirtyDraftsByIdRef.current.delete(deletedId);
      if (selectedPath === path) {
        setSelectedPath(null);
      }
      setDeleteTarget(null);
    } finally {
      setDeletingFile(false);
    }
  };

  const latestDreamRun = dreamRuns[0] ?? null;
  const effectiveMode: ViewMode = isAdmin ? mode : "preview";

  return (
    <section
      ref={workspaceRef}
      onKeyDown={handleWorkspaceKeyDown}
      aria-label="Agent memory workspace"
      className="space-y-2.5"
    >
      <div className="flex items-center justify-between gap-2">
        <span className="inline-flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
          <Icon icon={SparklesIcon} className="size-3.5" aria-hidden="true" />
          Memory
        </span>
        <span className="text-xs text-muted-foreground/65">
          {files.length === 0 ? "Empty" : `${files.length} ${files.length === 1 ? "note" : "notes"}`}
        </span>
      </div>

      {isAdmin && (
        <p className="text-xs text-muted-foreground">
          {stale
            ? "This note changed while you were editing. Copy your draft, then revert to review the new version."
            : "Saved notes apply to this agent across tasks. Anyone with access to the agent can read them."}
        </p>
      )}
      <div className="flex min-h-[480px] flex-col overflow-hidden rounded-lg border border-border/50 bg-background md:h-[580px] md:flex-row">
        {/* Left pane: File tree, filter, Dreaming status */}
        <div className="flex w-full shrink-0 flex-col border-b border-border/50 md:w-60 md:border-b-0 md:border-r">
          {/* Filter */}
          <div className="flex h-10 shrink-0 items-center gap-1.5 border-b border-border/40 px-2.5">
            <Icon icon={Search01Icon} className="size-3.5 shrink-0 text-muted-foreground/65" aria-hidden="true" />
            <input
              type="text"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              placeholder="Filter notes…"
              aria-label="Filter memory notes"
              className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground placeholder:text-muted-foreground/55 shadow-none outline-none"
            />
            {filter && (
              <button
                type="button"
                aria-label="Clear filter"
                onClick={() => setFilter("")}
                className="inline-flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:text-foreground"
              >
                <Icon icon={Cancel01Icon} className="size-3" aria-hidden="true" />
              </button>
            )}
          </div>

          {/* File list */}
          <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none p-1.5">
            {loading && files.length === 0 ? (
              <div className="flex items-center gap-2 px-2 py-3 text-xs text-muted-foreground">
                <Spinner className="size-3.5" />
                Loading notes…
              </div>
            ) : filteredFiles.length === 0 ? (
              <div className="px-2 py-4 text-xs text-muted-foreground/75">
                {files.length === 0 ? (
                  <p>No memory notes yet. The agent and Dreaming will populate memory automatically.</p>
                ) : (
                  <p>No notes match "{filter}".</p>
                )}
              </div>
            ) : (
              <div className="space-y-0.5">
                {filteredFiles.map((file) => {
                  const isSelected = activeFile?.path === file.path;
                  const pinned = isPinnedMemoryFile(file.path);
                  const fileDirty = isSelected && isDirty;
                  return (
                    <button
                      key={file.id}
                      type="button"
                      onClick={() => {
                        if (file.path === activeFile?.path) return;
                        setSelectedPath(file.path);
                      }}
                      className={`group flex w-full flex-col gap-0.5 rounded-md px-2 py-1.5 text-left transition-colors ${
                        isSelected
                          ? "bg-accent/70 text-foreground"
                          : "text-foreground/80 hover:bg-accent/35 hover:text-foreground"
                      }`}
                    >
                      <div className="flex min-w-0 items-center gap-1.5">
                        <Icon
                          icon={pinned ? PinIcon : File01Icon}
                          className={`size-3.5 shrink-0 ${
                            pinned ? "text-amber-500 dark:text-amber-400" : "text-muted-foreground"
                          }`}
                          aria-hidden="true"
                        />
                        <FadeText
                          className={`min-w-0 flex-1 font-mono text-xs ${isSelected || pinned ? "font-medium" : ""}`}
                        >
                          {file.path}
                        </FadeText>
                        {fileDirty && (
                          <span title="Unsaved changes" className="size-1.5 shrink-0 rounded-full bg-amber-500" />
                        )}
                      </div>
                      <div className="flex items-center gap-1 pl-5 text-2xs text-muted-foreground/70">
                        <span>{relativeTime(file.updated_at)}</span>
                        <span aria-hidden="true">·</span>
                        <span className="tabular-nums">{formatBytes(file.content)}</span>
                      </div>
                    </button>
                  );
                })}
              </div>
            )}
          </div>

          {/* Compact Dreaming status + trigger footer */}
          <div className="shrink-0 border-t border-border/40 px-2.5 py-2">
            <div className="flex items-center justify-between gap-2">
              <div className="min-w-0 flex-1">
                <FadeText className="text-2xs text-muted-foreground">
                  {lastDreamAt ? `Dreamed ${relativeTime(lastDreamAt)}` : "Not dreamed yet"}
                </FadeText>
                {latestDreamRun && (
                  <FadeText
                    className={`text-3xs ${
                      latestDreamRun.status === "failed" ? "text-destructive/80" : "text-muted-foreground/65"
                    }`}
                  >
                    {latestDreamRun.status === "failed"
                      ? latestDreamRun.error || "Last run failed"
                      : latestDreamRun.summary || latestDreamRun.status}
                  </FadeText>
                )}
              </div>
              {isAdmin && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={dreaming}
                  onClick={() => void onDreamNow()}
                  className="h-6 shrink-0 gap-1 px-2 text-2xs text-muted-foreground hover:text-foreground"
                >
                  {dreaming ? (
                    <Spinner className="size-3" />
                  ) : (
                    <Icon icon={SparklesIcon} className="size-3" aria-hidden="true" />
                  )}
                  {dreaming ? "Dreaming" : "Dream now"}
                </Button>
              )}
            </div>
          </div>
        </div>

        {/* Right pane: Document viewer & editor */}
        <div className="flex min-h-0 min-w-0 flex-1 flex-col">
          {activeFile ? (
            <>
              {/* Document header */}
              <div className="flex h-10 shrink-0 items-center justify-between gap-2 border-b border-border/40 px-3.5">
                <div className="flex min-w-0 items-center gap-2">
                  <FadeText className="font-mono text-xs font-medium text-foreground">{activeFile.path}</FadeText>
                  {isDirty && (
                    <span className="inline-flex shrink-0 items-center gap-1 text-2xs text-amber-600 dark:text-amber-400">
                      <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
                      Unsaved
                    </span>
                  )}
                  {!isDirty && (
                    <span className="hidden shrink-0 text-2xs text-muted-foreground/65 sm:inline">
                      {activeFile.updated_by} · {relativeTime(activeFile.updated_at)}
                    </span>
                  )}
                </div>

                <div className="flex shrink-0 items-center gap-1">
                  {isAdmin && (
                    <div
                      role="tablist"
                      aria-label="Memory editor mode"
                      className="flex items-center rounded-md bg-muted/40 p-0.5"
                    >
                      {(
                        [
                          { id: "preview", label: "Preview", icon: ViewIcon },
                          { id: "edit", label: "Edit", icon: PencilEdit01Icon },
                          { id: "split", label: "Split", icon: null },
                        ] as const
                      ).map((tab) => {
                        const active = effectiveMode === tab.id;
                        return (
                          <button
                            key={tab.id}
                            type="button"
                            role="tab"
                            aria-selected={active}
                            onClick={() => setMode(tab.id)}
                            className={`inline-flex h-6 items-center gap-1 rounded px-2 text-2xs font-medium transition-colors ${
                              active
                                ? "bg-background text-foreground shadow-xs"
                                : "text-muted-foreground hover:text-foreground"
                            }`}
                          >
                            {tab.icon && <Icon icon={tab.icon} className="size-3" aria-hidden="true" />}
                            <span>{tab.label}</span>
                          </button>
                        );
                      })}
                    </div>
                  )}

                  {isAdmin && !isDirty && (
                    <MemoryReview
                      key={activeFile.id + activeFile.updated_at}
                      file={activeFile}
                      onRestore={(content) => {
                        setDraftContent(content);
                        setMode("edit");
                      }}
                    />
                  )}
                  {isAdmin && (isDirty || savingFile) && (
                    <>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={savingFile || !isDirty}
                        onClick={() => {
                          if (activeFile) setDraftContent(activeFile.content);
                        }}
                        className="h-6 px-2 text-xs text-muted-foreground hover:text-foreground"
                      >
                        Revert
                      </Button>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={savingFile || !isDirty || stale}
                        title={`Save (${modKey()}+S)`}
                        onClick={() => void handleSave()}
                        className="h-6 px-2 text-xs text-foreground"
                      >
                        {savingFile ? <Spinner className="size-3" /> : "Save"}
                      </Button>
                    </>
                  )}

                  {isAdmin && (
                    <button
                      type="button"
                      aria-label={`Delete ${activeFile.path}`}
                      title={`Delete ${activeFile.path}`}
                      onClick={() => setDeleteTarget(activeFile)}
                      className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent/50 hover:text-destructive"
                    >
                      <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                    </button>
                  )}
                </div>
              </div>

              {/* Document canvas */}
              <div className="min-h-0 flex-1 overflow-hidden">
                {effectiveMode === "preview" ? (
                  <div data-scrollable className="h-full overflow-y-auto overscroll-none px-5 py-4">
                    {draftContent.trim() ? (
                      <MessageMarkdown>{draftContent}</MessageMarkdown>
                    ) : (
                      <p className="text-xs text-muted-foreground/70">Empty note.</p>
                    )}
                  </div>
                ) : effectiveMode === "edit" ? (
                  <textarea
                    ref={editorRef}
                    data-scrollable
                    value={draftContent}
                    onChange={(e) => setDraftContent(e.target.value)}
                    placeholder="Write durable memory notes in Markdown…"
                    aria-label={`Edit ${activeFile.path}`}
                    className="h-full min-h-[340px] w-full resize-none border-0 bg-transparent px-5 py-4 font-mono text-xs leading-relaxed text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none overscroll-none"
                  />
                ) : (
                  <div className="grid h-full min-h-[340px] grid-cols-1 divide-y divide-border/40 lg:grid-cols-2 lg:divide-x lg:divide-y-0">
                    <textarea
                      ref={editorRef}
                      data-scrollable
                      value={draftContent}
                      onChange={(e) => setDraftContent(e.target.value)}
                      placeholder="Write durable memory notes in Markdown…"
                      aria-label={`Edit ${activeFile.path}`}
                      className="h-full min-h-[200px] w-full resize-none border-0 bg-transparent px-4 py-3.5 font-mono text-xs leading-relaxed text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none overscroll-none"
                    />
                    <div data-scrollable className="h-full min-h-[200px] overflow-y-auto overscroll-none px-4 py-3.5">
                      {draftContent.trim() ? (
                        <MessageMarkdown>{draftContent}</MessageMarkdown>
                      ) : (
                        <p className="text-xs text-muted-foreground/70">Nothing to preview.</p>
                      )}
                    </div>
                  </div>
                )}
              </div>
            </>
          ) : (
            <div className="flex flex-1 flex-col items-center justify-center px-6 py-12 text-center">
              <Icon icon={File01Icon} className="size-6 text-muted-foreground/40" aria-hidden="true" />
              <p className="mt-2.5 text-xs font-medium text-foreground/80">
                {files.length === 0 ? "No memory notes yet" : "Select a memory note"}
              </p>
              <p className="mt-1 max-w-xs text-2xs text-muted-foreground">
                {files.length === 0
                  ? "No memory notes yet. The agent and Dreaming will populate memory automatically."
                  : "Select a note on the left to view or edit it."}
              </p>
            </div>
          )}
        </div>
      </div>

      {/* Styled delete confirmation */}
      <AlertDialog
        open={deleteTarget !== null}
        onOpenChange={(open) => {
          if (!open && !deletingFile) setDeleteTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete memory note?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently removes <span className="font-mono">{deleteTarget?.path}</span> from this agent's memory.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingFile}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deletingFile}
              onClick={(e) => {
                e.preventDefault();
                void handleConfirmDelete();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deletingFile ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </section>
  );
}
