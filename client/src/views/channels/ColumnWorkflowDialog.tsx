// Column Workflow Configuration Dialog & shared Workflow Rules Editor.
// Replaces the legacy listening-agents dropdown on Kanban column headers with
// an explicit Save / Revert configuration modal and a reusable rule editor
// shared with BoardSettingsPage.

import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type TextareaHTMLAttributes,
} from "react";
import {
  Add01Icon,
  ArrowRight01Icon,
  Delete02Icon,
  Robot01Icon,
  Tick02Icon,
} from "@hugeicons/core-free-icons";
import type { WorkProfile } from "@guild/wire/rest";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { FadeText } from "@guild/ui/components/fade-text";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@guild/ui/components/select";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import {
  listBoardStatusesByBoard,
  upsertBoardStatusByBoard,
} from "../../lib/api/boards";
import {
  upsertBoardStatus,
  type BoardStatus,
  type UpsertBoardStatusRequest,
} from "../../lib/api/channel-tasks";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";

export interface ColumnWorkflowRule {
  id: string;
  profile_id: string;
  enabled: boolean;
  trigger: "on_enter" | "on_create" | "on_enter_or_create" | "on_comment";
  condition_unassigned_only: boolean;
  condition_title_contains: string;
  condition_source_status: string;
  execution_mode: "auto_claim" | "spawn_swarm_worker" | "notify_only";
  auto_move_to_status: string;
  instructions: string;
}

export type BoardStatusWithWorkflow = BoardStatus & {
  description?: string;
  workflow_rules?: ColumnWorkflowRule[];
};

export type UpsertBoardStatusWithWorkflow = UpsertBoardStatusRequest & {
  description?: string;
  workflow_rules?: ColumnWorkflowRule[];
};

export const BOARD_STATUS_COLORS = [
  { id: "muted", label: "Neutral", dotClass: "bg-muted-foreground/60" },
  { id: "blue", label: "Blue", dotClass: "bg-blue-500" },
  { id: "violet", label: "Violet", dotClass: "bg-violet-500" },
  { id: "amber", label: "Amber", dotClass: "bg-amber-500" },
  { id: "emerald", label: "Emerald", dotClass: "bg-emerald-500" },
  { id: "rose", label: "Rose", dotClass: "bg-rose-500" },
] as const;

export const TRIGGER_OPTIONS: readonly {
  value: ColumnWorkflowRule["trigger"];
  label: string;
}[] = [
  { value: "on_enter", label: "On enter" },
  { value: "on_create", label: "On create" },
  { value: "on_enter_or_create", label: "On enter or create" },
  { value: "on_comment", label: "On comment" },
] as const;

export const EXECUTION_MODE_OPTIONS: readonly {
  value: ColumnWorkflowRule["execution_mode"];
  label: string;
}[] = [
  { value: "auto_claim", label: "Auto-claim & run" },
  { value: "spawn_swarm_worker", label: "Spawn swarm worker" },
  { value: "notify_only", label: "Notify only" },
] as const;

const ANY_SOURCE_VALUE = "__any_source__";
const SELF_DIRECTED_TARGET_VALUE = "__self_directed__";

export function triggerLabel(trigger: ColumnWorkflowRule["trigger"]): string {
  return TRIGGER_OPTIONS.find((o) => o.value === trigger)?.label ?? trigger;
}

export function executionModeLabel(mode: ColumnWorkflowRule["execution_mode"]): string {
  return EXECUTION_MODE_OPTIONS.find((o) => o.value === mode)?.label ?? mode;
}

export function syncListenerProfileIds(rules: ColumnWorkflowRule[]): string[] {
  const seen = new Set<string>();
  const ids: string[] = [];
  for (const rule of rules) {
    if (rule.enabled && rule.profile_id && !seen.has(rule.profile_id)) {
      seen.add(rule.profile_id);
      ids.push(rule.profile_id);
    }
  }
  return ids;
}

export function createDefaultWorkflowRule(defaultProfileId = ""): ColumnWorkflowRule {
  const id =
    typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
      ? crypto.randomUUID()
      : `rule-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
  return {
    id,
    profile_id: defaultProfileId,
    enabled: true,
    trigger: "on_enter_or_create",
    condition_unassigned_only: false,
    condition_title_contains: "",
    condition_source_status: "",
    execution_mode: "auto_claim",
    auto_move_to_status: "",
    instructions: "",
  };
}

export function initialRulesFromBoardStatus(
  status: BoardStatusWithWorkflow,
): ColumnWorkflowRule[] {
  if (Array.isArray(status.workflow_rules) && status.workflow_rules.length > 0) {
    return status.workflow_rules.map((r) => ({
      id: r.id,
      profile_id: r.profile_id ?? "",
      enabled: Boolean(r.enabled),
      trigger: r.trigger || "on_enter_or_create",
      condition_unassigned_only: Boolean(r.condition_unassigned_only),
      condition_title_contains: r.condition_title_contains ?? "",
      condition_source_status: r.condition_source_status ?? "",
      execution_mode: r.execution_mode || "auto_claim",
      auto_move_to_status: r.auto_move_to_status ?? "",
      instructions: r.instructions ?? "",
    }));
  }
  const listenerIds = status.listener_profile_ids ?? [];
  if (listenerIds.length === 0) return [];
  return listenerIds.map((profileId, idx) => ({
    id: `legacy-${status.slug}-${idx}-${profileId}`,
    profile_id: profileId,
    enabled: true,
    trigger: "on_enter_or_create",
    condition_unassigned_only: false,
    condition_title_contains: "",
    condition_source_status: "",
    execution_mode: "auto_claim",
    auto_move_to_status: "",
    instructions: "",
  }));
}

export function AutoGrowTextarea({
  value,
  className = "",
  ...props
}: TextareaHTMLAttributes<HTMLTextAreaElement>) {
  const ref = useRef<HTMLTextAreaElement>(null);

  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${el.scrollHeight}px`;
  }, [value]);

  return (
    <textarea
      ref={ref}
      value={value}
      rows={props.rows ?? 1}
      className={`w-full resize-none overflow-hidden shadow-none outline-none ${className}`}
      {...props}
    />
  );
}

export function ColumnColorPicker({
  value,
  onChange,
  disabled = false,
}: {
  value: string;
  onChange: (color: string) => void;
  disabled?: boolean;
}) {
  return (
    <div className="flex flex-wrap items-center gap-2" role="radiogroup" aria-label="Column color">
      {BOARD_STATUS_COLORS.map((color) => {
        const selected = (value || "muted") === color.id;
        return (
          <button
            key={color.id}
            type="button"
            role="radio"
            aria-checked={selected}
            aria-label={color.label}
            title={color.label}
            disabled={disabled}
            onClick={() => onChange(color.id)}
            className={`flex items-center gap-1.5 rounded-md px-2 py-1 text-xs transition-colors ${
              selected
                ? "bg-accent/70 font-medium text-foreground"
                : "text-muted-foreground hover:bg-accent/40 hover:text-foreground"
            }`}
          >
            <span className={`size-2 shrink-0 rounded-full ${color.dotClass}`} aria-hidden="true" />
            <span>{color.label}</span>
            {selected && (
              <Icon icon={Tick02Icon} className="size-3 shrink-0 text-foreground" aria-hidden="true" />
            )}
          </button>
        );
      })}
    </div>
  );
}

export function ColumnWorkflowRulesEditor({
  rules,
  onChange,
  profiles,
  columns,
  currentColumnSlug,
  disabled = false,
}: {
  rules: ColumnWorkflowRule[];
  onChange: (next: ColumnWorkflowRule[]) => void;
  profiles: WorkProfile[];
  columns: readonly { slug: string; label: string }[];
  currentColumnSlug?: string;
  disabled?: boolean;
}) {
  const activeCount = useMemo(() => rules.filter((r) => r.enabled).length, [rules]);

  const handleAddRule = () => {
    const defaultProfile = profiles[0]?.id ?? "";
    onChange([...rules, createDefaultWorkflowRule(defaultProfile)]);
  };

  const handlePatchRule = (id: string, patch: Partial<ColumnWorkflowRule>) => {
    onChange(rules.map((r) => (r.id === id ? { ...r, ...patch } : r)));
  };

  const handleRemoveRule = (id: string) => {
    onChange(rules.filter((r) => r.id !== id));
  };

  const sourceColumnOptions = useMemo(
    () => columns.filter((c) => c.slug !== currentColumnSlug),
    [columns, currentColumnSlug],
  );

  return (
    <div className="space-y-3">
      <div className="flex items-center justify-between gap-2">
        <div className="flex min-w-0 items-baseline gap-2">
          <h3 className="text-sm font-medium text-foreground">Agent Workflow Rules</h3>
          <span className="text-xs tabular-nums text-muted-foreground/75">
            {rules.length === 0
              ? "None"
              : `${activeCount} active · ${rules.length} ${rules.length === 1 ? "rule" : "rules"}`}
          </span>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          disabled={disabled}
          onClick={handleAddRule}
          className="h-7 gap-1 px-2 text-xs text-foreground hover:bg-accent/70"
        >
          <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
          <span>Add rule</span>
        </Button>
      </div>

      {rules.length === 0 ? (
        <div className="rounded-lg border border-dashed border-border/60 px-4 py-5 text-center">
          <p className="text-xs text-muted-foreground">
            No workflow rules configured for this column yet.
          </p>
          <p className="mt-1 text-xs text-muted-foreground/75">
            Add a rule so an agent automatically claims tasks, spawns a swarm worker, or gets notified.
          </p>
        </div>
      ) : (
        <div className="space-y-3">
          {rules.map((rule, index) => {
            const selectedProfile = profiles.find((p) => p.id === rule.profile_id);
            return (
              <div
                key={rule.id}
                className="space-y-3 rounded-lg border border-border/50 bg-muted/10 p-3.5"
              >
                {/* Rule header: agent selector, enabled switch, remove */}
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex min-w-0 flex-1 items-center gap-2">
                    <Icon
                      icon={Robot01Icon}
                      className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                      aria-hidden="true"
                    />
                    <div className="min-w-[160px] max-w-[260px] flex-1">
                      <Select
                        disabled={disabled}
                        value={rule.profile_id || "__none__"}
                        onValueChange={(val) =>
                          handlePatchRule(rule.id, {
                            profile_id: val === "__none__" ? "" : val,
                          })
                        }
                      >
                        <SelectTrigger
                          aria-label={`Agent profile for rule ${index + 1}`}
                          className="h-8 border-border/60 bg-background px-2.5 text-xs shadow-none"
                        >
                          <SelectValue placeholder="Select an agent…">
                            {selectedProfile ? (
                              <FadeText>{selectedProfile.label}</FadeText>
                            ) : (
                              <span className="text-muted-foreground">Select an agent…</span>
                            )}
                          </SelectValue>
                        </SelectTrigger>
                        <SelectContent>
                          {profiles.length === 0 ? (
                            <SelectItem value="__none__" disabled>
                              No agents available
                            </SelectItem>
                          ) : (
                            profiles.map((p) => (
                              <SelectItem key={p.id} value={p.id} className="text-xs">
                                {p.label}
                              </SelectItem>
                            ))
                          )}
                        </SelectContent>
                      </Select>
                    </div>
                  </div>

                  <div className="flex shrink-0 items-center gap-2">
                    <button
                      type="button"
                      role="switch"
                      aria-checked={rule.enabled}
                      aria-label={rule.enabled ? "Disable rule" : "Enable rule"}
                      disabled={disabled}
                      onClick={() => handlePatchRule(rule.id, { enabled: !rule.enabled })}
                      className="inline-flex items-center gap-1.5 rounded-md px-2 py-1 text-xs text-muted-foreground transition-colors hover:bg-accent/50 hover:text-foreground"
                    >
                      <span
                        className={`size-1.5 rounded-full ${
                          rule.enabled ? "bg-emerald-500" : "bg-muted-foreground/45"
                        }`}
                        aria-hidden="true"
                      />
                      <span>{rule.enabled ? "Enabled" : "Disabled"}</span>
                    </button>

                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      disabled={disabled}
                      aria-label={`Remove rule ${index + 1}`}
                      title="Remove rule"
                      onClick={() => handleRemoveRule(rule.id)}
                      className="size-7 text-muted-foreground hover:text-destructive"
                    >
                      <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                    </Button>
                  </div>
                </div>

                {/* Trigger & Execution Mode */}
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div className="space-y-1">
                    <label className="block text-xs text-muted-foreground">Trigger</label>
                    <Select
                      disabled={disabled}
                      value={rule.trigger}
                      onValueChange={(val) =>
                        handlePatchRule(rule.id, {
                          trigger: val as ColumnWorkflowRule["trigger"],
                        })
                      }
                    >
                      <SelectTrigger className="h-8 border-border/60 bg-background px-2.5 text-xs shadow-none">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        {TRIGGER_OPTIONS.map((opt) => (
                          <SelectItem key={opt.value} value={opt.value} className="text-xs">
                            {opt.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>

                  <div className="space-y-1">
                    <label className="block text-xs text-muted-foreground">Execution mode</label>
                    <Select
                      disabled={disabled}
                      value={rule.execution_mode}
                      onValueChange={(val) =>
                        handlePatchRule(rule.id, {
                          execution_mode: val as ColumnWorkflowRule["execution_mode"],
                        })
                      }
                    >
                      <SelectTrigger className="h-8 border-border/60 bg-background px-2.5 text-xs shadow-none">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        {EXECUTION_MODE_OPTIONS.map((opt) => (
                          <SelectItem key={opt.value} value={opt.value} className="text-xs">
                            {opt.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>

                  <div className="space-y-1">
                    <label className="block text-xs text-muted-foreground">
                      Only when moved from
                    </label>
                    <Select
                      disabled={disabled}
                      value={rule.condition_source_status || ANY_SOURCE_VALUE}
                      onValueChange={(val) =>
                        handlePatchRule(rule.id, {
                          condition_source_status: val === ANY_SOURCE_VALUE ? "" : val,
                        })
                      }
                    >
                      <SelectTrigger className="h-8 border-border/60 bg-background px-2.5 text-xs shadow-none">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value={ANY_SOURCE_VALUE} className="text-xs">
                          Any column
                        </SelectItem>
                        {sourceColumnOptions.map((c) => (
                          <SelectItem key={c.slug} value={c.slug} className="text-xs">
                            {c.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>

                  <div className="space-y-1">
                    <label className="block text-xs text-muted-foreground">
                      Target column on completion
                    </label>
                    <Select
                      disabled={disabled}
                      value={rule.auto_move_to_status || SELF_DIRECTED_TARGET_VALUE}
                      onValueChange={(val) =>
                        handlePatchRule(rule.id, {
                          auto_move_to_status: val === SELF_DIRECTED_TARGET_VALUE ? "" : val,
                        })
                      }
                    >
                      <SelectTrigger className="h-8 border-border/60 bg-background px-2.5 text-xs shadow-none">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value={SELF_DIRECTED_TARGET_VALUE} className="text-xs">
                          Agent decides (self-directed)
                        </SelectItem>
                        {columns.map((c) => (
                          <SelectItem key={c.slug} value={c.slug} className="text-xs">
                            {c.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                </div>

                {/* Conditionals: unassigned only & title contains */}
                <div className="grid grid-cols-1 items-center gap-3 sm:grid-cols-2">
                  <label className="inline-flex cursor-pointer items-center gap-2 text-xs text-foreground">
                    <input
                      type="checkbox"
                      disabled={disabled}
                      checked={rule.condition_unassigned_only}
                      onChange={(e) =>
                        handlePatchRule(rule.id, {
                          condition_unassigned_only: e.target.checked,
                        })
                      }
                      className="size-3.5 rounded border-border accent-foreground outline-none shadow-none"
                    />
                    <span>Only when unassigned</span>
                  </label>

                  <div className="space-y-1">
                    <label className="block text-xs text-muted-foreground">
                      Title contains (optional)
                    </label>
                    <input
                      type="text"
                      disabled={disabled}
                      value={rule.condition_title_contains}
                      onChange={(e) =>
                        handlePatchRule(rule.id, {
                          condition_title_contains: e.target.value,
                        })
                      }
                      placeholder="e.g. [bug] or release"
                      className="h-8 w-full rounded-md border border-border/60 bg-background px-2.5 text-xs text-foreground placeholder:text-muted-foreground/60 shadow-none outline-none"
                    />
                  </div>
                </div>

                {/* Custom instructions */}
                <div className="space-y-1">
                  <label className="block text-xs text-muted-foreground">
                    Custom instructions (optional)
                  </label>
                  <CompactMarkdownEditor
                    docKey={`workflow-rule:${currentColumnSlug ?? "col"}:${rule.id}`}
                    value={rule.instructions}
                    editable={!disabled}
                    onChange={(md) =>
                      handlePatchRule(rule.id, {
                        instructions: md,
                      })
                    }
                    placeholder="Additional guidance for the agent when this rule triggers… (type '/' for formatting)"
                    ariaLabel={`Custom instructions for rule ${index + 1}`}
                    minHeightClassName="min-h-[52px]"
                    className="rounded-md border border-border/60 bg-background px-2.5 py-2 text-xs leading-relaxed text-foreground"
                  />
                </div>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

interface ColumnDialogDraft {
  label: string;
  color: string;
  description: string;
  rules: ColumnWorkflowRule[];
}

function buildDraftFromColumn(col: BoardStatusWithWorkflow): ColumnDialogDraft {
  return {
    label: col.label || col.slug,
    color: col.color || "muted",
    description: col.description ?? "",
    rules: initialRulesFromBoardStatus(col),
  };
}

export function ColumnWorkflowDialog({
  open,
  onOpenChange,
  boardId = null,
  channelId = null,
  projectId: _projectId = null,
  column,
  allColumns,
  profiles,
  onSaved,
  onOpenBoardSettings,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  boardId?: string | null;
  channelId?: string | null;
  projectId?: string | null;
  column: BoardStatusWithWorkflow | null;
  allColumns: readonly { slug: string; label: string }[];
  profiles: WorkProfile[];
  onSaved: (updated: BoardStatus[]) => void;
  onOpenBoardSettings: (columnSlug?: string) => void;
}) {
  const [draft, setDraft] = useState<ColumnDialogDraft>(() =>
    column
      ? buildDraftFromColumn(column)
      : { label: "", color: "muted", description: "", rules: [] },
  );
  const [savedDraft, setSavedDraft] = useState<ColumnDialogDraft>(draft);
  const [saving, setSaving] = useState(false);

  const isDirty = useMemo(
    () => JSON.stringify(draft) !== JSON.stringify(savedDraft),
    [draft, savedDraft],
  );
  const isDirtyRef = useRef(false);
  isDirtyRef.current = isDirty;
  const lastHydratedKeyRef = useRef<string | null>(null);
  const columnRef = useRef(column);
  columnRef.current = column;

  // Hydrate initial draft keyed on (open, column?.slug) and guard with
  // isDirtyRef so background WS tasksRevision updates never clobber unsaved edits.
  const columnSlug = column?.slug ?? null;
  useEffect(() => {
    if (!open || !columnSlug || !columnRef.current) {
      if (!open) lastHydratedKeyRef.current = null;
      return;
    }
    const key = `${boardId ?? channelId ?? ""}:${columnSlug}`;
    const keyChanged = lastHydratedKeyRef.current !== key;
    if (!keyChanged && isDirtyRef.current) return;
    lastHydratedKeyRef.current = key;
    const initial = buildDraftFromColumn(columnRef.current);
    setDraft(initial);
    setSavedDraft(initial);
  }, [open, boardId, channelId, columnSlug, column]);

  const handleRevert = useCallback(() => {
    setDraft(savedDraft);
  }, [savedDraft]);

  const handleSave = useCallback(async () => {
    if (!column || saving) return;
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
      const payload: UpsertBoardStatusWithWorkflow = {
        slug: column.slug,
        label: trimmedLabel,
        color: draft.color || "muted",
        position: column.position,
        description: draft.description.trim(),
        workflow_rules: draft.rules,
        listener_profile_ids: syncListenerProfileIds(draft.rules),
      };
      let updated: BoardStatus[];
      if (boardId) {
        await upsertBoardStatusByBoard(
          boardId,
          column.slug,
          payload as UpsertBoardStatusRequest,
        );
        updated = await listBoardStatusesByBoard(boardId);
      } else if (channelId) {
        updated = await upsertBoardStatus(
          channelId,
          payload as UpsertBoardStatusRequest,
        );
      } else {
        return;
      }
      onSaved(updated);
      setSavedDraft(draft);
      toast.success(`Saved workflow for ${trimmedLabel}.`);
      onOpenChange(false);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save column workflow.");
    } finally {
      setSaving(false);
    }
  }, [boardId, channelId, column, draft, onOpenChange, onSaved, saving]);

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.code === "KeyS") {
        e.preventDefault();
        if (isDirty && !saving && draft.label.trim()) {
          void handleSave();
        }
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, isDirty, saving, draft.label, handleSave]);

  if (!column) return null;

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="flex max-h-[85dvh] max-w-2xl flex-col gap-0 overflow-hidden p-0">
        <DialogHeader className="shrink-0 border-b border-border/50 px-6 py-4 pr-12">
          <DialogTitle className="text-base font-semibold text-foreground">
            Column Workflow
          </DialogTitle>
          <DialogDescription className="text-xs text-muted-foreground">
            Configure column details and automated agent rules for{" "}
            <span className="font-medium text-foreground">{column.label}</span>.
          </DialogDescription>
        </DialogHeader>

        <div
          data-scrollable
          className="min-h-0 flex-1 space-y-5 overflow-y-auto overscroll-none px-6 py-5"
        >
          {/* Column name */}
          <div className="space-y-1.5">
            <label className="block text-xs text-muted-foreground">Column name</label>
            <AutoGrowTextarea
              rows={1}
              value={draft.label}
              disabled={saving}
              onKeyDown={(e) => {
                if (e.key === "Enter") e.preventDefault();
              }}
              onChange={(e) =>
                setDraft((prev) => ({
                  ...prev,
                  label: e.target.value.replace(/\r?\n/g, " "),
                }))
              }
              placeholder="Column name"
              aria-label="Column name"
              className="rounded-md border border-border/60 bg-background px-2.5 py-1.5 text-sm font-medium text-foreground placeholder:text-muted-foreground/50"
            />
          </div>

          {/* Color picker */}
          <div className="space-y-1.5">
            <label className="block text-xs text-muted-foreground">Color</label>
            <ColumnColorPicker
              value={draft.color}
              disabled={saving}
              onChange={(color) => setDraft((prev) => ({ ...prev, color }))}
            />
          </div>

          {/* Description */}
          <div className="space-y-1.5">
            <label className="block text-xs text-muted-foreground">
              Description (optional)
            </label>
            <AutoGrowTextarea
              rows={2}
              value={draft.description}
              disabled={saving}
              onChange={(e) =>
                setDraft((prev) => ({ ...prev, description: e.target.value }))
              }
              placeholder="Describe what belongs in this column or when tasks should move here…"
              aria-label="Column description"
              className="min-h-[52px] rounded-md border border-border/60 bg-background px-2.5 py-2 text-xs leading-relaxed text-foreground placeholder:text-muted-foreground/60"
            />
          </div>

          <div className="h-px bg-border/50" />

          {/* Agent Workflow Rules */}
          <ColumnWorkflowRulesEditor
            rules={draft.rules}
            onChange={(rules) => setDraft((prev) => ({ ...prev, rules }))}
            profiles={profiles}
            columns={allColumns}
            currentColumnSlug={column.slug}
            disabled={saving}
          />
        </div>

        {/* Footer */}
        <div className="flex shrink-0 items-center justify-between gap-3 border-t border-border/50 px-6 py-3.5">
          <button
            type="button"
            onClick={() => {
              onOpenChange(false);
              onOpenBoardSettings(column.slug);
            }}
            className="inline-flex items-center gap-1 text-xs text-muted-foreground transition-colors hover:text-foreground"
          >
            <span>Open Board Settings</span>
            <Icon icon={ArrowRight01Icon} className="size-3.5" aria-hidden="true" />
          </button>

          <div className="flex items-center gap-2">
            {saving && (
              <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
                <Spinner className="size-3" />
                Saving…
              </span>
            )}
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={!isDirty || saving}
              onClick={handleRevert}
              className="h-7 px-2.5 text-xs text-muted-foreground hover:text-foreground"
            >
              Revert
            </Button>
            <Button
              type="button"
              size="sm"
              disabled={!isDirty || saving || !draft.label.trim()}
              onClick={() => void handleSave()}
              className="h-7 px-3 text-xs"
            >
              Save
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}
