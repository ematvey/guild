// Swarm detail / create editor panel rendered inside `AgentsWorkspacePage`.
// Matches Guild's modern Work UI standard (`DESIGN.md` / `docs/work-ui.md`):
// - Shared 44px TOP_ROW toolbar with breadcrumb + chevron action menu
// - Explicit Save / Revert + Cmd/Ctrl+S (never silently autosaves)
// - Borderless document-style main canvas (auto-growing Name, Description,
//   Swarm Lead selector, Participants list, and Coordination Instructions)
// - Drag-resizable right-hand Properties inspector rail (Slug, Lead, Participants, Turn budget).

import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type MouseEvent as ReactMouseEvent,
} from "react";
import {
  Add01Icon,
  ArrowDown01Icon,
  Cancel01Icon,
  Delete02Icon,
  Robot01Icon,
  Tick02Icon,
  UserGroupIcon,
} from "@hugeicons/core-free-icons";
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
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import { HarnessIcon, formatHarnessName } from "../../components/HarnessIcon";
import { trackDrag } from "../../lib/drag";
import { listTeamExecutors, type HarnessHealthInfo, type TeamExecutor } from "../../lib/api/executors";
import {
  setSyncedTeamExecutors,
  useSyncedTeamExecutors,
} from "../../lib/workspace-sync-store";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import {
  createSwarm,
  deleteSwarm,
  updateSwarm,
  type AgentSwarm,
  type SwarmProfileSummary,
} from "../../lib/api/swarms";
import type { ProfileRow } from "../org/runtime/runtime-api";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";

const SWARM_INSPECTOR_WIDTH_KEY = "guild:swarm-inspector-width";
const DEFAULT_INSPECTOR_WIDTH = 288;
const MIN_INSPECTOR_WIDTH = 240;
const MAX_INSPECTOR_WIDTH = 440;
const DEFAULT_MAX_TURNS = 30;

function readInspectorWidth(): number {
  try {
    const raw = Number(localStorage.getItem(SWARM_INSPECTOR_WIDTH_KEY));
    if (Number.isFinite(raw) && raw >= MIN_INSPECTOR_WIDTH && raw <= MAX_INSPECTOR_WIDTH) {
      return raw;
    }
  } catch {
    /* ignore storage errors */
  }
  return DEFAULT_INSPECTOR_WIDTH;
}

function slugify(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^[^a-z0-9]+|-+$/g, "")
    .slice(0, 64);
}

interface SwarmDraft {
  label: string;
  slug: string;
  description: string;
  lead_profile_id: string | null;
  participant_profile_ids: string[];
  instructions: string;
  max_turns: number;
  machine_pool: string;
}

function emptySwarmDraft(defaultLeadProfileId: string | null = null): SwarmDraft {
  return {
    label: "",
    slug: "",
    description: "",
    lead_profile_id: defaultLeadProfileId,
    participant_profile_ids: [],
    instructions: "",
    max_turns: DEFAULT_MAX_TURNS,
    machine_pool: "",
  };
}

function draftFromSwarm(s: AgentSwarm): SwarmDraft {
  return {
    label: s.label ?? "",
    slug: s.slug ?? "",
    description: s.description ?? "",
    lead_profile_id: s.lead_profile_id ?? null,
    participant_profile_ids: Array.isArray(s.participant_profile_ids)
      ? [...s.participant_profile_ids]
      : [],
    instructions: s.instructions ?? "",
    max_turns:
      typeof s.max_turns === "number" && Number.isFinite(s.max_turns) && s.max_turns > 0
        ? s.max_turns
        : DEFAULT_MAX_TURNS,
    machine_pool: s.machine_pool ?? "",
  };
}

function formatSwarmHarnessReason(h: HarnessHealthInfo): string {
  switch (h.status) {
    case "expired":
      return "auth expired";
    case "rate_limited":
      return "rate limited";
    case "out_of_usage":
      return "out of usage";
    case "unavailable":
      return "not available";
    default:
      return h.error || h.status || "unhealthy";
  }
}

function findSwarmExecutor(executors: TeamExecutor[], poolKey: string): TeamExecutor | null {
  const key = poolKey.trim().toLowerCase();
  if (!key) return null;
  return (
    executors.find(
      (ex) =>
        ex.machine_id.toLowerCase() === key ||
        (ex.pool && ex.pool.toLowerCase() === key) ||
        (ex.label && ex.label.toLowerCase() === key) ||
        (ex.device_name && ex.device_name.toLowerCase() === key),
    ) ?? null
  );
}

interface DisplayAgent {
  id: string;
  slug: string;
  label: string;
  roleSummary: string;
  runtimeKind: string;
  harness: string;
  modelRoute: string;
}

function toDisplayAgentFromProfile(p: ProfileRow): DisplayAgent {
  return {
    id: p.id,
    slug: p.slug,
    label: p.label,
    roleSummary: p.description ?? "",
    runtimeKind: p.runtime_kind ?? "guild",
    harness: p.external_harness ?? "",
    modelRoute: p.model_route ?? "",
  };
}

function toDisplayAgentFromSummary(s: SwarmProfileSummary): DisplayAgent {
  return {
    id: s.id,
    slug: s.slug,
    label: s.label,
    roleSummary: s.role_summary ?? "",
    runtimeKind: s.runtime_kind ?? "guild",
    harness: s.harness ?? "",
    modelRoute: s.model_route ?? "",
  };
}

function formatAgentRuntimeMeta(
  agent: Pick<DisplayAgent, "runtimeKind" | "harness" | "modelRoute">,
): string {
  const parts: string[] = [];
  if (agent.runtimeKind === "external_harness" && agent.harness) {
    parts.push(formatHarnessName(agent.harness));
  }
  if (agent.modelRoute) {
    parts.push(agent.modelRoute);
  }
  return parts.join(" · ");
}

function AgentGlyph({
  agent,
  className = "size-3.5 shrink-0",
}: {
  agent: Pick<DisplayAgent, "runtimeKind" | "harness">;
  className?: string;
}) {
  if (agent.runtimeKind === "external_harness" && agent.harness) {
    return <HarnessIcon harness={agent.harness} className={className} />;
  }
  return (
    <Icon
      icon={Robot01Icon}
      className={`${className} text-blue-500 dark:text-blue-400`}
      aria-hidden="true"
    />
  );
}

function PropertyRow({
  label,
  title,
  children,
}: {
  label: string;
  title?: string;
  children: React.ReactNode;
}) {
  return (
    <div className="grid grid-cols-[96px_1fr] items-center gap-2 py-1 text-sm">
      <span title={title} className="text-xs text-muted-foreground">
        {label}
      </span>
      <div className="min-w-0">{children}</div>
    </div>
  );
}

export function SwarmEditorPanel({
  swarm,
  isCreating,
  profiles,
  isAdmin,
  onBack,
  onOpenAgent,
  onSaved,
  onDeleted,
}: {
  swarm: AgentSwarm | null;
  isCreating: boolean;
  profiles: ProfileRow[];
  isAdmin: boolean;
  onBack: () => void;
  onOpenAgent?: (agentId: string) => void;
  onSaved: (saved: AgentSwarm) => void;
  onDeleted: (deletedId: string) => void;
}) {
  const defaultLeadProfileId = profiles[0]?.id ?? null;
  const [draft, setDraft] = useState<SwarmDraft>(() =>
    isCreating || !swarm ? emptySwarmDraft(defaultLeadProfileId) : draftFromSwarm(swarm),
  );
  const [savedDraft, setSavedDraft] = useState<SwarmDraft>(() =>
    isCreating || !swarm ? emptySwarmDraft(defaultLeadProfileId) : draftFromSwarm(swarm),
  );
  const [slugTouched, setSlugTouched] = useState(!isCreating);
  const [saving, setSaving] = useState(false);
  const savingRef = useRef(saving);
  useEffect(() => {
    savingRef.current = saving;
  }, [saving]);
  const [deleting, setDeleting] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const syncedExecutors = useSyncedTeamExecutors();
  const [executors, setExecutors] = useState<TeamExecutor[]>(() => syncedExecutors ?? []);
  const [executorsLoaded, setExecutorsLoaded] = useState(() => syncedExecutors !== null);

  useEffect(() => {
    if (!isAdmin) return;
    if (syncedExecutors !== null) {
      setExecutors(syncedExecutors);
      setExecutorsLoaded(true);
      return;
    }
    let cancelled = false;
    void listTeamExecutors()
      .then((rows) => {
        if (!cancelled) {
          const list = rows ?? [];
          setSyncedTeamExecutors(list);
          setExecutors(list);
        }
      })
      .catch(() => {
        /* ignore */
      })
      .finally(() => {
        if (!cancelled) setExecutorsLoaded(true);
      });
    return () => {
      cancelled = true;
    };
  }, [isAdmin, syncedExecutors]);

  const labelRef = useRef<HTMLTextAreaElement | null>(null);
  const descriptionRef = useRef<HTMLTextAreaElement | null>(null);

  const [inspectorWidth, setInspectorWidth] = useState<number>(readInspectorWidth);
  const [resizingInspector, setResizingInspector] = useState(false);

  const startInspectorResize = useCallback(
    (e: ReactMouseEvent) => {
      e.preventDefault();
      const startX = e.clientX;
      const startW = inspectorWidth;
      setResizingInspector(true);
      trackDrag(
        (x) => {
          const next = Math.max(
            MIN_INSPECTOR_WIDTH,
            Math.min(MAX_INSPECTOR_WIDTH, startW - (x - startX)),
          );
          setInspectorWidth(next);
        },
        () => {
          setResizingInspector(false);
          setInspectorWidth((w) => {
            try {
              localStorage.setItem(SWARM_INSPECTOR_WIDTH_KEY, String(Math.round(w)));
            } catch {
              /* ignore */
            }
            return w;
          });
        },
      );
    },
    [inspectorWidth],
  );

  const isDirty = useMemo(
    () => JSON.stringify(draft) !== JSON.stringify(savedDraft),
    [draft, savedDraft],
  );
  const isDirtyRef = useRef(isDirty);
  isDirtyRef.current = isDirty;
  const loadedSwarmKeyRef = useRef<string | null>(null);

  useEffect(() => {
    const nextKey = isCreating ? "__new__" : (swarm?.id ?? null);
    const switchedSwarm = loadedSwarmKeyRef.current !== nextKey;

    if (switchedSwarm) {
      setDeleteDialogOpen(false);
    }

    if (isCreating) {
      if (!switchedSwarm && isDirtyRef.current) return;
      loadedSwarmKeyRef.current = nextKey;
      const fresh = emptySwarmDraft(profiles[0]?.id ?? null);
      setDraft(fresh);
      setSavedDraft(fresh);
      setSlugTouched(false);
    } else if (swarm) {
      if (!switchedSwarm && isDirtyRef.current) return;
      loadedSwarmKeyRef.current = nextKey;
      const loaded = draftFromSwarm(swarm);
      setDraft(loaded);
      setSavedDraft(loaded);
      setSlugTouched(true);
    } else {
      loadedSwarmKeyRef.current = null;
    }
  }, [isCreating, swarm?.id, swarm?.updated_at]);

  useEffect(() => {
    if (!isCreating || profiles.length === 0) return;
    const firstId = profiles[0].id;
    setDraft((prev) => (prev.lead_profile_id ? prev : { ...prev, lead_profile_id: firstId }));
    setSavedDraft((prev) =>
      prev.lead_profile_id ? prev : { ...prev, lead_profile_id: firstId },
    );
  }, [isCreating, profiles]);

  useLayoutEffect(() => {
    const el = labelRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${el.scrollHeight}px`;
  }, [draft.label, swarm?.id, isCreating]);

  useLayoutEffect(() => {
    const el = descriptionRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${el.scrollHeight}px`;
  }, [draft.description, swarm?.id, isCreating]);

  const agentLookup = useMemo(() => {
    const map = new Map<string, DisplayAgent>();
    if (swarm?.lead_profile) {
      map.set(swarm.lead_profile.id, toDisplayAgentFromSummary(swarm.lead_profile));
    }
    for (const p of swarm?.participants ?? []) {
      map.set(p.id, toDisplayAgentFromSummary(p));
    }
    for (const p of profiles) {
      map.set(p.id, toDisplayAgentFromProfile(p));
    }
    return map;
  }, [profiles, swarm]);

  const allAgents = useMemo(
    () => profiles.map(toDisplayAgentFromProfile),
    [profiles],
  );

  const selectedLead = useMemo(
    () => (draft.lead_profile_id ? agentLookup.get(draft.lead_profile_id) ?? null : null),
    [draft.lead_profile_id, agentLookup],
  );

  const selectedParticipants = useMemo(
    () =>
      draft.participant_profile_ids
        .map((id) => agentLookup.get(id))
        .filter((a): a is DisplayAgent => Boolean(a)),
    [draft.participant_profile_ids, agentLookup],
  );

  const availableParticipants = useMemo(() => {
    const chosen = new Set(draft.participant_profile_ids);
    return allAgents.filter((a) => !chosen.has(a.id));
  }, [allAgents, draft.participant_profile_ids]);

  const selectedExecutor = useMemo(
    () => findSwarmExecutor(executors, draft.machine_pool),
    [executors, draft.machine_pool],
  );

  const selectedMachineLabel = draft.machine_pool.trim()
    ? selectedExecutor?.label || selectedExecutor?.device_name || draft.machine_pool
    : "Any compatible machine";

  const incompatibleMembers = useMemo(() => {
    if (!draft.machine_pool.trim() || !executorsLoaded) return [];

    const seen = new Set<string>();
    const members: DisplayAgent[] = [];
    if (selectedLead) {
      seen.add(selectedLead.id);
      members.push(selectedLead);
    }
    for (const p of selectedParticipants) {
      if (seen.has(p.id)) continue;
      seen.add(p.id);
      members.push(p);
    }

    const issues: { agent: DisplayAgent; reason: string }[] = [];
    for (const agent of members) {
      if (agent.runtimeKind !== "external_harness") continue;
      if (!selectedExecutor) {
        issues.push({ agent, reason: "machine not found" });
        continue;
      }
      if (!selectedExecutor.online) {
        issues.push({ agent, reason: "machine offline" });
        continue;
      }
      const harnessName = agent.harness.trim();
      if (!harnessName) {
        issues.push({ agent, reason: "no harness configured" });
        continue;
      }
      const displayHarness = formatHarnessName(harnessName);
      const harnesses = selectedExecutor.harnesses ?? selectedExecutor.harness_status ?? [];
      const harnessInfo = harnesses.find(
        (h) => h.harness.toLowerCase() === harnessName.toLowerCase(),
      );
      if (!harnessInfo || harnessInfo.installed === false || harnessInfo.status === "unavailable") {
        issues.push({ agent, reason: `${displayHarness} not available` });
      } else if (harnessInfo.status !== "healthy") {
        issues.push({
          agent,
          reason: `${displayHarness} ${formatSwarmHarnessReason(harnessInfo)}`,
        });
      } else if ((harnessInfo.models?.length ?? 0) === 0) {
        issues.push({ agent, reason: `${displayHarness} has no models` });
      }
    }
    return issues;
  }, [draft.machine_pool, executorsLoaded, selectedLead, selectedParticipants, selectedExecutor]);

  const handleRevert = useCallback(() => {
    setDraft(savedDraft);
  }, [savedDraft]);

  const persistDraft = useCallback(
    async (nextDraft: SwarmDraft) => {
      if (!isAdmin || savingRef.current) return;
      const label = nextDraft.label.trim();
      const slug = (nextDraft.slug.trim() || slugify(label)).trim();
      if (!label) {
        toast.error("Swarm name is required.");
        return;
      }
      if (!nextDraft.lead_profile_id) {
        toast.error("A Swarm Lead is required.");
        return;
      }
      const normalizedTurns =
        Number.isFinite(nextDraft.max_turns) && nextDraft.max_turns > 0
          ? Math.round(nextDraft.max_turns)
          : DEFAULT_MAX_TURNS;

      savingRef.current = true;
      setSaving(true);
      try {
        if (isCreating) {
          const created = await createSwarm({
            label,
            slug: slug || undefined,
            description: nextDraft.description.trim(),
            lead_profile_id: nextDraft.lead_profile_id,
            participant_profile_ids: nextDraft.participant_profile_ids,
            instructions: nextDraft.instructions,
            max_turns: normalizedTurns,
            machine_pool: nextDraft.machine_pool.trim(),
          });
          const committed = draftFromSwarm(created);
          setDraft(committed);
          setSavedDraft(committed);
          toast.success(`Created ${created.label}.`);
          onSaved(created);
        } else if (swarm) {
          const updated = await updateSwarm(swarm.id, {
            label,
            description: nextDraft.description.trim(),
            lead_profile_id: nextDraft.lead_profile_id,
            participant_profile_ids: nextDraft.participant_profile_ids,
            instructions: nextDraft.instructions,
            max_turns: normalizedTurns,
            machine_pool: nextDraft.machine_pool.trim(),
          });
          const committed = draftFromSwarm(updated);
          setDraft(committed);
          setSavedDraft(committed);
          toast.success("Saved.");
          onSaved(updated);
        }
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not save swarm.");
      } finally {
        savingRef.current = false;
        setSaving(false);
      }
    },
    [isAdmin, isCreating, swarm, onSaved],
  );

  useEffect(() => {
    if (!isAdmin) return;
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.code === "KeyS") {
        e.preventDefault();
        if (!savingRef.current && (isCreating || isDirty)) {
          void persistDraft(draft);
        }
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [isAdmin, isCreating, isDirty, draft, persistDraft]);

  const handleConfirmDelete = async () => {
    if (!isAdmin || !swarm || deleting) return;
    setDeleting(true);
    try {
      await deleteSwarm(swarm.id);
      setDeleteDialogOpen(false);
      toast.success(`Deleted ${swarm.label}.`);
      onDeleted(swarm.id);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete swarm.");
    } finally {
      setDeleting(false);
    }
  };

  if (!isCreating && !swarm) {
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background">
        <header
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
        >
          <div className="flex min-w-0 items-center gap-1.5 text-sm">
            <MobileShellHeaderLeading />
            <button
              type="button"
              onClick={onBack}
              className="shrink-0 text-muted-foreground transition-colors hover:text-foreground"
            >
              Agents
            </button>
          </div>
        </header>
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center p-8 text-center">
          <p className="text-sm text-muted-foreground">Swarm not found.</p>
          <Button variant="ghost" size="sm" onClick={onBack} className="mt-2 text-xs">
            Back to Agents
          </Button>
        </div>
      </div>
    );
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      {/* Shared 44px TOP_ROW toolbar */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-1.5 text-sm">
          <MobileShellHeaderLeading />
          <button
            type="button"
            onClick={onBack}
            className="shrink-0 text-muted-foreground transition-colors hover:text-foreground"
          >
            Agents
          </button>
          <span className="text-muted-foreground/50">/</span>
          {!isCreating && swarm ? (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  className="flex min-w-0 items-center gap-1 rounded-md px-1 py-0.5 font-semibold text-foreground transition-colors hover:bg-accent/50"
                >
                  <FadeText className="min-w-0">{draft.label || swarm.label}</FadeText>
                  <Icon
                    icon={ArrowDown01Icon}
                    className="size-3.5 shrink-0 text-muted-foreground"
                    aria-hidden="true"
                  />
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="w-48">
                {isAdmin && (
                  <DropdownMenuItem
                    disabled={deleting}
                    className="text-destructive focus:text-destructive"
                    onSelect={() => setDeleteDialogOpen(true)}
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                    Delete swarm
                  </DropdownMenuItem>
                )}
              </DropdownMenuContent>
            </DropdownMenu>
          ) : (
            <span className="font-semibold text-foreground">New swarm</span>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {saving && (
            <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
              <Spinner className="size-3" />
              Saving…
            </span>
          )}
          {!saving && !isCreating && isDirty && isAdmin && (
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
                disabled={!draft.label.trim() || !draft.lead_profile_id}
                onClick={() => void persistDraft(draft)}
                className="h-7 px-3 text-xs"
              >
                Save changes
              </Button>
            </>
          )}
          {isCreating && isAdmin && (
            <>
              {isDirty && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={saving}
                  onClick={handleRevert}
                  className="h-7 px-2.5 text-xs text-muted-foreground hover:text-foreground"
                >
                  Revert
                </Button>
              )}
              <Button
                type="button"
                size="sm"
                disabled={saving || !draft.label.trim() || !draft.lead_profile_id}
                onClick={() => void persistDraft(draft)}
                className="h-7 px-3 text-xs"
              >
                Create swarm
              </Button>
            </>
          )}
        </div>
      </header>

      {/* Two-column document + drag-resizable properties inspector */}
      <div
        data-scrollable
        className="flex min-h-0 flex-1 flex-col overflow-y-auto overscroll-none lg:flex-row lg:overflow-hidden"
      >
        {/* Left: borderless document canvas */}
        <div
          data-scrollable
          className="px-6 py-7 lg:min-h-0 lg:flex-1 lg:overflow-y-auto lg:overscroll-none lg:px-10"
        >
          <div className="mx-auto max-w-3xl space-y-6">
            {/* Inline borderless title + description */}
            <div className="space-y-1.5">
              <textarea
                ref={labelRef}
                rows={1}
                value={draft.label}
                disabled={!isAdmin}
                onKeyDown={(e) => {
                  if (e.key === "Enter") e.preventDefault();
                }}
                onChange={(e) => {
                  const val = e.target.value.replace(/\r?\n/g, " ");
                  setDraft((prev) => ({
                    ...prev,
                    label: val,
                    ...(isCreating && !slugTouched ? { slug: slugify(val) } : {}),
                  }));
                }}
                placeholder="Swarm name"
                aria-label="Swarm name"
                className="w-full resize-none overflow-hidden border-0 bg-transparent text-lg font-semibold leading-snug text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
              />
              <textarea
                ref={descriptionRef}
                rows={1}
                value={draft.description}
                disabled={!isAdmin}
                onChange={(e) => {
                  setDraft((prev) => ({ ...prev, description: e.target.value }));
                }}
                placeholder="Describe when to assign tasks to this swarm…"
                aria-label="Swarm description"
                className="w-full resize-none overflow-hidden border-0 bg-transparent pt-1 text-sm leading-snug text-muted-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
              />
            </div>

            <div className="h-px bg-border/40" />

            {/* Swarm Lead selector */}
            <section className="space-y-2.5">
              <div className="space-y-0.5">
                <div className="text-xs font-medium text-muted-foreground">Swarm Lead</div>
                <p className="text-xs text-muted-foreground/75">
                  Task-specific sub-lead spawned per task to coordinate this swarm&apos;s workflow.
                </p>
              </div>

              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <button
                    type="button"
                    disabled={!isAdmin}
                    className="flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left transition-colors hover:bg-accent/40 disabled:cursor-default disabled:opacity-75 -mx-2.5"
                  >
                    {selectedLead ? (
                      <>
                        <AgentGlyph agent={selectedLead} className="size-4 shrink-0" />
                        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                          <div className="flex min-w-0 items-center gap-2">
                            <FadeText className="text-sm font-medium text-foreground">
                              {selectedLead.label}
                            </FadeText>
                            <span className="shrink-0 font-mono text-xs text-muted-foreground/70">
                              @{selectedLead.slug}
                            </span>
                          </div>
                          {(() => {
                            const runtimeMeta = formatAgentRuntimeMeta(selectedLead);
                            const line = [runtimeMeta, selectedLead.roleSummary]
                              .filter(Boolean)
                              .join(" · ");
                            if (!line) return null;
                            return (
                              <FadeText className="text-xs text-muted-foreground">{line}</FadeText>
                            );
                          })()}
                        </div>
                      </>
                    ) : (
                      <>
                        <Icon
                          icon={Robot01Icon}
                          className="size-4 shrink-0 text-muted-foreground/50"
                          aria-hidden="true"
                        />
                        <span className="flex-1 text-sm text-muted-foreground">
                          Select a Swarm Lead…
                        </span>
                      </>
                    )}
                    {isAdmin && (
                      <Icon
                        icon={ArrowDown01Icon}
                        className="size-3.5 shrink-0 text-muted-foreground"
                        aria-hidden="true"
                      />
                    )}
                  </button>
                </DropdownMenuTrigger>
                <DropdownMenuContent
                  data-scrollable
                  align="start"
                  className="max-h-72 w-80 overflow-y-auto overscroll-none"
                >
                  <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                    Choose Swarm Lead
                  </DropdownMenuLabel>
                  <DropdownMenuSeparator />
                  {allAgents.length === 0 ? (
                    <DropdownMenuItem disabled>No agents available</DropdownMenuItem>
                  ) : (
                    allAgents.map((agent) => {
                      const active = draft.lead_profile_id === agent.id;
                      const runtimeMeta = formatAgentRuntimeMeta(agent);
                      const subline = [runtimeMeta, agent.roleSummary].filter(Boolean).join(" · ");
                      return (
                        <DropdownMenuItem
                          key={agent.id}
                          onSelect={() =>
                            setDraft((prev) => ({ ...prev, lead_profile_id: agent.id }))
                          }
                        >
                          <AgentGlyph agent={agent} className="size-3.5 shrink-0" />
                          <div className="min-w-0 flex-1">
                            <div className="flex items-center gap-1.5">
                              <FadeText className="text-xs font-medium">{agent.label}</FadeText>
                              <span className="shrink-0 font-mono text-2xs text-muted-foreground/70">
                                @{agent.slug}
                              </span>
                            </div>
                            {subline && (
                              <FadeText className="text-2xs text-muted-foreground">
                                {subline}
                              </FadeText>
                            )}
                          </div>
                          {active && (
                            <Icon icon={Tick02Icon} className="size-3.5 shrink-0" aria-hidden="true" />
                          )}
                        </DropdownMenuItem>
                      );
                    })
                  )}
                </DropdownMenuContent>
              </DropdownMenu>
              {allAgents.length === 0 && (
                <p className="text-xs text-amber-600 dark:text-amber-400">
                  Create an agent first — every swarm requires a Swarm Lead.
                </p>
              )}
              {allAgents.length > 0 && !draft.lead_profile_id && (
                <p className="text-xs text-amber-600 dark:text-amber-400">
                  Select a Swarm Lead to save this swarm.
                </p>
              )}
            </section>

            <div className="h-px bg-border/40" />

            {/* Participants list + Add participant dropdown */}
            <section className="space-y-2.5">
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-center gap-2">
                  <span className="inline-flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
                    <Icon icon={UserGroupIcon} className="size-3.5" aria-hidden="true" />
                    Participants
                  </span>
                  <span className="text-xs text-muted-foreground/60 tabular-nums">
                    {selectedParticipants.length === 0
                      ? "None"
                      : `${selectedParticipants.length} ${
                          selectedParticipants.length === 1 ? "agent" : "agents"
                        }`}
                  </span>
                </div>

                {isAdmin && (
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                      >
                        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                        Add participant
                      </Button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent
                      data-scrollable
                      align="end"
                      className="max-h-72 w-80 overflow-y-auto overscroll-none"
                    >
                      <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                        Agents the Swarm Lead can spawn
                      </DropdownMenuLabel>
                      <DropdownMenuSeparator />
                      {availableParticipants.length === 0 ? (
                        <DropdownMenuItem disabled>
                          {allAgents.length === 0
                            ? "No agents available"
                            : "All agents already added"}
                        </DropdownMenuItem>
                      ) : (
                        availableParticipants.map((agent) => {
                          const runtimeMeta = formatAgentRuntimeMeta(agent);
                          const subline = [runtimeMeta, agent.roleSummary]
                            .filter(Boolean)
                            .join(" · ");
                          return (
                            <DropdownMenuItem
                              key={agent.id}
                              onSelect={() =>
                                setDraft((prev) =>
                                  prev.participant_profile_ids.includes(agent.id)
                                    ? prev
                                    : {
                                        ...prev,
                                        participant_profile_ids: [
                                          ...prev.participant_profile_ids,
                                          agent.id,
                                        ],
                                      },
                                )
                              }
                            >
                              <AgentGlyph agent={agent} className="size-3.5 shrink-0" />
                              <div className="min-w-0 flex-1">
                                <div className="flex items-center gap-1.5">
                                  <FadeText className="text-xs font-medium">{agent.label}</FadeText>
                                  <span className="shrink-0 font-mono text-2xs text-muted-foreground/70">
                                    @{agent.slug}
                                  </span>
                                </div>
                                {subline && (
                                  <FadeText className="text-2xs text-muted-foreground">
                                    {subline}
                                  </FadeText>
                                )}
                              </div>
                            </DropdownMenuItem>
                          );
                        })
                      )}
                    </DropdownMenuContent>
                  </DropdownMenu>
                )}
              </div>

              {selectedParticipants.length === 0 ? (
                <p className="py-1.5 text-xs text-muted-foreground/75">
                  Add agents that the Swarm Lead is authorized to spawn in any order or count.
                </p>
              ) : (
                <div className="divide-y divide-border/35">
                  {selectedParticipants.map((agent) => {
                    const runtimeMeta = formatAgentRuntimeMeta(agent);
                    const subline = [runtimeMeta, agent.roleSummary].filter(Boolean).join(" · ");
                    return (
                      <div
                        key={agent.id}
                        role={onOpenAgent ? "button" : undefined}
                        tabIndex={onOpenAgent ? 0 : undefined}
                        onClick={() => onOpenAgent?.(agent.id)}
                        onKeyDown={(e) => {
                          if (onOpenAgent && (e.key === "Enter" || e.key === " ")) {
                            e.preventDefault();
                            onOpenAgent(agent.id);
                          }
                        }}
                        className={`group flex items-center gap-2.5 py-2 -mx-2 px-2 rounded-md transition-colors hover:bg-accent/25 ${
                          onOpenAgent ? "cursor-pointer" : ""
                        }`}
                      >
                        <AgentGlyph agent={agent} className="size-3.5 shrink-0" />
                        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                          <div className="flex min-w-0 items-center gap-2">
                            <FadeText className="text-sm font-medium text-foreground">
                              {agent.label}
                            </FadeText>
                            <span className="shrink-0 font-mono text-xs text-muted-foreground/65">
                              @{agent.slug}
                            </span>
                          </div>
                          {subline && (
                            <FadeText className="text-xs text-muted-foreground">
                              {subline}
                            </FadeText>
                          )}
                        </div>
                        {isAdmin && (
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            aria-label={`Remove ${agent.label}`}
                            onClick={(e) => {
                              e.stopPropagation();
                              setDraft((prev) => ({
                                ...prev,
                                participant_profile_ids: prev.participant_profile_ids.filter(
                                  (id) => id !== agent.id,
                                ),
                              }));
                            }}
                            className="h-7 gap-1 px-2 text-xs text-muted-foreground opacity-70 transition-opacity hover:text-foreground group-hover:opacity-100"
                          >
                            <Icon icon={Cancel01Icon} className="size-3" aria-hidden="true" />
                            Remove
                          </Button>
                        )}
                      </div>
                    );
                  })}
                </div>
              )}
            </section>

            <div className="h-px bg-border/40" />

            {/* Coordination Instructions */}
            <section className="space-y-2">
              <div className="flex items-center justify-between">
                <span className="text-xs font-medium text-muted-foreground">
                  Coordination Instructions
                </span>
                <span className="text-xs text-muted-foreground/60">
                  Injected into Swarm Lead
                </span>
              </div>
              <CompactMarkdownEditor
                docKey={`swarm:${isCreating ? "new" : (swarm?.id ?? "unknown")}`}
                value={draft.instructions}
                editable={isAdmin}
                onChange={(md) => {
                  setDraft((prev) => ({ ...prev, instructions: md }));
                }}
                onSaveImmediate={(md) => {
                  if (!isAdmin) return;
                  const nextDraft = { ...draft, instructions: md };
                  setDraft(nextDraft);
                  if (isCreating || JSON.stringify(nextDraft) !== JSON.stringify(savedDraft)) {
                    void persistDraft(nextDraft);
                  }
                }}
                placeholder="Describe how the Swarm Lead should break down tasks, delegate to participants, review work, and report back… (type '/' for formatting)"
                ariaLabel="Coordination instructions"
                minHeightClassName="min-h-[10rem]"
              />
            </section>
          </div>
        </div>

        {/* Right: Drag-resizable Properties inspector rail */}
        <aside
          data-scrollable
          className={`relative shrink-0 border-t border-border/50 px-5 py-5 lg:min-h-0 lg:overflow-y-auto lg:overscroll-none lg:border-l lg:border-t-0 ${
            resizingInspector ? "select-none" : ""
          }`}
        >
          {/* Left-edge drag handle on desktop */}
          <div
            onMouseDown={startInspectorResize}
            title="Drag to resize"
            className="hidden lg:block absolute inset-y-0 -left-1 z-10 w-2 cursor-col-resize after:absolute after:inset-y-0 after:left-1 after:w-px hover:after:bg-ring"
          />
          <div
            className="space-y-4 lg:w-[var(--inspector-w)]"
            style={{ "--inspector-w": `${inspectorWidth - 40}px` } as React.CSSProperties}
          >
            <div className="space-y-0.5">
              <PropertyRow label="Slug" title="Unique swarm handle used for @mentions and routing">
                {isCreating ? (
                  <div className="flex items-center gap-0.5 rounded-md px-1.5 py-1 font-mono text-xs text-foreground hover:bg-accent/30">
                    <span className="text-muted-foreground/70">@</span>
                    <input
                      type="text"
                      value={draft.slug}
                      disabled={!isAdmin}
                      onChange={(e) => {
                        setSlugTouched(true);
                        setDraft((prev) => ({ ...prev, slug: slugify(e.target.value) }));
                      }}
                      placeholder="swarm-slug"
                      aria-label="Swarm slug"
                      className="min-w-0 flex-1 border-0 bg-transparent font-mono text-xs text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
                    />
                  </div>
                ) : (
                  <div className="px-1.5 py-1 font-mono text-xs text-muted-foreground">
                    <FadeText>@{draft.slug || swarm?.slug}</FadeText>
                  </div>
                )}
              </PropertyRow>

              <PropertyRow label="Lead">
                {selectedLead ? (
                  <button
                    type="button"
                    disabled={!onOpenAgent}
                    onClick={() => onOpenAgent?.(selectedLead.id)}
                    className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs transition-colors hover:bg-accent/50 disabled:pointer-events-none"
                  >
                    <AgentGlyph agent={selectedLead} className="size-3.5 shrink-0" />
                    <FadeText className="flex-1 text-foreground">{selectedLead.label}</FadeText>
                  </button>
                ) : (
                  <div className="px-1.5 py-1 text-xs text-muted-foreground">Unassigned</div>
                )}
              </PropertyRow>

              <PropertyRow label="Participants">
                <div className="px-1.5 py-1 text-xs text-foreground tabular-nums">
                  {selectedParticipants.length}
                </div>
              </PropertyRow>

              <PropertyRow
                label="Machine"
                title="Pin this swarm to a specific Team Machine or let Guild auto-route"
              >
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      {draft.machine_pool.trim() !== "" && selectedExecutor && (
                        <span
                          className={`size-1.5 shrink-0 rounded-full ${
                            selectedExecutor.online
                              ? incompatibleMembers.length > 0
                                ? "bg-amber-500"
                                : "bg-emerald-500"
                              : "bg-muted-foreground/40"
                          }`}
                        />
                      )}
                      <FadeText className="flex-1">{selectedMachineLabel}</FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent
                    data-scrollable
                    align="start"
                    className="max-h-72 w-64 overflow-y-auto overscroll-none"
                  >
                    <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                      Machine placement
                    </DropdownMenuLabel>
                    <DropdownMenuItem
                      onSelect={() => setDraft((prev) => ({ ...prev, machine_pool: "" }))}
                    >
                      <div className="min-w-0 flex-1">
                        <div className="text-xs font-medium">Any compatible machine</div>
                        <div className="text-2xs text-muted-foreground">
                          Auto-route to any online compatible machine
                        </div>
                      </div>
                      {draft.machine_pool.trim() === "" && (
                        <Icon icon={Tick02Icon} className="size-3.5 shrink-0" />
                      )}
                    </DropdownMenuItem>
                    <DropdownMenuSeparator />
                    {executors.length === 0 ? (
                      <DropdownMenuItem disabled>No Team Machines enrolled</DropdownMenuItem>
                    ) : (
                      executors.map((ex) => {
                        const exKey = ex.pool || ex.machine_id;
                        const exName = ex.label || ex.device_name || ex.machine_id;
                        const isSelected =
                          draft.machine_pool.trim() !== "" &&
                          selectedExecutor?.machine_id === ex.machine_id;
                        return (
                          <DropdownMenuItem
                            key={ex.machine_id}
                            onSelect={() =>
                              setDraft((prev) => ({ ...prev, machine_pool: exKey }))
                            }
                          >
                            <span
                              className={`size-1.5 shrink-0 rounded-full ${
                                ex.online ? "bg-emerald-500" : "bg-muted-foreground/40"
                              }`}
                            />
                            <div className="min-w-0 flex-1">
                              <FadeText className="text-xs font-medium">{exName}</FadeText>
                              <div className="text-2xs text-muted-foreground">
                                {ex.online ? "Online" : "Offline"}
                              </div>
                            </div>
                            {isSelected && <Icon icon={Tick02Icon} className="size-3.5 shrink-0" />}
                          </DropdownMenuItem>
                        );
                      })
                    )}
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>

              {incompatibleMembers.length > 0 && (
                <div
                  role="status"
                  className="space-y-1 px-1.5 py-1.5 text-2xs text-amber-600 dark:text-amber-400"
                >
                  <div className="flex items-center gap-1.5 font-medium">
                    <span
                      className="size-1.5 shrink-0 rounded-full bg-amber-500"
                      aria-hidden="true"
                    />
                    <span>Incompatible with {selectedMachineLabel}</span>
                  </div>
                  <ul className="space-y-0.5 pl-3 text-muted-foreground">
                    {incompatibleMembers.map(({ agent, reason }) => (
                      <li key={agent.id}>
                        <span className="font-medium text-foreground/85">{agent.label}</span>
                        {" · "}
                        <span>{reason}</span>
                      </li>
                    ))}
                  </ul>
                </div>
              )}

              <PropertyRow
                label="Turn budget"
                title="Maximum coordination turns the Swarm Lead may take on a single task"
              >
                <div className="flex items-center gap-1.5 rounded-md px-1.5 py-1 hover:bg-accent/30">
                  <input
                    type="number"
                    min={1}
                    max={500}
                    step={1}
                    value={draft.max_turns}
                    disabled={!isAdmin}
                    onChange={(e) => {
                      const raw = e.target.value;
                      if (raw === "") {
                        setDraft((prev) => ({ ...prev, max_turns: 0 }));
                        return;
                      }
                      const parsed = Number.parseInt(raw, 10);
                      if (Number.isFinite(parsed)) {
                        setDraft((prev) => ({
                          ...prev,
                          max_turns: Math.max(1, Math.min(500, parsed)),
                        }));
                      }
                    }}
                    onBlur={() => {
                      if (!draft.max_turns || draft.max_turns < 1) {
                        setDraft((prev) => ({ ...prev, max_turns: DEFAULT_MAX_TURNS }));
                      }
                    }}
                    aria-label="Turn budget"
                    className="w-16 border-0 bg-transparent text-xs text-foreground tabular-nums shadow-none outline-none"
                  />
                  <span className="text-2xs text-muted-foreground">turns</span>
                </div>
              </PropertyRow>
            </div>
          </div>
        </aside>
      </div>

      {/* Delete swarm confirmation */}
      <AlertDialog
        open={deleteDialogOpen}
        onOpenChange={(open) => {
          if (!deleting) setDeleteDialogOpen(open);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete swarm?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently deletes &ldquo;{swarm?.label}&rdquo; and its coordination configuration.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void handleConfirmDelete();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deleting ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
