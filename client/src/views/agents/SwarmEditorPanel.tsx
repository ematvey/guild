// Swarm detail / create editor panel rendered inside `AgentsWorkspacePage`.
// Matches Guild's modern Work UI standard (`DESIGN.md` / `docs/work-ui.md`):
// - Shared 44px TOP_ROW toolbar with breadcrumb + chevron action menu
// - Explicit Save / Revert + Cmd/Ctrl+S (never silently autosaves)
// - Borderless document-style main canvas (auto-growing Name, Description,
//   Participants list, and Coordination instructions)
// - Drag-resizable right-hand Properties inspector rail (Slug, Participants, Machine).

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
import { listMachines, personalMachineToExecutor, type MachineInfo } from "../../lib/api/machines";
import { applyMachineList, useMachines } from "../../lib/machines-store";
import { setSyncedTeamExecutors, useSyncedTeamExecutors } from "../../lib/workspace-sync-store";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { listAccessTeams } from "../access/access-api";
import { createSwarm, deleteSwarm, updateSwarm, type AgentSwarm, type SwarmProfileSummary } from "../../lib/api/swarms";
import { SwarmMemberEditor, memberInput, type Choice } from "./SwarmMemberEditor";
import type { UpsertProfileInput, ProfileRow } from "../org/runtime/runtime-api";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";

const SWARM_INSPECTOR_WIDTH_KEY = "guild:swarm-inspector-width";
const DEFAULT_INSPECTOR_WIDTH = 288;
const MIN_INSPECTOR_WIDTH = 240;
const MAX_INSPECTOR_WIDTH = 440;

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
  personal: boolean;
  team_id: string;
  label: string;
  slug: string;
  description: string;
  participant_profile_ids: string[];
  instructions: string;
  edits: Record<string, UpsertProfileInput>;
  machine_pool: string;
}

function emptySwarmDraft(personal = false): SwarmDraft {
  return {
    personal,
    team_id: "",
    label: "",
    slug: "",
    description: "",
    participant_profile_ids: [],
    instructions: "",
    edits: {},
    machine_pool: "",
  };
}

function draftFromSwarm(s: AgentSwarm): SwarmDraft {
  return {
    personal: Boolean(s.personal),
    team_id: s.team_id ?? "",
    label: s.label ?? "",
    slug: s.slug ?? "",
    description: s.description ?? "",
    participant_profile_ids: s.participant_profile_ids ?? [],
    instructions: s.instructions ?? "",
    edits: {},
    machine_pool: s.machine_pool ?? "",
  };
}

function formatExecutorHarnessesMeta(ex: TeamExecutor): string {
  const harnesses = ex.harnesses ?? ex.harness_status ?? [];
  const healthy = harnesses
    .filter((h) => h.installed !== false && h.status === "healthy" && (h.models?.length ?? 0) > 0)
    .map((h) => formatHarnessName(h.harness));
  const base = ex.online ? "Online" : "Offline";
  if (healthy.length === 0) return base;
  return `${base} · ${healthy.join(", ")}`;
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

function toDisplayAgentFromProfile(
  p: Pick<ProfileRow, "id" | "slug" | "label" | "description" | "runtime_kind" | "external_harness" | "model_route">,
): DisplayAgent {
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

function formatAgentRuntimeMeta(agent: Pick<DisplayAgent, "runtimeKind" | "harness" | "modelRoute">): string {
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
  return <Icon icon={Robot01Icon} className={`${className} text-blue-500 dark:text-blue-400`} aria-hidden="true" />;
}

function PropertyRow({ label, title, children }: { label: string; title?: string; children: React.ReactNode }) {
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
  onStart,
  modelChoices,
  integrations,
  onSaved,
  onDeleted,
}: {
  swarm: AgentSwarm | null;
  isCreating: boolean;
  profiles: ProfileRow[];
  isAdmin: boolean;
  onBack: () => void;
  onStart: () => void;
  modelChoices: Choice[];
  integrations: Choice[];
  onSaved: (saved: AgentSwarm) => void;
  onDeleted: (deletedId: string) => void;
}) {
  const canEdit = isAdmin || isCreating || Boolean(swarm?.personal);
  const [expanded, setExpanded] = useState<string | null>(null);
  const [draft, setDraft] = useState<SwarmDraft>(() =>
    isCreating || !swarm ? emptySwarmDraft(!isAdmin) : draftFromSwarm(swarm),
  );
  const [savedDraft, setSavedDraft] = useState<SwarmDraft>(() =>
    isCreating || !swarm ? emptySwarmDraft(!isAdmin) : draftFromSwarm(swarm),
  );
  const [teams, setTeams] = useState<{ id: string; label: string }[]>([]);
  useEffect(() => {
    if (isAdmin && !swarm?.team_id && !swarm?.personal)
      void listAccessTeams()
        .then(setTeams)
        .catch(() => toast.error("Could not load teams."));
  }, [isAdmin, swarm?.team_id, swarm?.personal]);
  const [slugTouched, setSlugTouched] = useState(!isCreating);
  const [saving, setSaving] = useState(false);
  const savingRef = useRef(saving);
  useEffect(() => {
    savingRef.current = saving;
  }, [saving]);
  const [deleting, setDeleting] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const syncedExecutors = useSyncedTeamExecutors();
  const [teamExecutors, setTeamExecutors] = useState<TeamExecutor[]>(() => syncedExecutors ?? []);
  const [teamExecutorsLoaded, setTeamExecutorsLoaded] = useState(() => syncedExecutors !== null);
  const syncedMachines = useMachines();
  const [personalMachines, setPersonalMachines] = useState<MachineInfo[]>(() => syncedMachines ?? []);
  const [personalMachinesLoaded, setPersonalMachinesLoaded] = useState(() => syncedMachines !== null);

  useEffect(() => {
    if (!isAdmin || draft.personal) return;
    if (syncedExecutors !== null) {
      setTeamExecutors(syncedExecutors);
      setTeamExecutorsLoaded(true);
      return;
    }
    let cancelled = false;
    void listTeamExecutors()
      .then((rows) => {
        if (!cancelled) {
          const list = rows ?? [];
          setSyncedTeamExecutors(list);
          setTeamExecutors(list);
        }
      })
      .catch(() => {
        /* ignore */
      })
      .finally(() => {
        if (!cancelled) setTeamExecutorsLoaded(true);
      });
    return () => {
      cancelled = true;
    };
  }, [isAdmin, draft.personal, syncedExecutors]);

  useEffect(() => {
    if (!draft.personal) return;
    if (syncedMachines !== null) {
      setPersonalMachines(syncedMachines);
      setPersonalMachinesLoaded(true);
      return;
    }
    let cancelled = false;
    void listMachines()
      .then((rows) => {
        if (!cancelled) {
          const list = rows ?? [];
          applyMachineList(list);
          setPersonalMachines(list);
        }
      })
      .catch(() => {
        /* ignore */
      })
      .finally(() => {
        if (!cancelled) setPersonalMachinesLoaded(true);
      });
    return () => {
      cancelled = true;
    };
  }, [draft.personal, syncedMachines]);

  const executors = useMemo(
    () => (draft.personal ? personalMachines.map(personalMachineToExecutor) : teamExecutors),
    [draft.personal, personalMachines, teamExecutors],
  );
  const executorsLoaded = draft.personal ? personalMachinesLoaded : teamExecutorsLoaded;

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
          const next = Math.max(MIN_INSPECTOR_WIDTH, Math.min(MAX_INSPECTOR_WIDTH, startW - (x - startX)));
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

  const isDirty = useMemo(() => JSON.stringify(draft) !== JSON.stringify(savedDraft), [draft, savedDraft]);
  const isDirtyRef = useRef(isDirty);
  isDirtyRef.current = isDirty;
  const loadedSwarmKeyRef = useRef<string | null>(null);

  useEffect(() => {
    const nextKey = isCreating ? "__new__" : (swarm?.id ?? null);
    const switchedSwarm = loadedSwarmKeyRef.current !== nextKey;

    if (switchedSwarm) {
      setExpanded(null);
      setDeleteDialogOpen(false);
    }

    if (isCreating) {
      if (!switchedSwarm && isDirtyRef.current) return;
      loadedSwarmKeyRef.current = nextKey;
      const fresh = emptySwarmDraft(!isAdmin);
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
    for (const p of swarm?.participants ?? []) {
      map.set(p.id, toDisplayAgentFromSummary(p));
    }
    for (const p of profiles) {
      map.set(p.id, toDisplayAgentFromProfile(p));
    }
    for (const [id, p] of Object.entries(draft.edits)) {
      map.set(id, toDisplayAgentFromProfile({ ...p, id, label: p.label || "New agent" }));
    }
    return map;
  }, [profiles, swarm, draft.edits]);

  const allAgents = useMemo(() => profiles.map(toDisplayAgentFromProfile), [profiles]);

  const selectedParticipants = useMemo(
    () =>
      [...new Set(draft.participant_profile_ids)]
        .map((id) => agentLookup.get(id))
        .filter((a): a is DisplayAgent => Boolean(a)),
    [draft.participant_profile_ids, agentLookup],
  );

  const availableParticipants = useMemo(() => {
    const chosen = new Set(selectedParticipants.map((a) => a.slug));
    return allAgents.filter((a) => !chosen.has(a.slug));
  }, [allAgents, selectedParticipants]);

  const selectedExecutor = useMemo(
    () => findSwarmExecutor(executors, draft.machine_pool),
    [executors, draft.machine_pool],
  );

  const selectedMachineLabel = draft.machine_pool.trim()
    ? selectedExecutor?.label || selectedExecutor?.device_name || draft.machine_pool
    : draft.personal
      ? "Any of your connected machines"
      : "Any compatible machine";

  const incompatibleMembers = useMemo(() => {
    if (!draft.machine_pool.trim() || !executorsLoaded) return [];

    const seen = new Set<string>();
    const members: DisplayAgent[] = [];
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
      const harnessInfo = harnesses.find((h) => h.harness.toLowerCase() === harnessName.toLowerCase());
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
  }, [draft.machine_pool, executorsLoaded, selectedParticipants, selectedExecutor]);

  const handleRevert = useCallback(() => {
    setExpanded(null);
    setDraft(savedDraft);
  }, [savedDraft]);

  const persistDraft = useCallback(
    async (nextDraft: SwarmDraft) => {
      if (!canEdit || savingRef.current) return;
      const label = nextDraft.label.trim();
      const slug = (nextDraft.slug.trim() || slugify(label)).trim();
      if (!label) {
        toast.error("Swarm template name is required.");
        return;
      }
      if (nextDraft.participant_profile_ids.length < 2) {
        toast.error("Add at least two participants.");
        return;
      }
      if (!nextDraft.personal && !nextDraft.team_id) {
        toast.error("Select a team or mark this swarm as Personal.");
        return;
      }
      const localIds = new Set(swarm?.participant_profile_ids);
      const new_participants: UpsertProfileInput[] = [];
      const participant_profile_ids: string[] = [];
      const updates = new Map<string, UpsertProfileInput>();
      const handles = new Map<string, string>();
      for (const id of nextDraft.participant_profile_ids) {
        const handle = agentLookup.get(id)?.slug.trim();
        if (handle && handles.has(handle) && handles.get(handle) !== id) {
          setExpanded(id);
          toast.error("Use a unique handle or increase the existing agent’s count.");
          return;
        }
        if (handle) handles.set(handle, id);
        const edit = nextDraft.edits[id];
        if (edit && (!edit.label.trim() || !edit.slug.trim())) {
          setExpanded(id);
          toast.error("Each agent needs a name and handle.");
          return;
        }
        if (edit && !localIds.has(id)) new_participants.push(edit);
        else {
          participant_profile_ids.push(id);
          if (edit) updates.set(id, edit);
        }
      }
      savingRef.current = true;
      setSaving(true);
      try {
        if (isCreating) {
          const created = await createSwarm({
            label,
            slug: slug || undefined,
            description: nextDraft.description.trim(),
            personal: nextDraft.personal,
            ...(nextDraft.personal ? {} : { team_id: nextDraft.team_id }),
            participant_profile_ids,
            new_participants,
            instructions: nextDraft.instructions,
            machine_pool: nextDraft.machine_pool.trim(),
          });
          const committed = draftFromSwarm(created);
          setExpanded(null);
          setDraft(committed);
          setSavedDraft(committed);
          toast.success(`Created ${created.label}.`);
          onSaved(created);
        } else if (swarm) {
          const updated = await updateSwarm(swarm.id, {
            participant_updates: Object.fromEntries(updates),
            label,
            description: nextDraft.description.trim(),
            ...(nextDraft.personal ? {} : { team_id: nextDraft.team_id }),
            participant_profile_ids,
            new_participants,
            instructions: nextDraft.instructions,
            machine_pool: nextDraft.machine_pool.trim(),
          });
          const committed = draftFromSwarm(updated);
          setExpanded(null);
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
    [canEdit, isCreating, swarm, onSaved, agentLookup],
  );

  useEffect(() => {
    if (!canEdit) return;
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
  }, [canEdit, isCreating, isDirty, draft, persistDraft]);

  const handleConfirmDelete = async () => {
    if (!canEdit || !swarm || deleting) return;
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
                  <Icon icon={ArrowDown01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="w-48">
                {canEdit && (
                  <DropdownMenuItem
                    disabled={deleting}
                    className="text-destructive focus:text-destructive"
                    onSelect={() => setDeleteDialogOpen(true)}
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                    Delete swarm template
                  </DropdownMenuItem>
                )}
              </DropdownMenuContent>
            </DropdownMenu>
          ) : (
            <span className="font-semibold text-foreground">
              {draft.personal ? "New personal swarm" : "New swarm template"}
            </span>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {saving && (
            <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
              <Spinner className="size-3" />
              Saving…
            </span>
          )}
          {!saving && !isCreating && isDirty && canEdit && (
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
                disabled={
                  (!draft.personal && !draft.team_id) || !draft.label.trim() || draft.participant_profile_ids.length < 2
                }
                onClick={() => void persistDraft(draft)}
                className="h-7 px-3 text-xs"
              >
                Save changes
              </Button>
            </>
          )}
          {isCreating && canEdit && (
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
                disabled={
                  saving ||
                  (!draft.personal && !draft.team_id) ||
                  !draft.label.trim() ||
                  draft.participant_profile_ids.length < 2
                }
                onClick={() => void persistDraft(draft)}
                className="h-7 px-3 text-xs"
              >
                {draft.personal ? "Create personal swarm" : "Create swarm template"}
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
        <div data-scrollable className="px-6 py-7 lg:min-h-0 lg:flex-1 lg:overflow-y-auto lg:overscroll-none lg:px-10">
          <div className="mx-auto max-w-3xl space-y-6">
            <div className="flex items-center justify-between gap-3 text-sm">
              {!isCreating && swarm ? (
                <span className="text-muted-foreground">{swarm.personal ? "Personal" : swarm.team_name}</span>
              ) : !isAdmin ? (
                <span className="text-muted-foreground">Personal</span>
              ) : (
                <select
                  aria-label="Scope"
                  className="min-w-0 bg-background text-sm text-muted-foreground"
                  value={draft.personal ? "__personal__" : draft.team_id}
                  onChange={(e) => {
                    const val = e.target.value;
                    if (val === "__personal__") {
                      setDraft((prev) => ({
                        ...prev,
                        personal: true,
                        team_id: "",
                        machine_pool: prev.personal ? prev.machine_pool : "",
                      }));
                    } else {
                      setDraft((prev) => ({
                        ...prev,
                        personal: false,
                        team_id: val,
                        machine_pool: prev.personal ? "" : prev.machine_pool,
                      }));
                    }
                  }}
                >
                  <option value="">Select scope</option>
                  <option value="__personal__">Personal (only you · your machines)</option>
                  {teams.map((t) => (
                    <option key={t.id} value={t.id}>
                      Team · {t.label}
                    </option>
                  ))}
                </select>
              )}
              {swarm?.can_start && (
                <Button disabled={isDirty} size="sm" onClick={onStart}>
                  Start swarm
                </Button>
              )}
            </div>
            {/* Inline borderless title + description */}
            <div className="space-y-1.5">
              <textarea
                ref={labelRef}
                rows={1}
                value={draft.label}
                disabled={!canEdit}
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
                placeholder="Swarm template name"
                aria-label="Swarm template name"
                className="w-full resize-none overflow-hidden border-0 bg-transparent text-lg font-semibold leading-snug text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
              />
              <textarea
                ref={descriptionRef}
                rows={1}
                value={draft.description}
                disabled={!canEdit}
                onChange={(e) => {
                  setDraft((prev) => ({ ...prev, description: e.target.value }));
                }}
                placeholder="Describe when to use this swarm template…"
                aria-label="Swarm template description"
                className="w-full resize-none overflow-hidden border-0 bg-transparent pt-1 text-sm leading-snug text-muted-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
              />
            </div>

            <div className="h-px bg-border/40" />

            {/* Participants list + Add agent dropdown */}
            <section className="space-y-2.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2">
                  <span className="inline-flex items-center gap-1.5 text-sm font-medium">
                    <Icon icon={UserGroupIcon} className="size-3.5" aria-hidden="true" />
                    Participants
                  </span>
                  <span className="text-xs text-muted-foreground/60 tabular-nums">
                    {selectedParticipants.length === 0
                      ? "None"
                      : `${draft.participant_profile_ids.length} ${draft.participant_profile_ids.length === 1 ? "agent" : "agents"}`}
                  </span>
                </div>

                {canEdit && (
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                      >
                        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                        Add agent
                      </Button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent
                      data-scrollable
                      align="end"
                      className="max-h-72 w-80 max-w-[90vw] overflow-y-auto overscroll-none"
                    >
                      <DropdownMenuItem
                        onSelect={() => {
                          const id = crypto.randomUUID();
                          setDraft((prev) => ({
                            ...prev,
                            participant_profile_ids: [...prev.participant_profile_ids, id],
                            edits: { ...prev.edits, [id]: memberInput() },
                          }));
                          setExpanded(id);
                        }}
                      >
                        <Icon icon={Add01Icon} className="size-3.5" />
                        New agent
                      </DropdownMenuItem>
                      <DropdownMenuSeparator />
                      <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                        Copy an existing agent
                      </DropdownMenuLabel>
                      <DropdownMenuSeparator />
                      {availableParticipants.length === 0 ? (
                        <DropdownMenuItem disabled>
                          {allAgents.length === 0 ? "No agents available" : "All agents already added"}
                        </DropdownMenuItem>
                      ) : (
                        availableParticipants.map((agent) => {
                          const runtimeMeta = formatAgentRuntimeMeta(agent);
                          const subline = [runtimeMeta, agent.roleSummary].filter(Boolean).join(" · ");
                          return (
                            <DropdownMenuItem
                              key={agent.id}
                              onSelect={() =>
                                setDraft((prev) =>
                                  prev.participant_profile_ids.includes(agent.id)
                                    ? prev
                                    : {
                                        ...prev,
                                        participant_profile_ids: [...prev.participant_profile_ids, agent.id],
                                      },
                                )
                              }
                            >
                              <AgentGlyph agent={agent} className="size-3.5 shrink-0" />
                              <div className="min-w-0 flex-1">
                                <div className="flex items-center gap-1.5">
                                  <FadeText className="text-xs font-medium">{agent.label}</FadeText>
                                  <FadeText className="max-w-[48%] shrink-0 font-mono text-xs text-muted-foreground">
                                    {agent.slug && "@" + agent.slug}
                                  </FadeText>
                                </div>
                                {subline && <FadeText className="text-2xs text-muted-foreground">{subline}</FadeText>}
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
                <p className="py-1.5 text-sm text-muted-foreground">
                  {!canEdit ? "No agents." : "Add at least two agents. Each agent belongs to this template."}
                </p>
              ) : (
                <div className="divide-y divide-border/35">
                  {selectedParticipants.map((agent) => {
                    const count = draft.participant_profile_ids.filter((id) => id === agent.id).length;
                    const runtimeMeta = formatAgentRuntimeMeta(agent);
                    const subline = [runtimeMeta, agent.roleSummary].filter(Boolean).join(" · ");
                    return (
                      <div key={agent.id}>
                        <div className="flex items-center gap-2.5 py-2">
                          <button
                            type="button"
                            disabled={!canEdit || saving}
                            aria-expanded={expanded === agent.id}
                            onClick={() => setExpanded(expanded === agent.id ? null : agent.id)}
                            className="flex min-w-0 flex-1 items-center gap-2.5 rounded-md text-left enabled:hover:bg-accent/25"
                          >
                            {canEdit && (
                              <Icon
                                icon={ArrowDown01Icon}
                                className={`size-3.5 shrink-0 text-muted-foreground ${expanded === agent.id ? "" : "-rotate-90"}`}
                              />
                            )}
                            <AgentGlyph agent={agent} className="size-3.5 shrink-0" />
                            <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                              <div className="flex min-w-0 items-center gap-2">
                                <FadeText className="text-sm font-medium text-foreground">{agent.label}</FadeText>
                                <FadeText className="max-w-[48%] shrink-0 font-mono text-xs text-muted-foreground">
                                  {agent.slug && "@" + agent.slug}
                                </FadeText>
                              </div>
                              {subline && <FadeText className="text-xs text-muted-foreground">{subline}</FadeText>}
                            </div>
                          </button>
                          <div
                            className="flex shrink-0 items-center gap-1"
                            onClick={(event) => event.stopPropagation()}
                            onKeyDown={(event) => event.stopPropagation()}
                          >
                            {canEdit && (
                              <Button
                                type="button"
                                variant="ghost"
                                size="sm"
                                className="size-7 p-0"
                                aria-label={count === 1 ? `Remove ${agent.label}` : `Fewer ${agent.label} instances`}
                                onClick={() =>
                                  setDraft((prev) => ({
                                    ...prev,
                                    participant_profile_ids: prev.participant_profile_ids.filter(
                                      (_, i, ids) => i !== ids.lastIndexOf(agent.id),
                                    ),
                                  }))
                                }
                              >
                                {count === 1 ? <Icon icon={Cancel01Icon} className="size-3.5" /> : "−"}
                              </Button>
                            )}
                            <span
                              className="min-w-4 text-center text-sm tabular-nums"
                              aria-label={`${count} instances`}
                            >
                              {count}
                            </span>
                            {canEdit && (
                              <Button
                                type="button"
                                variant="ghost"
                                size="sm"
                                className="size-7 p-0"
                                aria-label={`More ${agent.label} instances`}
                                onClick={() =>
                                  setDraft((prev) => ({
                                    ...prev,
                                    participant_profile_ids: [...prev.participant_profile_ids, agent.id],
                                  }))
                                }
                              >
                                <Icon icon={Add01Icon} className="size-3.5" />
                              </Button>
                            )}
                          </div>
                        </div>
                        {expanded === agent.id && canEdit && (
                          <SwarmMemberEditor
                            id={agent.id}
                            templateId={swarm?.id}
                            existing={Boolean(swarm?.participant_profile_ids.includes(agent.id))}
                            initial={swarm?.participants?.find((p) => p.id === agent.id)}
                            initialProfile={profiles.find((p) => p.id === agent.id)}
                            value={draft.edits[agent.id]}
                            onChange={(input) =>
                              setDraft((prev) => ({ ...prev, edits: { ...prev.edits, [agent.id]: input } }))
                            }
                            modelChoices={modelChoices}
                            integrations={integrations}
                            executors={executors}
                          />
                        )}
                      </div>
                    );
                  })}
                </div>
              )}
            </section>

            <div className="h-px bg-border/40" />

            {/* Coordination instructions */}
            <section className="space-y-2">
              <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
                <span className="text-sm font-medium">Coordination instructions</span>
                <span className="text-sm text-muted-foreground">Shared with everyone</span>
              </div>
              <CompactMarkdownEditor
                docKey={`swarm:${isCreating ? "new" : (swarm?.id ?? "unknown")}`}
                value={draft.instructions}
                editable={canEdit}
                onChange={(md) => {
                  setDraft((prev) => ({ ...prev, instructions: md }));
                }}
                onSaveImmediate={(md) => {
                  if (!canEdit) return;
                  const nextDraft = { ...draft, instructions: md };
                  setDraft(nextDraft);
                  if (isCreating || JSON.stringify(nextDraft) !== JSON.stringify(savedDraft)) {
                    void persistDraft(nextDraft);
                  }
                }}
                placeholder="Shared instructions for everyone on this team…"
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
              <PropertyRow label="Scope">
                <div className="px-1.5 py-1 text-xs text-foreground">
                  <FadeText>
                    {draft.personal
                      ? "Personal"
                      : swarm?.team_name || teams.find((t) => t.id === draft.team_id)?.label || "Select team"}
                  </FadeText>
                </div>
              </PropertyRow>

              <PropertyRow label="Slug" title="Unique swarm handle used for @mentions and routing">
                {isCreating ? (
                  <div className="flex items-center gap-0.5 rounded-md px-1.5 py-1 font-mono text-xs text-foreground hover:bg-accent/30">
                    <span className="text-muted-foreground/70">@</span>
                    <input
                      type="text"
                      value={draft.slug}
                      disabled={!canEdit}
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

              <PropertyRow label="Participants">
                <div className="px-1.5 py-1 text-xs text-foreground tabular-nums">
                  {draft.participant_profile_ids.length}
                </div>
              </PropertyRow>

              <PropertyRow
                label="Machine"
                title={
                  draft.personal
                    ? "Pin this personal swarm to one of your connected machines or auto-route across them"
                    : "Pin this swarm to a specific Team Machine or let Guild auto-route"
                }
              >
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!canEdit}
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
                    className="max-h-72 w-72 overflow-y-auto overscroll-none"
                  >
                    <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                      {draft.personal ? "Your connected machines" : "Machine placement"}
                    </DropdownMenuLabel>
                    <DropdownMenuItem onSelect={() => setDraft((prev) => ({ ...prev, machine_pool: "" }))}>
                      <div className="min-w-0 flex-1">
                        <div className="text-xs font-medium">
                          {draft.personal ? "Any of your connected machines" : "Any compatible machine"}
                        </div>
                        <div className="text-2xs text-muted-foreground">
                          {draft.personal
                            ? "Auto-route across your online personal machines"
                            : "Auto-route to any online compatible machine"}
                        </div>
                      </div>
                      {draft.machine_pool.trim() === "" && <Icon icon={Tick02Icon} className="size-3.5 shrink-0" />}
                    </DropdownMenuItem>
                    <DropdownMenuSeparator />
                    {executors.length === 0 ? (
                      <DropdownMenuItem disabled>
                        {draft.personal ? "No personal machines connected" : "No Team Machines enrolled"}
                      </DropdownMenuItem>
                    ) : (
                      executors.map((ex) => {
                        const exKey = ex.pool || ex.machine_id;
                        const exName = ex.label || ex.device_name || ex.machine_id;
                        const isSelected =
                          draft.machine_pool.trim() !== "" && selectedExecutor?.machine_id === ex.machine_id;
                        return (
                          <DropdownMenuItem
                            key={ex.machine_id}
                            onSelect={() => setDraft((prev) => ({ ...prev, machine_pool: exKey }))}
                          >
                            <span
                              className={`size-1.5 shrink-0 rounded-full ${
                                ex.online ? "bg-emerald-500" : "bg-muted-foreground/40"
                              }`}
                            />
                            <div className="min-w-0 flex-1">
                              <FadeText className="text-xs font-medium">{exName}</FadeText>
                              <FadeText className="text-2xs text-muted-foreground">
                                {formatExecutorHarnessesMeta(ex)}
                              </FadeText>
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
                <div role="status" className="space-y-1 px-1.5 py-1.5 text-2xs text-amber-600 dark:text-amber-400">
                  <div className="flex items-center gap-1.5 font-medium">
                    <span className="size-1.5 shrink-0 rounded-full bg-amber-500" aria-hidden="true" />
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
            </div>
          </div>
        </aside>
      </div>

      {/* Delete swarm template confirmation */}
      <AlertDialog
        open={deleteDialogOpen}
        onOpenChange={(open) => {
          if (!deleting) setDeleteDialogOpen(open);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete swarm template?</AlertDialogTitle>
            <AlertDialogDescription>This permanently deletes &ldquo;{swarm?.label}&rdquo;.</AlertDialogDescription>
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
