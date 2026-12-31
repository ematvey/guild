// Dedicated Full-Page Board Configuration Settings.
// Follows the AgentsWorkspacePage pattern: shared TOP_ROW header with explicit
// Save / Revert controls, left column rail, borderless document editor for the
// selected column, shared ColumnWorkflowRulesEditor, and board-wide automation
// summary.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Add01Icon,
  Delete02Icon,
  Robot01Icon,
  Tick02Icon,
  UserGroupIcon,
} from "@hugeicons/core-free-icons";
import type { WorkProfile } from "@guild/wire/rest";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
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
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import {
  deleteBoard,
  deleteBoardStatusByBoard,
  listBoardStatusesByBoard,
  updateBoard,
  upsertBoardStatusByBoard,
  type Board,
} from "../../lib/api/boards";
import {
  deleteBoardStatus,
  getChannelBoardKey,
  updateChannelBoardKey,
  upsertBoardStatus,
  type BoardStatus,
  type UpsertBoardStatusRequest,
} from "../../lib/api/channel-tasks";
import { listSwarms } from "../../lib/api/swarms";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { setSyncedSwarms, useSyncedSwarms } from "../../lib/workspace-sync-store";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import { CHANNEL_TASK_COLUMNS, TaskStatusIcon } from "./ChannelBoardView";
import {
  AutoGrowTextarea,
  ColumnColorPicker,
  ColumnWorkflowRulesEditor,
  executionModeLabel,
  initialRulesFromBoardStatus,
  syncListenerProfileIds,
  triggerLabel,
  type BoardStatusWithWorkflow,
  type ColumnWorkflowRule,
  type UpsertBoardStatusWithWorkflow,
} from "./ColumnWorkflowDialog";

const DEFAULT_PROTECTED_SLUGS = new Set(["queued", "done"]);

function slugifyColumn(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "")
    .slice(0, 48);
}

interface ColumnEditorDraft {
  label: string;
  slug: string;
  color: string;
  description: string;
  rules: ColumnWorkflowRule[];
}

function emptyColumnDraft(): ColumnEditorDraft {
  return {
    label: "",
    slug: "",
    color: "blue",
    description: "",
    rules: [],
  };
}

function draftFromBoardStatus(col: BoardStatusWithWorkflow): ColumnEditorDraft {
  return {
    label: col.label || col.slug,
    slug: col.slug,
    color: col.color || "muted",
    description: col.description ?? "",
    rules: initialRulesFromBoardStatus(col),
  };
}

interface BoardDetailsDraft {
  name: string;
  board_key: string;
  description: string;
  member_profile_ids: string[];
  member_swarm_ids: string[];
}

function boardDetailsDraftFromBoard(board?: Board | null, fallbackKey = ""): BoardDetailsDraft {
  return {
    name: board?.name ?? "",
    board_key: (board?.board_key ?? fallbackKey).trim().toUpperCase(),
    description: board?.description ?? "",
    member_profile_ids: Array.isArray(board?.member_profile_ids) ? [...board.member_profile_ids] : [],
    member_swarm_ids: Array.isArray(board?.member_swarm_ids) ? [...board.member_swarm_ids] : [],
  };
}

export function BoardSettingsPage({
  boardId,
  board,
  channelId,
  channelName,
  initialBoardKey,
  boardStatuses,
  initialColumnSlug = null,
  selectedColumnSlug,
  onSelectColumnSlug,
  profiles,
  onBack,
  onStatusesChanged,
  onBoardUpdated,
  onBoardDeleted,
}: {
  boardId?: string;
  board?: Board;
  channelId?: string;
  channelName?: string;
  initialBoardKey?: string;
  boardStatuses: BoardStatusWithWorkflow[];
  initialColumnSlug?: string | null;
  selectedColumnSlug?: string | null;
  onSelectColumnSlug?: (slug: string | null) => void;
  profiles: WorkProfile[];
  onBack: () => void;
  onStatusesChanged: (updated: BoardStatus[]) => void;
  onBoardUpdated?: (updated: Board) => void;
  onBoardDeleted?: (deletedId: string) => void;
}) {
  const columns: BoardStatusWithWorkflow[] = useMemo(() => {
    if (boardStatuses.length > 0) return boardStatuses;
    return CHANNEL_TASK_COLUMNS.map((c, idx) => ({
      slug: c.status,
      label: c.label,
      color: "muted",
      position: (idx + 1) * 1000,
      listener_profile_ids: [],
      listeners: [],
      description: "",
      workflow_rules: [],
    }));
  }, [boardStatuses]);

  const [localSelectedSlug, setLocalSelectedSlug] = useState<string | null>(() => {
    const startSlug = selectedColumnSlug ?? initialColumnSlug;
    if (startSlug && columns.some((c) => c.slug === startSlug)) {
      return startSlug;
    }
    return columns[0]?.slug ?? null;
  });
  const selectedSlug =
    selectedColumnSlug !== undefined
      ? selectedColumnSlug && columns.some((c) => c.slug === selectedColumnSlug)
        ? selectedColumnSlug
        : (columns[0]?.slug ?? null)
      : localSelectedSlug;
  const setSelectedSlug = useCallback(
    (slug: string | null) => {
      setLocalSelectedSlug(slug);
      onSelectColumnSlug?.(slug);
    },
    [onSelectColumnSlug],
  );
  const [isCreating, setIsCreating] = useState(false);
  const [slugTouched, setSlugTouched] = useState(false);

  const selectedColumn = useMemo(
    () => (isCreating ? null : columns.find((c) => c.slug === selectedSlug) ?? columns[0] ?? null),
    [columns, isCreating, selectedSlug],
  );

  const [draft, setDraft] = useState<ColumnEditorDraft>(() =>
    selectedColumn ? draftFromBoardStatus(selectedColumn) : emptyColumnDraft(),
  );
  const [savedDraft, setSavedDraft] = useState<ColumnEditorDraft>(draft);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const [deleteBoardDialogOpen, setDeleteBoardDialogOpen] = useState(false);
  const [deletingBoard, setDeletingBoard] = useState(false);

  // Top-level Board metadata & Board Collective (when editing a Board).
  const syncedSwarms = useSyncedSwarms();
  const swarms = syncedSwarms ?? [];
  const [boardDraft, setBoardDraft] = useState<BoardDetailsDraft>(() =>
    boardDetailsDraftFromBoard(board, initialBoardKey ?? ""),
  );
  const [savedBoardDraft, setSavedBoardDraft] = useState<BoardDetailsDraft>(() =>
    boardDetailsDraftFromBoard(board, initialBoardKey ?? ""),
  );
  const [boardSaving, setBoardSaving] = useState(false);
  const [boardError, setBoardError] = useState<string | null>(null);

  useEffect(() => {
    if (!boardId || syncedSwarms !== null) return;
    let cancelled = false;
    void listSwarms()
      .then((rows) => {
        if (!cancelled) setSyncedSwarms(Array.isArray(rows) ? rows : []);
      })
      .catch(() => {
        /* live workspace_sync frame will populate swarms */
      });
    return () => {
      cancelled = true;
    };
  }, [boardId, syncedSwarms]);

  const boardDirty = useMemo(
    () => Boolean(boardId) && JSON.stringify(boardDraft) !== JSON.stringify(savedBoardDraft),
    [boardId, boardDraft, savedBoardDraft],
  );
  const lastBoardIdRef = useRef<string | undefined>(boardId);
  const boardDirtyRef = useRef(false);
  boardDirtyRef.current = boardDirty;

  useEffect(() => {
    if (!boardId) return;
    const boardChanged = lastBoardIdRef.current !== boardId;
    lastBoardIdRef.current = boardId;
    if (!boardChanged && boardDirtyRef.current) return;
    const next = boardDetailsDraftFromBoard(board, initialBoardKey ?? "");
    setBoardDraft(next);
    setSavedBoardDraft(next);
    setBoardError(null);
  }, [boardId, board?.id, board?.updated_at, initialBoardKey]);

  const handleRevertBoard = useCallback(() => {
    setBoardDraft(savedBoardDraft);
    setBoardError(null);
  }, [savedBoardDraft]);

  const handleSaveBoard = useCallback(
    async (overrideDescription?: string) => {
      if (!boardId || boardSaving) return;
      const trimmedName = boardDraft.name.trim();
      const normalizedKey = boardDraft.board_key.trim().toUpperCase();
      const nextDescription = overrideDescription ?? boardDraft.description;
      if (!trimmedName) {
        setBoardError("Board name cannot be empty.");
        return;
      }
      if (normalizedKey.length < 2 || normalizedKey.length > 10 || !/^[A-Z0-9]+$/.test(normalizedKey)) {
        setBoardError("Board code must be 2–10 uppercase letters or digits.");
        return;
      }
      setBoardSaving(true);
      setBoardError(null);
      try {
        const updated = await updateBoard(boardId, {
          name: trimmedName,
          board_key: normalizedKey,
          description: nextDescription.trim(),
          member_profile_ids: boardDraft.member_profile_ids,
          member_swarm_ids: boardDraft.member_swarm_ids,
        });
        const next = boardDetailsDraftFromBoard(updated, normalizedKey);
        setBoardDraft(next);
        setSavedBoardDraft(next);
        onBoardUpdated?.(updated);
        window.dispatchEvent(new Event("guild:boards-changed"));
        toast.success(`Saved settings for ${updated.name}.`);
      } catch (err) {
        const message = err instanceof Error ? err.message : "Could not save board settings.";
        setBoardError(message);
        toast.error(message);
      } finally {
        setBoardSaving(false);
      }
    },
    [boardId, boardSaving, boardDraft, onBoardUpdated],
  );

  const handleConfirmDeleteBoard = async () => {
    if (!boardId || deletingBoard) return;
    setDeletingBoard(true);
    try {
      await deleteBoard(boardId);
      setDeleteBoardDialogOpen(false);
      window.dispatchEvent(new Event("guild:boards-changed"));
      toast.success(`Deleted board ${board?.name || savedBoardDraft.name || ""}.`.trim());
      if (onBoardDeleted) {
        onBoardDeleted(boardId);
      } else {
        onBack();
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete board.");
    } finally {
      setDeletingBoard(false);
    }
  };

  // Editable Jira-style board code (e.g. RES, FAC, ENG) for legacy channel boards.
  const [savedBoardCode, setSavedBoardCode] = useState(() =>
    (initialBoardKey ?? "").trim().toUpperCase(),
  );
  const [boardCodeDraft, setBoardCodeDraft] = useState(() =>
    (initialBoardKey ?? "").trim().toUpperCase(),
  );
  const [boardCodeLoading, setBoardCodeLoading] = useState(
    !boardId && Boolean(channelId) && initialBoardKey === undefined,
  );
  const [boardCodeSaving, setBoardCodeSaving] = useState(false);
  const [boardCodeError, setBoardCodeError] = useState<string | null>(null);

  useEffect(() => {
    if (boardId || !channelId) return;
    if (initialBoardKey !== undefined) {
      const normalized = initialBoardKey.trim().toUpperCase();
      setSavedBoardCode(normalized);
      setBoardCodeDraft(normalized);
      setBoardCodeLoading(false);
      return;
    }
    let cancelled = false;
    setBoardCodeLoading(true);
    setBoardCodeError(null);
    void getChannelBoardKey(channelId)
      .then((key) => {
        if (cancelled) return;
        const normalized = key.trim().toUpperCase();
        setSavedBoardCode(normalized);
        setBoardCodeDraft(normalized);
      })
      .catch(() => {
        // Non-fatal: user can still type and save a new board code.
      })
      .finally(() => {
        if (!cancelled) setBoardCodeLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [boardId, channelId, initialBoardKey]);

  const boardCodeDirty = boardCodeDraft !== savedBoardCode;

  const handleRevertBoardCode = useCallback(() => {
    setBoardCodeDraft(savedBoardCode);
    setBoardCodeError(null);
  }, [savedBoardCode]);

  const handleSaveBoardCode = useCallback(async () => {
    if (!channelId || boardCodeSaving) return;
    const normalized = boardCodeDraft.trim().toUpperCase();
    if (normalized.length < 2 || normalized.length > 10 || !/^[A-Z0-9]+$/.test(normalized)) {
      setBoardCodeError("Board code must be 2–10 uppercase letters or digits.");
      return;
    }
    setBoardCodeSaving(true);
    setBoardCodeError(null);
    try {
      const updated = await updateChannelBoardKey(channelId, normalized);
      const next = (updated.board_key ?? normalized).trim().toUpperCase();
      setSavedBoardCode(next);
      setBoardCodeDraft(next);
      toast.success(`Updated board code to ${next}.`);
    } catch (err) {
      const message =
        err instanceof Error ? err.message : "Could not update board code.";
      setBoardCodeError(message);
      toast.error(message);
    } finally {
      setBoardCodeSaving(false);
    }
  }, [boardCodeDraft, boardCodeSaving, channelId]);

  const isDirty = useMemo(
    () => JSON.stringify(draft) !== JSON.stringify(savedDraft),
    [draft, savedDraft],
  );
  const lastColumnSlugRef = useRef<string | null>(
    selectedColumn ? `${boardId ?? ""}:${channelId ?? ""}:${selectedColumn.slug}` : null,
  );
  const wasCreatingRef = useRef(isCreating);
  const isDirtyRef = useRef(false);
  isDirtyRef.current = isDirty;

  // Sync draft when switching selected column or when server statuses update,
  // without clobbering unsaved edits on the currently selected column.
  useEffect(() => {
    const wasCreating = wasCreatingRef.current;
    wasCreatingRef.current = isCreating;
    if (isCreating) return;
    if (!selectedColumn) return;
    const columnKey = `${boardId ?? ""}:${channelId ?? ""}:${selectedColumn.slug}`;
    const slugChanged = lastColumnSlugRef.current !== columnKey;
    lastColumnSlugRef.current = columnKey;
    if (!slugChanged && !wasCreating && isDirtyRef.current) return;
    const next = draftFromBoardStatus(selectedColumn);
    setDraft(next);
    setSavedDraft(next);
    setSlugTouched(false);
  }, [boardId, channelId, selectedColumn, isCreating]);

  const handleSelectColumn = (slug: string) => {
    setIsCreating(false);
    setSelectedSlug(slug);
    setSlugTouched(false);
  };

  const handleStartAddColumn = () => {
    setIsCreating(true);
    setSlugTouched(false);
    const fresh = emptyColumnDraft();
    setDraft(fresh);
    setSavedDraft(fresh);
  };

  const handleRevert = useCallback(() => {
    setDraft(savedDraft);
    setSlugTouched(false);
  }, [savedDraft]);

  const handleSave = useCallback(async () => {
    if (saving) return;
    const trimmedLabel = draft.label.trim();
    if (!trimmedLabel) {
      toast.error("Column name cannot be empty.");
      return;
    }
    const missingAgent = draft.rules.find((r) => r.enabled && !r.profile_id);
    if (missingAgent) {
      toast.error("Select an agent profile for every enabled workflow rule.");
      return;
    }
    setSaving(true);
    try {
      const targetSlug = isCreating
        ? (draft.slug.trim() || slugifyColumn(trimmedLabel)).trim()
        : selectedColumn?.slug;
      const maxPos = columns.reduce((acc, c) => Math.max(acc, c.position), 0);
      const payload: UpsertBoardStatusWithWorkflow = {
        ...(targetSlug ? { slug: targetSlug } : {}),
        label: trimmedLabel,
        color: draft.color || "muted",
        position: isCreating ? maxPos + 500 : (selectedColumn?.position ?? maxPos + 500),
        description: draft.description.trim(),
        workflow_rules: draft.rules,
        listener_profile_ids: syncListenerProfileIds(draft.rules),
      };
      let updated: BoardStatus[];
      if (boardId) {
        const slugForApi = targetSlug || slugifyColumn(trimmedLabel);
        await upsertBoardStatusByBoard(
          boardId,
          slugForApi,
          payload as UpsertBoardStatusRequest,
        );
        updated = await listBoardStatusesByBoard(boardId);
      } else if (channelId) {
        updated = await upsertBoardStatus(channelId, payload as UpsertBoardStatusRequest);
      } else {
        updated = [];
      }
      onStatusesChanged(updated);
      if (isCreating) {
        const created =
          updated.find((s) => s.slug === targetSlug) ??
          updated.find((s) => s.label === trimmedLabel) ??
          updated[updated.length - 1];
        setIsCreating(false);
        if (created) setSelectedSlug(created.slug);
        toast.success(`Added column ${trimmedLabel}.`);
      } else {
        setSavedDraft(draft);
        toast.success(`Saved changes to ${trimmedLabel}.`);
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save column.");
    } finally {
      setSaving(false);
    }
  }, [boardId, channelId, columns, draft, isCreating, onStatusesChanged, saving, selectedColumn]);

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.code === "KeyS") {
        e.preventDefault();
        if ((isCreating || isDirty) && !saving && draft.label.trim()) {
          void handleSave();
        }
        if (
          boardId &&
          boardDirty &&
          !boardSaving &&
          boardDraft.name.trim() &&
          boardDraft.board_key.length >= 2
        ) {
          void handleSaveBoard();
        }
        if (
          !boardId &&
          channelId &&
          boardCodeDirty &&
          !boardCodeSaving &&
          boardCodeDraft.length >= 2
        ) {
          void handleSaveBoardCode();
        }
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [
    isCreating,
    isDirty,
    saving,
    draft.label,
    handleSave,
    boardId,
    boardDirty,
    boardSaving,
    boardDraft.name,
    boardDraft.board_key,
    handleSaveBoard,
    channelId,
    boardCodeDirty,
    boardCodeSaving,
    boardCodeDraft,
    handleSaveBoardCode,
  ]);

  const handleConfirmDelete = async () => {
    if (!selectedColumn || deleting) return;
    setDeleting(true);
    try {
      let updated: BoardStatus[];
      if (boardId) {
        await deleteBoardStatusByBoard(boardId, selectedColumn.slug);
        updated = await listBoardStatusesByBoard(boardId);
      } else if (channelId) {
        updated = await deleteBoardStatus(channelId, selectedColumn.slug);
      } else {
        updated = [];
      }
      onStatusesChanged(updated);
      setDeleteDialogOpen(false);
      setSelectedSlug(updated[0]?.slug ?? null);
      toast.success(`Deleted column ${selectedColumn.label}.`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete column.");
    } finally {
      setDeleting(false);
    }
  };

  const columnOptions = useMemo(
    () => columns.map((c) => ({ slug: c.slug, label: c.label || c.slug })),
    [columns],
  );

  const profilesById = useMemo(() => {
    const map = new Map<string, WorkProfile>();
    for (const p of profiles) map.set(p.id, p);
    return map;
  }, [profiles]);

  const columnsBySlug = useMemo(() => {
    const map = new Map<string, string>();
    for (const c of columns) map.set(c.slug, c.label || c.slug);
    return map;
  }, [columns]);

  // Board-wide summary of all active automations across columns.
  const activeAutomations = useMemo(() => {
    const items: {
      columnSlug: string;
      columnLabel: string;
      rule: ColumnWorkflowRule;
      profileLabel: string;
      targetLabel: string | null;
    }[] = [];
    for (const col of columns) {
      const rules = initialRulesFromBoardStatus(col);
      for (const rule of rules) {
        if (!rule.enabled) continue;
        const profile = profilesById.get(rule.profile_id);
        items.push({
          columnSlug: col.slug,
          columnLabel: col.label || col.slug,
          rule,
          profileLabel: profile?.label ?? (rule.profile_id || "Unassigned agent"),
          targetLabel: rule.auto_move_to_status
            ? (columnsBySlug.get(rule.auto_move_to_status) ?? rule.auto_move_to_status)
            : null,
        });
      }
    }
    return items;
  }, [columns, profilesById, columnsBySlug]);

  const canDeleteSelected = Boolean(
    !isCreating && selectedColumn && !DEFAULT_PROTECTED_SLUGS.has(selectedColumn.slug),
  );

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      {/* Shared 44px TOP_ROW header with Back breadcrumb and Save / Revert */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-1.5 text-sm">
          <MobileShellHeaderLeading />
          <button
            type="button"
            onClick={onBack}
            className="min-w-0 max-w-[18ch] text-muted-foreground transition-colors hover:text-foreground"
          >
            <FadeText className="min-w-0">
              {board?.name || (channelName ? `#${channelName}` : "Board")}
            </FadeText>
          </button>
          <span className="text-muted-foreground/50">/</span>
          <span className="font-semibold text-foreground">Board Settings</span>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {saving && (
            <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
              <Spinner className="size-3" />
              Saving…
            </span>
          )}
          {!saving && !isCreating && isDirty && (
            <>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                onClick={handleRevert}
                className="h-7 px-2.5 text-xs text-muted-foreground hover:text-foreground"
              >
                Revert
              </Button>
              <Button
                type="button"
                size="sm"
                disabled={!draft.label.trim()}
                onClick={() => void handleSave()}
                className="h-7 px-3 text-xs"
              >
                Save changes
              </Button>
            </>
          )}
          {isCreating && (
            <>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={saving}
                onClick={() => {
                  setIsCreating(false);
                  if (!selectedSlug && columns[0]) setSelectedSlug(columns[0].slug);
                }}
                className="h-7 px-2.5 text-xs text-muted-foreground hover:text-foreground"
              >
                Cancel
              </Button>
              <Button
                type="button"
                size="sm"
                disabled={saving || !draft.label.trim()}
                onClick={() => void handleSave()}
                className="h-7 px-3 text-xs"
              >
                Create column
              </Button>
            </>
          )}
        </div>
      </header>

      {/* Single-column main workspace (no duplicate left sidebar) */}
      <div
        data-scrollable
        className="min-h-0 flex-1 overflow-y-auto overscroll-none px-6 py-7 lg:px-10"
      >
        <div className="mx-auto max-w-3xl space-y-6">
            {boardId ? (
              <section aria-label="Board details and collective" className="space-y-5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="space-y-0.5">
                    <h2 className="text-sm font-semibold text-foreground">Board Details</h2>
                    <p className="text-xs text-muted-foreground">
                      Configure the board name, task key prefix, and participating agents and swarms.
                    </p>
                  </div>
                  <div className="flex items-center gap-2">
                    {boardDirty && (
                      <>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          disabled={boardSaving}
                          onClick={handleRevertBoard}
                          className="h-7 px-2.5 text-xs text-muted-foreground hover:text-foreground"
                        >
                          Revert
                        </Button>
                        <Button
                          type="button"
                          size="sm"
                          disabled={boardSaving || !boardDraft.name.trim() || boardDraft.board_key.length < 2}
                          onClick={() => void handleSaveBoard()}
                          className="h-7 px-3 text-xs"
                        >
                          {boardSaving ? "Saving…" : "Save board"}
                        </Button>
                      </>
                    )}
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      disabled={deletingBoard || boardSaving}
                      onClick={() => setDeleteBoardDialogOpen(true)}
                      className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:text-destructive"
                    >
                      <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                      <span>Delete board</span>
                    </Button>
                  </div>
                </div>

                {/* Borderless Name, Code & Description */}
                <div className="space-y-2">
                  <div className="flex flex-wrap items-baseline gap-3">
                    <AutoGrowTextarea
                      rows={1}
                      value={boardDraft.name}
                      disabled={boardSaving}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") e.preventDefault();
                      }}
                      onChange={(e) => {
                        const val = e.target.value.replace(/\r?\n/g, " ");
                        setBoardDraft((prev) => ({ ...prev, name: val }));
                        if (boardError) setBoardError(null);
                      }}
                      placeholder="Board name"
                      aria-label="Board name"
                      className="min-w-[180px] flex-1 border-0 bg-transparent text-lg font-semibold leading-snug text-foreground placeholder:text-muted-foreground/50"
                    />
                    <div className="flex shrink-0 items-center gap-1.5">
                      <span className="text-xs text-muted-foreground">Code</span>
                      <input
                        type="text"
                        value={boardDraft.board_key}
                        disabled={boardSaving}
                        maxLength={10}
                        onChange={(e) => {
                          const sanitized = e.target.value
                            .toUpperCase()
                            .replace(/[^A-Z0-9]/g, "")
                            .slice(0, 10);
                          setBoardDraft((prev) => ({ ...prev, board_key: sanitized }));
                          if (boardError) setBoardError(null);
                        }}
                        placeholder="RES"
                        aria-label="Board code"
                        className="h-7 w-24 rounded-md border border-border/60 bg-transparent px-2 font-mono text-xs uppercase tracking-wider text-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
                      />
                    </div>
                  </div>

                  <CompactMarkdownEditor
                    docKey={`board:${boardId}`}
                    value={boardDraft.description}
                    editable={!boardSaving}
                    onChange={(md) =>
                      setBoardDraft((prev) => ({ ...prev, description: md }))
                    }
                    onSaveImmediate={(md) => {
                      const nextDraft = { ...boardDraft, description: md };
                      setBoardDraft(nextDraft);
                      if (JSON.stringify(nextDraft) !== JSON.stringify(savedBoardDraft)) {
                        void handleSaveBoard(md);
                      }
                    }}
                    placeholder="Add a description of what this board tracks… (type '/' for formatting)"
                    ariaLabel="Board description"
                    minHeightClassName="min-h-[3.5rem]"
                  />

                  {boardError && (
                    <p className="text-xs text-destructive" role="alert">
                      {boardError}
                    </p>
                  )}
                </div>

                {/* Board Collective: Agents / Coordinators & Swarms */}
                <div className="space-y-4 pt-1">
                  <div className="space-y-0.5">
                    <h3 className="text-sm font-medium text-foreground">Board Collective</h3>
                    <p className="text-xs text-muted-foreground">
                      Choose which Agents, Coordinators, and Swarms participate on this board.
                    </p>
                  </div>

                  <div className="grid grid-cols-1 gap-5 sm:grid-cols-2">
                    {/* Agents / Coordinators */}
                    <div className="space-y-1.5">
                      <div className="flex items-center justify-between">
                        <span className="text-xs font-medium text-muted-foreground">
                          Agents &amp; Coordinators
                        </span>
                        <span className="text-xs tabular-nums text-muted-foreground/70">
                          {boardDraft.member_profile_ids.length}
                        </span>
                      </div>
                      {profiles.length === 0 ? (
                        <p className="py-1.5 text-xs text-muted-foreground/75">
                          No agents available.
                        </p>
                      ) : (
                        <div className="divide-y divide-border/35 border-t border-border/40">
                          {profiles.map((p) => {
                            const selected = boardDraft.member_profile_ids.includes(p.id);
                            return (
                              <button
                                key={p.id}
                                type="button"
                                disabled={boardSaving}
                                onClick={() =>
                                  setBoardDraft((prev) => ({
                                    ...prev,
                                    member_profile_ids: prev.member_profile_ids.includes(p.id)
                                      ? prev.member_profile_ids.filter((id) => id !== p.id)
                                      : [...prev.member_profile_ids, p.id],
                                  }))
                                }
                                className="flex w-full items-center gap-2 py-2 text-left text-xs transition-colors hover:bg-accent/25"
                              >
                                <Icon
                                  icon={Robot01Icon}
                                  className={`size-3.5 shrink-0 ${
                                    selected
                                      ? "text-blue-600 dark:text-blue-400"
                                      : "text-muted-foreground/50"
                                  }`}
                                  aria-hidden="true"
                                />
                                <FadeText
                                  className={`min-w-0 flex-1 ${
                                    selected ? "font-medium text-foreground" : "text-muted-foreground"
                                  }`}
                                >
                                  {p.label}
                                </FadeText>
                                <span className="shrink-0 font-mono text-2xs text-muted-foreground/65">
                                  @{p.slug}
                                </span>
                                <span className="w-4 shrink-0 text-right">
                                  {selected && (
                                    <Icon
                                      icon={Tick02Icon}
                                      className="inline size-3.5 text-foreground"
                                      aria-hidden="true"
                                    />
                                  )}
                                </span>
                              </button>
                            );
                          })}
                        </div>
                      )}
                    </div>

                    {/* Swarms */}
                    <div className="space-y-1.5">
                      <div className="flex items-center justify-between">
                        <span className="text-xs font-medium text-muted-foreground">Swarms</span>
                        <span className="text-xs tabular-nums text-muted-foreground/70">
                          {boardDraft.member_swarm_ids.length}
                        </span>
                      </div>
                      {swarms.length === 0 ? (
                        <p className="py-1.5 text-xs text-muted-foreground/75">
                          No swarms configured yet.
                        </p>
                      ) : (
                        <div className="divide-y divide-border/35 border-t border-border/40">
                          {swarms.map((s) => {
                            const selected = boardDraft.member_swarm_ids.includes(s.id);
                            return (
                              <button
                                key={s.id}
                                type="button"
                                disabled={boardSaving}
                                onClick={() =>
                                  setBoardDraft((prev) => ({
                                    ...prev,
                                    member_swarm_ids: prev.member_swarm_ids.includes(s.id)
                                      ? prev.member_swarm_ids.filter((id) => id !== s.id)
                                      : [...prev.member_swarm_ids, s.id],
                                  }))
                                }
                                className="flex w-full items-center gap-2 py-2 text-left text-xs transition-colors hover:bg-accent/25"
                              >
                                <Icon
                                  icon={UserGroupIcon}
                                  className={`size-3.5 shrink-0 ${
                                    selected
                                      ? "text-violet-600 dark:text-violet-400"
                                      : "text-muted-foreground/50"
                                  }`}
                                  aria-hidden="true"
                                />
                                <FadeText
                                  className={`min-w-0 flex-1 ${
                                    selected ? "font-medium text-foreground" : "text-muted-foreground"
                                  }`}
                                >
                                  {s.label}
                                </FadeText>
                                <span className="shrink-0 font-mono text-2xs text-muted-foreground/65">
                                  @{s.slug}
                                </span>
                                <span className="w-4 shrink-0 text-right">
                                  {selected && (
                                    <Icon
                                      icon={Tick02Icon}
                                      className="inline size-3.5 text-foreground"
                                      aria-hidden="true"
                                    />
                                  )}
                                </span>
                              </button>
                            );
                          })}
                        </div>
                      )}
                    </div>
                  </div>
                </div>
              </section>
            ) : (
              /* Editable Jira-style Board Code (legacy channel board) */
              <section aria-label="Board code" className="space-y-1.5">
                <div className="flex flex-wrap items-center justify-between gap-3">
                  <div className="space-y-0.5">
                    <h3 className="text-sm font-medium text-foreground">Board Code</h3>
                    <p className="text-xs text-muted-foreground">
                      Prefix for new task keys on this board (e.g.{" "}
                      <span className="font-mono text-foreground/80">
                        {boardCodeDraft.trim() || savedBoardCode || "RES"}-1
                      </span>
                      ). 2–10 uppercase letters or digits.
                    </p>
                  </div>
                  <div className="flex items-center gap-2">
                    <input
                      type="text"
                      value={boardCodeDraft}
                      disabled={boardCodeLoading || boardCodeSaving}
                      maxLength={10}
                      onChange={(e) => {
                        const sanitized = e.target.value
                          .toUpperCase()
                          .replace(/[^A-Z0-9]/g, "")
                          .slice(0, 10);
                        setBoardCodeDraft(sanitized);
                        if (boardCodeError) setBoardCodeError(null);
                      }}
                      onKeyDown={(e) => {
                        if (e.key === "Enter" && boardCodeDirty && !boardCodeSaving) {
                          e.preventDefault();
                          void handleSaveBoardCode();
                        }
                      }}
                      placeholder="RES"
                      aria-label="Board code"
                      className="h-8 w-28 rounded-md border border-border/60 bg-transparent px-2.5 font-mono text-sm uppercase tracking-wider text-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
                    />
                    {boardCodeDirty && (
                      <>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          disabled={boardCodeSaving}
                          onClick={handleRevertBoardCode}
                          className="h-8 px-2.5 text-xs text-muted-foreground hover:text-foreground"
                        >
                          Revert
                        </Button>
                        <Button
                          type="button"
                          size="sm"
                          disabled={boardCodeSaving || boardCodeDraft.length < 2}
                          onClick={() => void handleSaveBoardCode()}
                          className="h-8 px-3 text-xs"
                        >
                          {boardCodeSaving ? "Saving…" : "Save"}
                        </Button>
                      </>
                    )}
                  </div>
                </div>
                {boardCodeError && (
                  <p className="text-xs text-destructive" role="alert">
                    {boardCodeError}
                  </p>
                )}
              </section>
            )}

            <div className="h-px bg-border/40" />

            {/* Horizontal column selector strip */}
            <section aria-label="Board columns" className="space-y-2.5">
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-baseline gap-2">
                  <h3 className="text-sm font-medium text-foreground">Columns</h3>
                  <span className="text-xs tabular-nums text-muted-foreground/75">
                    {columns.length}
                  </span>
                </div>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={handleStartAddColumn}
                  className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                >
                  <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                  <span>Add column</span>
                </Button>
              </div>

              <div
                role="tablist"
                aria-label="Select column to configure"
                data-scrollable
                className="flex flex-wrap items-center gap-1 border-b border-border/40 pb-2.5"
              >
                {columns.map((col) => {
                  const active = !isCreating && selectedColumn?.slug === col.slug;
                  const ruleCount = initialRulesFromBoardStatus(col).filter((r) => r.enabled).length;
                  return (
                    <button
                      key={col.slug}
                      type="button"
                      role="tab"
                      aria-selected={active}
                      onClick={() => handleSelectColumn(col.slug)}
                      className={`inline-flex shrink-0 items-center gap-1.5 rounded-md px-2.5 py-1.5 text-xs transition-colors ${
                        active
                          ? "bg-accent/70 font-medium text-foreground"
                          : "text-muted-foreground hover:bg-accent/35 hover:text-foreground"
                      }`}
                    >
                      <TaskStatusIcon status={col.slug} className="size-3.5" />
                      <span>{col.label || col.slug}</span>
                      {ruleCount > 0 && (
                        <span className="tabular-nums text-muted-foreground/70">
                          · {ruleCount}
                        </span>
                      )}
                    </button>
                  );
                })}
                {isCreating && (
                  <div className="inline-flex shrink-0 items-center gap-1.5 rounded-md bg-accent/70 px-2.5 py-1.5 text-xs font-medium text-foreground">
                    <Icon icon={Add01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
                    <span>{draft.label.trim() || "New column"}</span>
                  </div>
                )}
              </div>
            </section>

            {/* Inline borderless column header: name, slug, description */}
            <div className="space-y-2">
              <div className="flex items-start justify-between gap-3">
                <AutoGrowTextarea
                  rows={1}
                  value={draft.label}
                  disabled={saving}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") e.preventDefault();
                  }}
                  onChange={(e) => {
                    const val = e.target.value.replace(/\r?\n/g, " ");
                    setDraft((prev) => ({
                      ...prev,
                      label: val,
                      ...(isCreating && !slugTouched ? { slug: slugifyColumn(val) } : {}),
                    }));
                  }}
                  placeholder="Column name"
                  aria-label="Column name"
                  className="border-0 bg-transparent text-lg font-semibold leading-snug text-foreground placeholder:text-muted-foreground/50"
                />

                {canDeleteSelected && (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    disabled={deleting || saving}
                    onClick={() => setDeleteDialogOpen(true)}
                    className="h-7 shrink-0 gap-1 px-2 text-xs text-muted-foreground hover:text-destructive"
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                    <span>Delete column</span>
                  </Button>
                )}
              </div>

              {/* Slug: editable for new, read-only for existing */}
              <div className="flex items-center gap-1.5 font-mono text-xs text-muted-foreground">
                <span className="text-muted-foreground/60">slug:</span>
                {isCreating ? (
                  <input
                    type="text"
                    value={draft.slug}
                    disabled={saving}
                    onChange={(e) => {
                      setSlugTouched(true);
                      setDraft((prev) => ({ ...prev, slug: slugifyColumn(e.target.value) }));
                    }}
                    placeholder="column_slug"
                    aria-label="Column slug"
                    className="min-w-0 flex-1 border-0 bg-transparent font-mono text-xs text-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
                  />
                ) : (
                  <span>{draft.slug}</span>
                )}
              </div>

              {/* Description */}
              <AutoGrowTextarea
                rows={1}
                value={draft.description}
                disabled={saving}
                onChange={(e) =>
                  setDraft((prev) => ({ ...prev, description: e.target.value }))
                }
                placeholder="Add a description for what tasks belong in this column…"
                aria-label="Column description"
                className="border-0 bg-transparent pt-1 text-sm leading-relaxed text-muted-foreground placeholder:text-muted-foreground/45"
              />
            </div>

            {/* Color selector */}
            <div className="space-y-1.5">
              <span className="block text-xs text-muted-foreground">Color</span>
              <ColumnColorPicker
                value={draft.color}
                disabled={saving}
                onChange={(color) => setDraft((prev) => ({ ...prev, color }))}
              />
            </div>

            <div className="h-px bg-border/40" />

            {/* Shared Agent Workflow Rules Editor */}
            <ColumnWorkflowRulesEditor
              rules={draft.rules}
              onChange={(rules) => setDraft((prev) => ({ ...prev, rules }))}
              profiles={profiles}
              columns={columnOptions}
              currentColumnSlug={isCreating ? undefined : selectedColumn?.slug}
              disabled={saving}
            />

            <div className="h-px bg-border/40" />

            {/* Summary of all active automations across the board */}
            <section aria-label="Active board automations" className="space-y-2.5 pb-6">
              <div className="flex items-baseline gap-2">
                <h3 className="text-sm font-medium text-foreground">
                  Active Automations Across Board
                </h3>
                <span className="text-xs tabular-nums text-muted-foreground/75">
                  {activeAutomations.length}
                </span>
              </div>

              {activeAutomations.length === 0 ? (
                <p className="text-xs text-muted-foreground/75">
                  No active workflow rules on any column yet.
                </p>
              ) : (
                <div className="divide-y divide-border/40 border-t border-border/40">
                  {activeAutomations.map((item) => (
                    <button
                      key={`${item.columnSlug}-${item.rule.id}`}
                      type="button"
                      onClick={() => handleSelectColumn(item.columnSlug)}
                      className="flex w-full flex-wrap items-center justify-between gap-2 py-2.5 text-left text-xs transition-colors hover:bg-accent/25"
                    >
                      <div className="flex min-w-0 items-center gap-2">
                        <TaskStatusIcon status={item.columnSlug} className="size-3.5" />
                        <span className="font-medium text-foreground">{item.columnLabel}</span>
                        <span className="text-muted-foreground/50" aria-hidden="true">
                          ·
                        </span>
                        <Icon
                          icon={Robot01Icon}
                          className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                          aria-hidden="true"
                        />
                        <span className="text-foreground">{item.profileLabel}</span>
                      </div>
                      <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
                        <span>{triggerLabel(item.rule.trigger)}</span>
                        <span aria-hidden="true">·</span>
                        <span>{executionModeLabel(item.rule.execution_mode)}</span>
                        {item.targetLabel && (
                          <>
                            <span aria-hidden="true">·</span>
                            <span>→ {item.targetLabel}</span>
                          </>
                        )}
                      </div>
                    </button>
                  ))}
                </div>
              )}
            </section>
          </div>
        </div>

      {/* Delete column confirmation dialog */}
      <AlertDialog open={deleteDialogOpen} onOpenChange={setDeleteDialogOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete column “{selectedColumn?.label}”?</AlertDialogTitle>
            <AlertDialogDescription>
              Any tasks currently in this column will be moved back to Queued, and its workflow
              rules will be removed.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              onClick={() => void handleConfirmDelete()}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deleting ? "Deleting…" : "Delete column"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Delete board confirmation dialog */}
      <AlertDialog open={deleteBoardDialogOpen} onOpenChange={setDeleteBoardDialogOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete board “{board?.name || savedBoardDraft.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This removes the board and its custom columns. Existing tasks will remain accessible
              under All tasks.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingBoard}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deletingBoard}
              onClick={() => void handleConfirmDeleteBoard()}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deletingBoard ? "Deleting…" : "Delete board"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
