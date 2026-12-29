// Top-level Agents workspace surface (`/agents`, `/agents/new`, `/agents/<id>`).
// Built to Guild's modern Work UI standard (`DESIGN.md` / `docs/work-ui.md`):
// - Shared 44px TOP_ROW toolbar with breadcrumb + chevron action menu
// - Borderless document-style main canvas (inline title, @slug, role summary,
//   auto-growing instructions editor, and clean delegation rows)
// - Drag-resizable right-hand Properties inspector rail with ghost dropdown
//   pickers, concrete MCP/tool configuration, and instant auto-save.

import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type MouseEvent as ReactMouseEvent } from "react";
import {
  Add01Icon,
  ArrowDown01Icon,
  ArrowRight01Icon,
  CpuIcon,
  Delete02Icon,
  File01Icon,
  GitBranchIcon,
  LaptopPhoneSyncIcon,
  Layers01Icon,
  Message01Icon,
  PlugSocketIcon,
  Robot01Icon,
  SparklesIcon,
  Tick02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { FadeText } from "@guild/ui/components/fade-text";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import { trackDrag } from "../../lib/drag";
import { listTeamExecutors, type HarnessHealthInfo, type TeamExecutor } from "../../lib/api/executors";
import { useMachines } from "../../lib/machines-store";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { listIntegrations, type IntegrationRow } from "../org/integrations/gateway-api";
import { useAdminLLMConfig } from "../org/integrations/llm-config-store";
import { useAdminProfiles } from "../org/runtime/profiles-store";
import {
  createProfile,
  deleteProfile,
  deleteProfileMemoryFile,
  getProfileMemory,
  triggerProfileDream,
  updateProfile,
  upsertProfileMemoryFile,
  type AgentDreamRun,
  type AgentMemoryFile,
  type ProfileRow,
  type UpsertProfileInput,
} from "../org/runtime/runtime-api";
import { relativeTime } from "../../lib/relative-time";
import { useSpaces } from "../spaces/spaces-store";
import { useWorkProfiles } from "../thread/work-profiles-store";

const EXTERNAL_HARNESSES = [
  { id: "claude", label: "Claude Code" },
  { id: "codex", label: "Codex CLI" },
  { id: "agy", label: "Antigravity (agy)" },
  { id: "pi", label: "Pi Agent" },
] as const;

const MCP_MODES = [
  { id: "all_allowed", label: "All allowed", hint: "Access all workspace MCP integrations" },
  { id: "selected", label: "Selected only", hint: "Only integrations checked below" },
  { id: "denylist", label: "All except blocked", hint: "Block integrations checked below" },
  { id: "none", label: "No MCP tools", hint: "Built-in tools only" },
] as const;

const DREAM_CADENCES = [
  { hours: 6, label: "Every 6 hours" },
  { hours: 12, label: "Every 12 hours" },
  { hours: 24, label: "Daily" },
  { hours: 72, label: "Every 3 days" },
] as const;

const INSPECTOR_WIDTH_KEY = "guild:agents-inspector-width";
const DEFAULT_INSPECTOR_WIDTH = 312;
const MIN_INSPECTOR_WIDTH = 248;
const MAX_INSPECTOR_WIDTH = 460;

function readInspectorWidth(): number {
  try {
    const raw = Number(localStorage.getItem(INSPECTOR_WIDTH_KEY));
    if (Number.isFinite(raw) && raw >= MIN_INSPECTOR_WIDTH && raw <= MAX_INSPECTOR_WIDTH) {
      return raw;
    }
  } catch {
    /* ignore storage errors */
  }
  return DEFAULT_INSPECTOR_WIDTH;
}

interface AgentDraft {
  label: string;
  slug: string;
  description: string;
  model_route: string;
  system_prompt: string;
  session_mode: "singleton" | "per_task";
  runtime_kind: "guild" | "external_harness";
  external_harness: string;
  machine_pool: string;
  can_invoke: string[];
  dream_enabled: boolean;
  dream_interval_hours: number;
  dream_min_events: number;
  default_space_ids: string[];
  mcp_mode: string;
  mcp_integrations: string[];
  tool_allowlist_csv: string;
  tool_denylist_csv: string;
  include_machine_tools: boolean;
  include_space_tools: boolean;
  include_guild_history_tools: boolean;
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  subagents_max_depth: number;
  subagents_max_concurrent: number;
  subagents_timeout_seconds: number;
  allowed_teams: string[];
}

function slugify(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^[^a-z0-9]+|-+$/g, "")
    .slice(0, 64);
}

function parseList(csv: string): string[] {
  return csv
    .split(/[\n,]/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function emptyDraft(): AgentDraft {
  return {
    label: "",
    slug: "",
    description: "",
    model_route: "",
    system_prompt: "",
    session_mode: "per_task",
    runtime_kind: "guild",
    external_harness: "claude",
    machine_pool: "",
    can_invoke: [],
    dream_enabled: true,
    dream_interval_hours: 6,
    dream_min_events: 5,
    default_space_ids: [],
    mcp_mode: "all_allowed",
    mcp_integrations: [],
    tool_allowlist_csv: "",
    tool_denylist_csv: "",
    include_machine_tools: true,
    include_space_tools: true,
    include_guild_history_tools: true,
    available_in_work: true,
    is_default_thread: false,
    is_default_routine: false,
    subagents_max_depth: 2,
    subagents_max_concurrent: 4,
    subagents_timeout_seconds: 300,
    allowed_teams: [],
  };
}

function draftFromProfile(p: ProfileRow): AgentDraft {
  const rawMode = (p.mcp_policy?.mode || "all_allowed").toLowerCase();
  const normalizedMode =
    rawMode === "allowlist" ? "selected" : rawMode === "all" || rawMode === "" ? "all_allowed" : rawMode;
  return {
    label: p.label ?? "",
    slug: p.slug ?? "",
    description: p.description ?? "",
    model_route: p.model_route ?? "",
    system_prompt: p.system_prompt ?? "",
    session_mode: p.session_mode === "singleton" ? "singleton" : "per_task",
    runtime_kind: p.runtime_kind === "external_harness" ? "external_harness" : "guild",
    external_harness: p.external_harness || "claude",
    machine_pool: p.machine_pool ?? "",
    can_invoke: Array.isArray(p.can_invoke) ? p.can_invoke : [],
    dream_enabled: p.dream_enabled ?? true,
    dream_interval_hours: p.dream_interval_hours ?? 6,
    dream_min_events: p.dream_min_events ?? 5,
    default_space_ids: Array.isArray(p.default_space_ids) ? p.default_space_ids : [],
    mcp_mode: normalizedMode,
    mcp_integrations: Array.isArray(p.mcp_policy?.integrations) ? p.mcp_policy.integrations : [],
    tool_allowlist_csv: (p.mcp_policy?.tool_allowlist ?? []).join(", "),
    tool_denylist_csv: (p.mcp_policy?.tool_denylist ?? []).join(", "),
    include_machine_tools: p.mcp_policy?.include_machine_tools ?? false,
    include_space_tools: p.mcp_policy?.include_space_tools ?? true,
    include_guild_history_tools: p.mcp_policy?.include_guild_history_tools ?? true,
    available_in_work: Boolean(p.available_in_work),
    is_default_thread: Boolean(p.is_default_thread),
    is_default_routine: Boolean(p.is_default_routine),
    subagents_max_depth: p.subagent_policy?.max_depth ?? 2,
    subagents_max_concurrent: p.subagent_policy?.max_concurrent ?? 4,
    subagents_timeout_seconds: p.subagent_policy?.default_timeout_seconds ?? 300,
    allowed_teams: Array.isArray(p.allowed_teams) ? p.allowed_teams : [],
  };
}

function buildPayload(draft: AgentDraft, base: ProfileRow | null): UpsertProfileInput {
  const label = draft.label.trim();
  const slug = (draft.slug.trim() || slugify(label)).trim();
  const toolAllowlist = parseList(draft.tool_allowlist_csv);
  const toolDenylist = parseList(draft.tool_denylist_csv);
  return {
    slug,
    label,
    description: draft.description.trim(),
    harness_id: base?.harness_id || undefined,
    model_route: draft.model_route.trim(),
    system_prompt: draft.system_prompt,
    mcp_policy: {
      ...(base?.mcp_policy ?? {}),
      mode: draft.mcp_mode || "all_allowed",
      integrations: draft.mcp_integrations,
      tool_allowlist: toolAllowlist,
      tool_denylist: toolDenylist,
      include_machine_tools: draft.include_machine_tools,
      include_space_tools: draft.include_space_tools,
      include_guild_history_tools: draft.include_guild_history_tools,
    },
    egress_profile: base?.egress_profile,
    subagent_policy: {
      ...(base?.subagent_policy ?? {}),
      enabled: draft.can_invoke.length > 0,
      max_depth: draft.subagents_max_depth,
      max_concurrent: draft.subagents_max_concurrent,
      default_timeout_seconds: draft.subagents_timeout_seconds,
      allowed_profiles: draft.can_invoke,
    },
    allowed_teams: draft.allowed_teams,
    default_space_ids: draft.default_space_ids,
    runtime_kind: draft.runtime_kind,
    session_mode: draft.session_mode,
    can_invoke: draft.can_invoke,
    external_harness: draft.runtime_kind === "external_harness" ? draft.external_harness : "",
    machine_pool: draft.machine_pool.trim(),
    dream_enabled: draft.dream_enabled,
    dream_interval_hours: draft.dream_interval_hours,
    dream_min_events: draft.dream_min_events,
    available_in_work: draft.available_in_work,
    is_default_thread: draft.is_default_thread,
    is_default_routine: draft.is_default_routine,
  };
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
    <div className="grid grid-cols-[104px_1fr] items-center gap-2 py-1 text-sm">
      <span title={title} className="text-xs text-muted-foreground">
        {label}
      </span>
      <div className="min-w-0">{children}</div>
    </div>
  );
}

function ToolSwitchRow({
  label,
  hint,
  checked,
  disabled,
  onChange,
}: {
  label: string;
  hint?: string;
  checked: boolean;
  disabled?: boolean;
  onChange: (next: boolean) => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      disabled={disabled}
      title={hint}
      onClick={() => onChange(!checked)}
      className={`flex w-full items-center justify-between gap-3 rounded-md px-1.5 py-1.5 text-left text-xs transition-colors ${
        disabled ? "cursor-default opacity-60" : "hover:bg-accent/50"
      }`}
    >
      <span className="min-w-0 flex-1 text-foreground/90">{label}</span>
      <span
        className={`relative inline-flex h-4 w-7 shrink-0 items-center rounded-full transition-colors ${
          checked ? "bg-foreground" : "bg-muted-foreground/30"
        }`}
      >
        <span
          className={`inline-block size-3 rounded-full bg-background transition-transform ${
            checked ? "translate-x-3.5" : "translate-x-0.5"
          }`}
        />
      </span>
    </button>
  );
}

export function AgentsWorkspacePage({
  profileId,
  role,
  onSelectAgent,
  onOpenChat,
  onOpenExecutors,
}: {
  profileId: string | null;
  role: string;
  onSelectAgent: (nextProfileId: string | null) => void;
  onOpenChat: (chatId: string) => void;
  onOpenExecutors?: () => void;
}) {
  const isAdmin = role === "admin";
  const adminStore = useAdminProfiles();
  const workStore = useWorkProfiles();
  const llmConfig = useAdminLLMConfig();
  const { spaces } = useSpaces();
  const machines = useMachines() ?? [];

  const [integrations, setIntegrations] = useState<IntegrationRow[]>([]);
  const [executors, setExecutors] = useState<TeamExecutor[]>([]);
  useEffect(() => {
    if (!isAdmin) return;
    let cancelled = false;
    void listIntegrations()
      .then((res) => {
        if (!cancelled) setIntegrations(res.integrations ?? []);
      })
      .catch(() => {
        /* ignore if gateway integrations endpoint is unavailable */
      });
    void listTeamExecutors()
      .then((rows) => {
        if (!cancelled) setExecutors(rows ?? []);
      })
      .catch(() => {
        /* ignore */
      });
    return () => {
      cancelled = true;
    };
  }, [isAdmin]);

  // Resizable right-hand properties inspector rail.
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
              localStorage.setItem(INSPECTOR_WIDTH_KEY, String(Math.round(w)));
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

  const profiles: ProfileRow[] = useMemo(() => {
    if (isAdmin && adminStore.profiles.length > 0) {
      return adminStore.profiles;
    }
    return workStore.profiles.map((p) => ({
      id: p.id,
      org_id: "",
      slug: p.slug,
      label: p.label,
      description: p.description,
      harness_id: p.harness_id ?? "",
      model_route: p.model_route ?? "",
      system_prompt: "",
      mcp_policy: {},
      egress_profile: {},
      subagent_policy: { enabled: false },
      allowed_teams: [],
      default_space_ids: (p as unknown as ProfileRow).default_space_ids ?? [],
      runtime_kind: (p as unknown as ProfileRow).runtime_kind ?? "guild",
      session_mode: (p as unknown as ProfileRow).session_mode ?? "per_task",
      singleton_chat_id: (p as unknown as ProfileRow).singleton_chat_id ?? null,
      can_invoke: (p as unknown as ProfileRow).can_invoke ?? [],
      external_harness: (p as unknown as ProfileRow).external_harness ?? "",
      machine_pool: (p as unknown as ProfileRow).machine_pool ?? "",
      dream_enabled: (p as unknown as ProfileRow).dream_enabled ?? true,
      dream_interval_hours: (p as unknown as ProfileRow).dream_interval_hours ?? 6,
      last_dream_at: (p as unknown as ProfileRow).last_dream_at ?? null,
      available_in_work: true,
      is_default_thread: p.is_default_thread,
      is_default_routine: p.is_default_routine,
      revision: 0,
      created_at: "",
      updated_at: "",
    }));
  }, [isAdmin, adminStore.profiles, workStore.profiles]);

  const loaded = isAdmin ? adminStore.loaded || workStore.loaded : workStore.loaded;

  const isCreating = profileId === "new";
  const selectedProfile = useMemo(
    () =>
      !profileId || isCreating
        ? null
        : profiles.find((p) => p.id === profileId || p.slug === profileId) ?? null,
    [profileId, isCreating, profiles],
  );

  const [draft, setDraft] = useState<AgentDraft>(emptyDraft);
  const [slugTouched, setSlugTouched] = useState(false);
  const [dirtyText, setDirtyText] = useState(false);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [customModelInput, setCustomModelInput] = useState("");
  const promptRef = useRef<HTMLTextAreaElement | null>(null);

  // Per-agent built-in Memory & Dreaming state.
  const [memoryFiles, setMemoryFiles] = useState<AgentMemoryFile[]>([]);
  const [dreamRuns, setDreamRuns] = useState<AgentDreamRun[]>([]);
  const [lastDreamAt, setLastDreamAt] = useState<string | null>(null);
  const [loadingMemory, setLoadingMemory] = useState(false);
  const [dreaming, setDreaming] = useState(false);
  const [openMemoryPath, setOpenMemoryPath] = useState<string | null>(null);
  const [memoryDraftContent, setMemoryDraftContent] = useState("");
  const [addingNote, setAddingNote] = useState(false);
  const [newNotePath, setNewNotePath] = useState("");
  const [newNoteContent, setNewNoteContent] = useState("");

  const refreshMemory = useCallback(async (id: string) => {
    setLoadingMemory(true);
    try {
      const snap = await getProfileMemory(id);
      setMemoryFiles(snap.files ?? []);
      setDreamRuns(snap.dream_runs ?? []);
      setLastDreamAt(snap.last_dream_at ?? null);
    } catch {
      setMemoryFiles([]);
      setDreamRuns([]);
    } finally {
      setLoadingMemory(false);
    }
  }, []);

  useEffect(() => {
    setOpenMemoryPath(null);
    setAddingNote(false);
    if (!selectedProfile?.id || isCreating) {
      setMemoryFiles([]);
      setDreamRuns([]);
      setLastDreamAt(null);
      return;
    }
    void refreshMemory(selectedProfile.id);
  }, [selectedProfile?.id, isCreating, refreshMemory]);

  const handleSaveMemoryFile = async (path: string, content: string, title?: string) => {
    if (!isAdmin || !selectedProfile) return;
    try {
      await upsertProfileMemoryFile(selectedProfile.id, { path, title, content });
      await refreshMemory(selectedProfile.id);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save memory note.");
    }
  };

  const handleDeleteMemoryFile = async (path: string) => {
    if (!isAdmin || !selectedProfile) return;
    try {
      await deleteProfileMemoryFile(selectedProfile.id, path);
      if (openMemoryPath === path) setOpenMemoryPath(null);
      await refreshMemory(selectedProfile.id);
      toast.success(`Removed ${path}.`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete memory note.");
    }
  };

  const handleDreamNow = async () => {
    if (!isAdmin || !selectedProfile || dreaming) return;
    setDreaming(true);
    try {
      const run = await triggerProfileDream(selectedProfile.id);
      await refreshMemory(selectedProfile.id);
      if (run.status === "failed") {
        toast.error(run.error || "Memory consolidation failed.");
      } else {
        toast.success(run.summary || "Memory consolidated.");
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not consolidate memory.");
    } finally {
      setDreaming(false);
    }
  };

  useEffect(() => {
    setDirtyText(false);
    if (isCreating) {
      setDraft(emptyDraft());
      setSlugTouched(false);
    } else if (selectedProfile) {
      setDraft(draftFromProfile(selectedProfile));
      setSlugTouched(true);
    }
  }, [isCreating, selectedProfile?.id, selectedProfile?.revision]);

  useLayoutEffect(() => {
    const el = promptRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.max(el.scrollHeight, 160)}px`;
  }, [draft.system_prompt, selectedProfile?.id, isCreating]);

  const modelChoices = useMemo(() => {
    const seen = new Set<string>();
    const list: { value: string; label: string }[] = [];
    for (const m of llmConfig.routes ?? []) {
      const value = m.alias?.trim() || m.model?.trim();
      if (!value || seen.has(value)) continue;
      seen.add(value);
      list.push({ value, label: m.alias || m.model });
    }
    return list;
  }, [llmConfig.routes]);

  const otherProfiles = useMemo(
    () => profiles.filter((p) => p.id !== selectedProfile?.id),
    [profiles, selectedProfile?.id],
  );

  // Match selected Machine (by machine_id, pool, or label) to inspect its live detected harnesses.
  const isExternalRuntime = draft.runtime_kind === "external_harness";
  const selectedExecutor = useMemo(() => {
    const key = draft.machine_pool.trim().toLowerCase();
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
  }, [executors, draft.machine_pool]);

  const detectedHarnesses: HarnessHealthInfo[] = useMemo(() => {
    const raw = selectedExecutor?.harness_status ?? [];
    return raw.filter((h) => h.installed === true || (h.installed === undefined && h.status !== "unavailable"));
  }, [selectedExecutor]);

  const selectedHarnessInfo = useMemo(
    () => detectedHarnesses.find((h) => h.harness === draft.external_harness) ?? null,
    [detectedHarnesses, draft.external_harness],
  );

  const activeModelChoices = useMemo(() => {
    if (isExternalRuntime) {
      return (selectedHarnessInfo?.models ?? []).map((m) => ({ value: m, label: m }));
    }
    return modelChoices;
  }, [isExternalRuntime, selectedHarnessInfo, modelChoices]);

  const persistDraft = useCallback(
    async (nextDraft: AgentDraft, opts?: { silent?: boolean }) => {
      if (!isAdmin) return;
      const label = nextDraft.label.trim();
      const slug = (nextDraft.slug.trim() || slugify(label)).trim();
      if (!label || !slug) {
        if (!opts?.silent) toast.error("Name and handle are required.");
        return;
      }
      setSaving(true);
      try {
        const payload = buildPayload(nextDraft, selectedProfile);
        if (isCreating) {
          const created = await createProfile(payload);
          setDirtyText(false);
          toast.success(`Created ${created.label}.`);
          onSelectAgent(created.id);
        } else if (selectedProfile) {
          await updateProfile(selectedProfile.id, payload);
          setDirtyText(false);
          if (!opts?.silent) toast.success("Saved.");
        }
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not save agent.");
      } finally {
        setSaving(false);
      }
    },
    [isAdmin, isCreating, selectedProfile, onSelectAgent],
  );

  const patchProperty = useCallback(
    (updater: (prev: AgentDraft) => AgentDraft) => {
      setDraft((prev) => {
        const next = updater(prev);
        if (!isCreating && selectedProfile && isAdmin) {
          void persistDraft(next, { silent: true });
        }
        return next;
      });
    },
    [isCreating, selectedProfile, isAdmin, persistDraft],
  );

  useEffect(() => {
    if (!profileId || !isAdmin) return;
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.code === "KeyS") {
        e.preventDefault();
        void persistDraft(draft);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [profileId, isAdmin, draft, persistDraft]);

  const handleDelete = async () => {
    if (!isAdmin || !selectedProfile || deleting) return;
    if (!window.confirm(`Delete agent "${selectedProfile.label}"?`)) return;
    setDeleting(true);
    try {
      await deleteProfile(selectedProfile.id);
      toast.success(`Deleted ${selectedProfile.label}.`);
      onSelectAgent(null);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete agent.");
    } finally {
      setDeleting(false);
    }
  };

  // =========================================================================
  // Directory View (`/agents`)
  // =========================================================================
  if (!profileId) {
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background">
        <header
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
        >
          <div className="flex min-w-0 items-center gap-1.5">
            <h1 className="text-sm font-semibold text-foreground">Agents</h1>
            {isAdmin && (
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label="New agent"
                title="New agent"
                onClick={() => onSelectAgent("new")}
                className="size-7 text-muted-foreground hover:text-foreground"
              >
                <Icon icon={Add01Icon} className="size-4" aria-hidden="true" />
              </Button>
            )}
          </div>
          {isAdmin && onOpenExecutors && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={onOpenExecutors}
              className="h-7 gap-1.5 px-2 text-xs text-muted-foreground hover:text-foreground"
            >
              <Icon icon={LaptopPhoneSyncIcon} className="size-3.5" aria-hidden="true" />
              Team Machines
            </Button>
          )}
        </header>

        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
          {!loaded && profiles.length === 0 ? (
            <div className="px-4 py-4">
              <SkeletonRows rows={4} />
            </div>
          ) : profiles.length === 0 ? (
            <div className="flex h-full flex-col items-center justify-center px-6 py-16 text-center">
              <Icon icon={Robot01Icon} className="size-7 text-muted-foreground/45" aria-hidden="true" />
              <p className="mt-3 text-sm font-medium text-foreground">No agents yet</p>
              <p className="mt-1 max-w-xs text-xs text-muted-foreground">
                Create an agent profile to listen on task boards, run jobs on Team Machines, and curate Spaces.
              </p>
              {isAdmin && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={() => onSelectAgent("new")}
                  className="mt-3 h-7 gap-1.5 text-xs"
                >
                  <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                  New agent
                </Button>
              )}
            </div>
          ) : (
            <div className="divide-y divide-border/40">
              {profiles.map((p) => {
                const isSingleton = p.session_mode === "singleton";
                const isExternal = p.runtime_kind === "external_harness";
                const delegates = p.can_invoke ?? [];
                return (
                  <div
                    key={p.id}
                    role="button"
                    tabIndex={0}
                    onClick={() => onSelectAgent(p.id)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter" || e.key === " ") {
                        e.preventDefault();
                        onSelectAgent(p.id);
                      }
                    }}
                    className="group flex cursor-pointer items-center gap-3 px-4 py-3 transition-colors hover:bg-accent/25"
                  >
                    <Icon
                      icon={Robot01Icon}
                      className="size-4 shrink-0 text-blue-500 dark:text-blue-400"
                      aria-hidden="true"
                    />
                    <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                      <div className="flex min-w-0 items-baseline gap-2">
                        <FadeText className="text-sm font-medium text-foreground">{p.label}</FadeText>
                        <span className="shrink-0 font-mono text-xs text-muted-foreground/75">@{p.slug}</span>
                        {p.description && (
                          <FadeText className="hidden min-w-0 text-xs text-muted-foreground md:block">
                            {p.description}
                          </FadeText>
                        )}
                      </div>
                      <div className="flex flex-wrap items-center gap-x-2 text-xs text-muted-foreground/80">
                        <span className="inline-flex items-center gap-1.5">
                          <span
                            className={`size-1.5 rounded-full ${
                              isSingleton ? "bg-emerald-500" : "bg-muted-foreground/45"
                            }`}
                          />
                          {isSingleton ? "Persistent" : "Per-task"}
                        </span>
                        <span aria-hidden="true">·</span>
                        <span>
                          {isExternal
                            ? `Harness ${p.external_harness || "external"}`
                            : p.model_route || "Auto model"}
                        </span>
                        {p.machine_pool && (
                          <>
                            <span aria-hidden="true">·</span>
                            <span>{p.machine_pool}</span>
                          </>
                        )}
                        {delegates.length > 0 && (
                          <>
                            <span aria-hidden="true">·</span>
                            <span className="inline-flex items-center gap-1">
                              <Icon icon={GitBranchIcon} className="size-3" aria-hidden="true" />
                              {delegates.join(", ")}
                            </span>
                          </>
                        )}
                      </div>
                    </div>
                    <div className="flex shrink-0 items-center gap-1">
                      {isSingleton && p.singleton_chat_id && (
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          onClick={(e) => {
                            e.stopPropagation();
                            onOpenChat(p.singleton_chat_id!);
                          }}
                          className="h-7 gap-1 px-2 text-xs text-muted-foreground opacity-0 transition-opacity hover:text-foreground group-hover:opacity-100 focus-visible:opacity-100"
                        >
                          <Icon icon={Message01Icon} className="size-3.5" aria-hidden="true" />
                          Thread
                        </Button>
                      )}
                      <Icon
                        icon={ArrowRight01Icon}
                        className="size-3.5 text-muted-foreground/40 transition-colors group-hover:text-foreground"
                        aria-hidden="true"
                      />
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </div>
    );
  }

  // =========================================================================
  // Detail / Create View (`/agents/<id>` or `/agents/new`)
  // =========================================================================
  if (!isCreating && loaded && !selectedProfile) {
    return (
      <div className="flex min-h-0 flex-1 flex-col items-center justify-center p-8 text-center">
        <p className="text-sm text-muted-foreground">Agent not found.</p>
        <Button variant="ghost" size="sm" onClick={() => onSelectAgent(null)} className="mt-2 text-xs">
          Back to Agents
        </Button>
      </div>
    );
  }

  const isPersistent = draft.session_mode === "singleton";
  const showPersistentThread = isPersistent && Boolean(selectedProfile?.singleton_chat_id);
  const linkedSpaces = spaces.filter((s) => draft.default_space_ids.includes(s.id));
  const selectedCadenceLabel =
    DREAM_CADENCES.find((c) => c.hours === draft.dream_interval_hours)?.label ??
    `Every ${draft.dream_interval_hours}h`;
  const latestDreamRun = dreamRuns[0] ?? null;

  const selectedMachineLabel =
    selectedExecutor?.label || selectedExecutor?.device_name || draft.machine_pool || "Select a machine…";
  const selectedHarnessLabel =
    selectedHarnessInfo?.display_name ||
    EXTERNAL_HARNESSES.find((h) => h.id === draft.external_harness)?.label ||
    draft.external_harness ||
    (selectedExecutor ? "Select a harness…" : "Select a machine first");

  const selectedModelLabel =
    activeModelChoices.find((c) => c.value === draft.model_route)?.label ||
    draft.model_route ||
    (isExternalRuntime ? "Default (harness default)" : "Auto (Workspace default)");
  const currentMcpMode = MCP_MODES.find((m) => m.id === draft.mcp_mode) ?? MCP_MODES[0];

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      {/* Shared 44px TOP_ROW toolbar */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-1.5 text-sm">
          <button
            type="button"
            onClick={() => onSelectAgent(null)}
            className="shrink-0 text-muted-foreground transition-colors hover:text-foreground"
          >
            Agents
          </button>
          <span className="text-muted-foreground/50">/</span>
          {!isCreating && selectedProfile ? (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  className="flex min-w-0 items-center gap-1 rounded-md px-1 py-0.5 font-semibold text-foreground transition-colors hover:bg-accent/50"
                >
                  <FadeText className="min-w-0">{draft.label || selectedProfile.label}</FadeText>
                  <Icon icon={ArrowDown01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="w-52">
                {showPersistentThread && (
                  <DropdownMenuItem onSelect={() => onOpenChat(selectedProfile.singleton_chat_id!)}>
                    <Icon icon={Message01Icon} className="size-3.5" aria-hidden="true" />
                    Open persistent thread
                  </DropdownMenuItem>
                )}
                {isAdmin && onOpenExecutors && (
                  <DropdownMenuItem onSelect={onOpenExecutors}>
                    <Icon icon={LaptopPhoneSyncIcon} className="size-3.5" aria-hidden="true" />
                    Team Machines
                  </DropdownMenuItem>
                )}
                {isAdmin && (
                  <>
                    <DropdownMenuSeparator />
                    <DropdownMenuItem
                      disabled={deleting}
                      className="text-destructive focus:text-destructive"
                      onSelect={() => void handleDelete()}
                    >
                      <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                      Delete agent
                    </DropdownMenuItem>
                  </>
                )}
              </DropdownMenuContent>
            </DropdownMenu>
          ) : (
            <span className="font-semibold text-foreground">New agent</span>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {saving && (
            <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
              <Spinner className="size-3" />
              Saving…
            </span>
          )}
          {!saving && !isCreating && dirtyText && isAdmin && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => void persistDraft(draft)}
              className="h-7 px-2.5 text-xs text-foreground"
            >
              Save
            </Button>
          )}
          {isCreating && isAdmin && (
            <Button
              type="button"
              size="sm"
              disabled={saving || !draft.label.trim()}
              onClick={() => void persistDraft(draft)}
              className="h-7 px-3 text-xs"
            >
              Create agent
            </Button>
          )}
        </div>
      </header>

      {/* Two-column document + drag-resizable properties inspector */}
      <div className="flex min-h-0 flex-1 flex-col overflow-hidden lg:flex-row">
        {/* Left: borderless document canvas */}
        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none px-6 py-7 lg:px-10">
          <div className="mx-auto max-w-2xl space-y-6">
            {/* Inline borderless title + @handle + summary */}
            <div className="space-y-1.5">
              <input
                type="text"
                value={draft.label}
                disabled={!isAdmin}
                onChange={(e) => {
                  const val = e.target.value;
                  setDirtyText(true);
                  setDraft((prev) => ({
                    ...prev,
                    label: val,
                    ...(!slugTouched ? { slug: slugify(val) } : {}),
                  }));
                }}
                onBlur={() => {
                  if (!isCreating && dirtyText) void persistDraft(draft, { silent: true });
                }}
                placeholder="Agent name"
                aria-label="Agent name"
                className="w-full border-0 bg-transparent text-lg font-semibold text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
              />
              <div className="flex items-center gap-1 font-mono text-xs text-muted-foreground">
                <span>@</span>
                <input
                  type="text"
                  value={draft.slug}
                  disabled={!isAdmin}
                  onChange={(e) => {
                    setSlugTouched(true);
                    setDirtyText(true);
                    setDraft((prev) => ({ ...prev, slug: slugify(e.target.value) }));
                  }}
                  onBlur={() => {
                    if (!isCreating && dirtyText) void persistDraft(draft, { silent: true });
                  }}
                  placeholder="agent-handle"
                  aria-label="Agent handle"
                  className="min-w-0 flex-1 border-0 bg-transparent font-mono text-xs text-muted-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
                />
              </div>
              <input
                type="text"
                value={draft.description}
                disabled={!isAdmin}
                onChange={(e) => {
                  setDirtyText(true);
                  setDraft((prev) => ({ ...prev, description: e.target.value }));
                }}
                onBlur={() => {
                  if (!isCreating && dirtyText) void persistDraft(draft, { silent: true });
                }}
                placeholder="Add a short role summary…"
                aria-label="Role summary"
                className="w-full border-0 bg-transparent pt-1 text-sm text-muted-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
              />
            </div>

            <div className="h-px bg-border/40" />

            {/* Borderless Instructions editor */}
            <section className="space-y-2">
              <div className="flex items-center justify-between">
                <span className="text-xs font-medium text-muted-foreground">Instructions</span>
                <span className="text-xs text-muted-foreground/60">System prompt</span>
              </div>
              <textarea
                ref={promptRef}
                value={draft.system_prompt}
                disabled={!isAdmin}
                onChange={(e) => {
                  setDirtyText(true);
                  setDraft((prev) => ({ ...prev, system_prompt: e.target.value }));
                }}
                onBlur={() => {
                  if (!isCreating && dirtyText) void persistDraft(draft, { silent: true });
                }}
                placeholder="Write this agent's responsibilities, delegation boundaries, and workflow instructions…"
                aria-label="Agent instructions"
                className="w-full resize-none overflow-hidden border-0 bg-transparent text-sm leading-relaxed text-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
              />
            </section>

            <div className="h-px bg-border/40" />

            {/* Borderless Delegation Graph list */}
            <section className="space-y-2">
              <div className="flex items-center justify-between">
                <span className="inline-flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
                  <Icon icon={GitBranchIcon} className="size-3.5" aria-hidden="true" />
                  Delegation
                </span>
                <span className="text-xs text-muted-foreground/60">
                  {draft.can_invoke.length === 0
                    ? "Cannot spawn subagents"
                    : `Can invoke ${draft.can_invoke.length}`}
                </span>
              </div>
              {otherProfiles.length === 0 ? (
                <p className="py-2 text-xs text-muted-foreground">No other agents in this workspace yet.</p>
              ) : (
                <div className="divide-y divide-border/35">
                  {otherProfiles.map((p) => {
                    const active = draft.can_invoke.includes(p.slug);
                    return (
                      <button
                        key={p.id}
                        type="button"
                        disabled={!isAdmin}
                        onClick={() =>
                          patchProperty((prev) => ({
                            ...prev,
                            can_invoke: prev.can_invoke.includes(p.slug)
                              ? prev.can_invoke.filter((s) => s !== p.slug)
                              : [...prev.can_invoke, p.slug],
                          }))
                        }
                        className="flex w-full items-center gap-2.5 py-2 text-left transition-colors hover:bg-accent/25 -mx-2 px-2 rounded-md"
                      >
                        <Icon
                          icon={Robot01Icon}
                          className={`size-3.5 shrink-0 ${
                            active ? "text-blue-500 dark:text-blue-400" : "text-muted-foreground/50"
                          }`}
                          aria-hidden="true"
                        />
                        <FadeText className={`text-sm ${active ? "font-medium text-foreground" : "text-muted-foreground"}`}>
                          {p.label}
                        </FadeText>
                        <span className="font-mono text-xs text-muted-foreground/65">@{p.slug}</span>
                        <span className="ml-auto shrink-0">
                          {active && <Icon icon={Tick02Icon} className="size-3.5 text-foreground" aria-hidden="true" />}
                        </span>
                      </button>
                    );
                  })}
                </div>
              )}
            </section>

            {/* Built-in per-agent Memory & Dreaming */}
            {!isCreating && selectedProfile && (
              <>
                <div className="h-px bg-border/40" />
                <section className="space-y-2.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-2">
                      <span className="inline-flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
                        <Icon icon={SparklesIcon} className="size-3.5" aria-hidden="true" />
                        Memory
                      </span>
                      <span className="text-xs text-muted-foreground/60">
                        {lastDreamAt ? `Last dreamed ${relativeTime(lastDreamAt)}` : "Not dreamed yet"}
                      </span>
                    </div>
                    {isAdmin && (
                      <div className="flex items-center gap-1">
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          onClick={() => {
                            setAddingNote((v) => !v);
                            setNewNotePath("");
                            setNewNoteContent("");
                          }}
                          className="h-6 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                        >
                          <Icon icon={Add01Icon} className="size-3" aria-hidden="true" />
                          Note
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          disabled={dreaming}
                          onClick={() => void handleDreamNow()}
                          className="h-6 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                        >
                          {dreaming ? (
                            <Spinner className="size-3" />
                          ) : (
                            <Icon icon={SparklesIcon} className="size-3" aria-hidden="true" />
                          )}
                          {dreaming ? "Dreaming…" : "Dream now"}
                        </Button>
                      </div>
                    )}
                  </div>

                  {addingNote && isAdmin && (
                    <form
                      onSubmit={(e) => {
                        e.preventDefault();
                        if (!newNotePath.trim() || !newNoteContent.trim()) return;
                        void handleSaveMemoryFile(newNotePath.trim(), newNoteContent.trim()).then(() => {
                          setAddingNote(false);
                          setNewNotePath("");
                          setNewNoteContent("");
                        });
                      }}
                      className="space-y-2 rounded-lg border border-border/50 bg-muted/15 p-3"
                    >
                      <input
                        type="text"
                        autoFocus
                        value={newNotePath}
                        onChange={(e) => setNewNotePath(e.target.value)}
                        placeholder="filename.md (e.g. MEMORY.md or environment.md)"
                        className="w-full border-0 bg-transparent font-mono text-xs text-foreground placeholder:text-muted-foreground/55 shadow-none outline-none"
                      />
                      <textarea
                        rows={4}
                        value={newNoteContent}
                        onChange={(e) => setNewNoteContent(e.target.value)}
                        placeholder="Durable facts, preferences, or hardware gotchas…"
                        className="w-full resize-none border-0 bg-transparent text-xs leading-relaxed text-foreground placeholder:text-muted-foreground/55 shadow-none outline-none"
                      />
                      <div className="flex justify-end gap-1.5">
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          onClick={() => setAddingNote(false)}
                          className="h-6 px-2 text-xs"
                        >
                          Cancel
                        </Button>
                        <Button
                          type="submit"
                          size="sm"
                          disabled={!newNotePath.trim() || !newNoteContent.trim()}
                          className="h-6 px-2.5 text-xs"
                        >
                          Save note
                        </Button>
                      </div>
                    </form>
                  )}

                  {loadingMemory && memoryFiles.length === 0 ? (
                    <p className="py-1 text-xs text-muted-foreground">Loading memory…</p>
                  ) : memoryFiles.length === 0 ? (
                    <p className="py-1 text-xs text-muted-foreground">
                      No memory notes yet. Run Dream now or let this agent accumulate durable notes across sessions.
                    </p>
                  ) : (
                    <div className="divide-y divide-border/35">
                      {memoryFiles.map((file) => {
                        const isOpen = openMemoryPath === file.path;
                        return (
                          <div key={file.id} className="py-1.5">
                            <div className="group flex items-center gap-2 -mx-2 px-2 py-1 rounded-md hover:bg-accent/25">
                              <button
                                type="button"
                                onClick={() => {
                                  if (isOpen) {
                                    setOpenMemoryPath(null);
                                  } else {
                                    setOpenMemoryPath(file.path);
                                    setMemoryDraftContent(file.content);
                                  }
                                }}
                                className="flex min-w-0 flex-1 items-center gap-2 text-left"
                              >
                                <Icon icon={File01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                                <span className="font-mono text-xs font-medium text-foreground">{file.path}</span>
                                <span className="text-xs text-muted-foreground/65">
                                  · {file.updated_by} · {relativeTime(file.updated_at)}
                                </span>
                              </button>
                              {isAdmin && (
                                <button
                                  type="button"
                                  aria-label={`Delete ${file.path}`}
                                  onClick={() => void handleDeleteMemoryFile(file.path)}
                                  className="shrink-0 p-1 text-muted-foreground opacity-0 transition-opacity hover:text-destructive group-hover:opacity-100 focus-visible:opacity-100"
                                >
                                  <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                                </button>
                              )}
                            </div>
                            {isOpen && (
                              <div className="mt-1.5 pl-5">
                                <textarea
                                  rows={Math.min(16, Math.max(4, memoryDraftContent.split("\n").length + 1))}
                                  value={memoryDraftContent}
                                  disabled={!isAdmin}
                                  onChange={(e) => setMemoryDraftContent(e.target.value)}
                                  onBlur={() => {
                                    if (isAdmin && memoryDraftContent !== file.content) {
                                      void handleSaveMemoryFile(file.path, memoryDraftContent, file.title);
                                    }
                                  }}
                                  className="w-full resize-none rounded-lg border border-border/40 bg-muted/15 p-3 font-mono text-xs leading-relaxed text-foreground shadow-none outline-none"
                                />
                              </div>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  )}

                  {latestDreamRun && (
                    <p className="pt-1 text-xs text-muted-foreground/75">
                      Last consolidation ({relativeTime(latestDreamRun.started_at)}):{" "}
                      {latestDreamRun.status === "failed"
                        ? latestDreamRun.error || "Failed"
                        : latestDreamRun.summary || latestDreamRun.status}
                    </p>
                  )}
                </section>
              </>
            )}
          </div>
        </div>

        {/* Right: Drag-resizable Properties inspector rail */}
        <aside
          data-scrollable
          style={{ width: undefined }}
          className={`relative shrink-0 overflow-y-auto overscroll-none border-t border-border/50 px-5 py-5 lg:border-l lg:border-t-0 ${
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
            className="space-y-5 lg:w-[var(--inspector-w)]"
            style={{ "--inspector-w": `${inspectorWidth - 40}px` } as React.CSSProperties}
          >
            {/* Persistence & Runtime */}
            <div className="space-y-0.5">
              <PropertyRow label="Persistence" title="Whether this agent keeps one infinite thread or starts fresh per task">
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      <span
                        className={`size-1.5 shrink-0 rounded-full ${
                          isPersistent ? "bg-emerald-500" : "bg-muted-foreground/50"
                        }`}
                      />
                      <FadeText className="flex-1">
                        {isPersistent ? "Persistent (Unified brain)" : "Per-task (Fresh per job)"}
                      </FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-60">
                    <DropdownMenuItem
                      onSelect={() => patchProperty((prev) => ({ ...prev, session_mode: "singleton" }))}
                    >
                      <span className="size-1.5 rounded-full bg-emerald-500" />
                      <div className="flex-1">
                        <div className="text-xs font-medium">Persistent (Unified brain)</div>
                        <div className="text-2xs text-muted-foreground">One infinite APEC thread across channels</div>
                      </div>
                      {isPersistent && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      onSelect={() => patchProperty((prev) => ({ ...prev, session_mode: "per_task" }))}
                    >
                      <span className="size-1.5 rounded-full bg-muted-foreground/50" />
                      <div className="flex-1">
                        <div className="text-xs font-medium">Per-task (Fresh per job)</div>
                        <div className="text-2xs text-muted-foreground">Isolated thread spawned for each task</div>
                      </div>
                      {!isPersistent && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>

              {showPersistentThread && (
                <PropertyRow label="Brain thread">
                  <button
                    type="button"
                    onClick={() => onOpenChat(selectedProfile!.singleton_chat_id!)}
                    className="inline-flex items-center gap-1.5 rounded-md px-1.5 py-1 text-xs text-blue-500 transition-colors hover:bg-accent/50 dark:text-blue-400"
                  >
                    <Icon icon={Message01Icon} className="size-3.5" aria-hidden="true" />
                    Open persistent thread
                  </button>
                </PropertyRow>
              )}

              <PropertyRow label="Runtime">
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      <Icon icon={CpuIcon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                      <FadeText className="flex-1">
                        {isExternalRuntime ? "External harness" : "Guild"}
                      </FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-56">
                    <DropdownMenuItem
                      onSelect={() =>
                        patchProperty((prev) => ({
                          ...prev,
                          runtime_kind: "guild",
                          external_harness: "",
                          machine_pool: "",
                        }))
                      }
                    >
                      <div className="flex-1">
                        <div className="text-xs font-medium">Guild</div>
                        <div className="text-2xs text-muted-foreground">Built-in runtime with APEC persistence</div>
                      </div>
                      {!isExternalRuntime && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      onSelect={() =>
                        patchProperty((prev) => ({
                          ...prev,
                          runtime_kind: "external_harness",
                          external_harness: "",
                          model_route: "",
                        }))
                      }
                    >
                      <div className="flex-1">
                        <div className="text-xs font-medium">External harness</div>
                        <div className="text-2xs text-muted-foreground">Detected CLI harness on a Team Machine</div>
                      </div>
                      {isExternalRuntime && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>

              {isExternalRuntime && (
                <>
                  <PropertyRow label="Machine">
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <button
                          type="button"
                          disabled={!isAdmin}
                          className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                        >
                          {selectedExecutor && (
                            <span
                              className={`size-1.5 shrink-0 rounded-full ${
                                selectedExecutor.online ? "bg-emerald-500" : "bg-muted-foreground/40"
                              }`}
                            />
                          )}
                          <FadeText className="flex-1">{selectedMachineLabel}</FadeText>
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="start" className="w-60">
                        <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                          Select Team Machine
                        </DropdownMenuLabel>
                        {executors.length === 0 ? (
                          <DropdownMenuItem disabled>No Team Machines enrolled</DropdownMenuItem>
                        ) : (
                          executors.map((ex) => {
                            const exKey = ex.pool || ex.machine_id;
                            const exName = ex.label || ex.device_name || ex.machine_id;
                            const installedCount = (ex.harness_status ?? []).filter(
                              (h) => h.installed === true || (h.installed === undefined && h.status !== "unavailable"),
                            ).length;
                            const isSelected = selectedExecutor?.machine_id === ex.machine_id;
                            return (
                              <DropdownMenuItem
                                key={ex.machine_id}
                                onSelect={() =>
                                  patchProperty((prev) => ({
                                    ...prev,
                                    machine_pool: exKey,
                                    external_harness: "",
                                    model_route: "",
                                  }))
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
                                    {installedCount > 0
                                      ? `${installedCount} ${installedCount === 1 ? "harness" : "harnesses"} detected`
                                      : "No harnesses detected"}
                                  </div>
                                </div>
                                {isSelected && <Icon icon={Tick02Icon} className="size-3.5" />}
                              </DropdownMenuItem>
                            );
                          })
                        )}
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </PropertyRow>

                  <PropertyRow label="Harness">
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <button
                          type="button"
                          disabled={!isAdmin || !selectedExecutor}
                          className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-50"
                        >
                          {selectedHarnessInfo && (
                            <span
                              className={`size-1.5 shrink-0 rounded-full ${
                                selectedHarnessInfo.status === "healthy" ? "bg-emerald-500" : "bg-amber-500"
                              }`}
                            />
                          )}
                          <FadeText className="flex-1">{selectedHarnessLabel}</FadeText>
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="start" className="w-60">
                        <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                          Detected on {selectedMachineLabel}
                        </DropdownMenuLabel>
                        {detectedHarnesses.length === 0 ? (
                          <DropdownMenuItem disabled>No installed harnesses reported yet</DropdownMenuItem>
                        ) : (
                          detectedHarnesses.map((h) => {
                            const healthy = h.status === "healthy";
                            const modelsCount = h.models?.length ?? 0;
                            return (
                              <DropdownMenuItem
                                key={h.harness}
                                onSelect={() =>
                                  patchProperty((prev) => ({
                                    ...prev,
                                    external_harness: h.harness,
                                    model_route:
                                      h.models && h.models.includes(prev.model_route) ? prev.model_route : "",
                                  }))
                                }
                              >
                                <span
                                  className={`size-1.5 shrink-0 rounded-full ${
                                    healthy ? "bg-emerald-500" : "bg-amber-500"
                                  }`}
                                />
                                <div className="min-w-0 flex-1">
                                  <div className="text-xs font-medium">
                                    {h.display_name || h.harness}
                                  </div>
                                  <div className="text-2xs text-muted-foreground">
                                    {healthy
                                      ? modelsCount > 0
                                        ? `${modelsCount} ${modelsCount === 1 ? "model" : "models"}`
                                        : "Ready"
                                      : h.error || h.status}
                                  </div>
                                </div>
                                {draft.external_harness === h.harness && <Icon icon={Tick02Icon} className="size-3.5" />}
                              </DropdownMenuItem>
                            );
                          })
                        )}
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </PropertyRow>
                </>
              )}

              <PropertyRow label="Model">
                <DropdownMenu
                  onOpenChange={(open) => {
                    if (open) setCustomModelInput(draft.model_route);
                  }}
                >
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin || (isExternalRuntime && !draft.external_harness)}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-50"
                    >
                      <FadeText className="flex-1">
                        {isExternalRuntime && !draft.external_harness
                          ? "Select a harness first"
                          : selectedModelLabel}
                      </FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-60">
                    <DropdownMenuItem onSelect={() => patchProperty((prev) => ({ ...prev, model_route: "" }))}>
                      <span className="flex-1 text-xs">
                        {isExternalRuntime ? "Default (harness default)" : "Auto (Workspace default)"}
                      </span>
                      {!draft.model_route && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    {activeModelChoices.map((c) => (
                      <DropdownMenuItem
                        key={c.value}
                        onSelect={() => patchProperty((prev) => ({ ...prev, model_route: c.value }))}
                      >
                        <FadeText className="flex-1 text-xs">{c.label}</FadeText>
                        {draft.model_route === c.value && <Icon icon={Tick02Icon} className="size-3.5" />}
                      </DropdownMenuItem>
                    ))}
                    <DropdownMenuSeparator />
                    <form
                      className="flex items-center gap-1 px-2 py-1"
                      onSubmit={(e) => {
                        e.preventDefault();
                        patchProperty((prev) => ({ ...prev, model_route: customModelInput.trim() }));
                      }}
                    >
                      <input
                        type="text"
                        value={customModelInput}
                        onChange={(e) => setCustomModelInput(e.target.value)}
                        onKeyDown={(e) => e.stopPropagation()}
                        placeholder="Custom model…"
                        className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground placeholder:text-muted-foreground/60 shadow-none outline-none"
                      />
                      <button
                        type="submit"
                        className="shrink-0 text-xs font-medium text-muted-foreground hover:text-foreground"
                      >
                        Set
                      </button>
                    </form>
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>
            </div>

            <div className="h-px bg-border/40" />

            {/* Memory & Knowledge Spaces */}
            <div className="space-y-1">
              <div className="px-1.5 pb-0.5 text-xs font-medium text-muted-foreground">Memory & Knowledge</div>
              <ToolSwitchRow
                label="Auto-dream consolidation"
                hint="Periodically consolidate this agent's recent activity into its personal Memory notes"
                checked={draft.dream_enabled}
                disabled={!isAdmin}
                onChange={(v) => patchProperty((prev) => ({ ...prev, dream_enabled: v }))}
              />

              {draft.dream_enabled && (
                <PropertyRow label="Dream cadence">
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <button
                        type="button"
                        disabled={!isAdmin}
                        className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                      >
                        <FadeText className="flex-1">{selectedCadenceLabel}</FadeText>
                      </button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent align="start" className="w-44">
                      {DREAM_CADENCES.map((c) => (
                        <DropdownMenuItem
                          key={c.hours}
                          onSelect={() => patchProperty((prev) => ({ ...prev, dream_interval_hours: c.hours }))}
                        >
                          <span className="flex-1 text-xs">{c.label}</span>
                          {draft.dream_interval_hours === c.hours && <Icon icon={Tick02Icon} className="size-3.5" />}
                        </DropdownMenuItem>
                      ))}
                    </DropdownMenuContent>
                  </DropdownMenu>
                </PropertyRow>
              )}

              <PropertyRow label="Knowledge" title="Shared team Knowledge Spaces this agent can search and read">
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      <Icon icon={Layers01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                      <FadeText className="flex-1">
                        {linkedSpaces.length === 0
                          ? "None"
                          : linkedSpaces.map((s) => s.name).join(", ")}
                      </FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-56">
                    <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                      Shared Knowledge Spaces (read & search)
                    </DropdownMenuLabel>
                    <DropdownMenuSeparator />
                    {spaces.length === 0 ? (
                      <DropdownMenuItem disabled>No Spaces available</DropdownMenuItem>
                    ) : (
                      spaces.map((s) => {
                        const active = draft.default_space_ids.includes(s.id);
                        return (
                          <DropdownMenuItem
                            key={s.id}
                            onSelect={(e) => {
                              e.preventDefault();
                              patchProperty((prev) => ({
                                ...prev,
                                default_space_ids: prev.default_space_ids.includes(s.id)
                                  ? prev.default_space_ids.filter((id) => id !== s.id)
                                  : [...prev.default_space_ids, s.id],
                              }));
                            }}
                          >
                            <FadeText className="flex-1 text-xs">{s.name}</FadeText>
                            {active && <Icon icon={Tick02Icon} className="size-3.5" />}
                          </DropdownMenuItem>
                        );
                      })
                    )}
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>
            </div>

            <div className="h-px bg-border/40" />

            {/* Concrete Tools & MCP Integrations */}
            <div className="space-y-2">
              <div className="px-1.5 text-xs font-medium text-muted-foreground">Tools & Integrations</div>

              <div className="space-y-0.5">
                <PropertyRow label="MCP policy">
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <button
                        type="button"
                        disabled={!isAdmin}
                        className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                      >
                        <Icon icon={PlugSocketIcon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                        <FadeText className="flex-1">{currentMcpMode.label}</FadeText>
                      </button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent align="start" className="w-56">
                      {MCP_MODES.map((m) => (
                        <DropdownMenuItem
                          key={m.id}
                          onSelect={() => patchProperty((prev) => ({ ...prev, mcp_mode: m.id }))}
                        >
                          <div className="flex-1">
                            <div className="text-xs font-medium">{m.label}</div>
                            <div className="text-2xs text-muted-foreground">{m.hint}</div>
                          </div>
                          {draft.mcp_mode === m.id && <Icon icon={Tick02Icon} className="size-3.5" />}
                        </DropdownMenuItem>
                      ))}
                    </DropdownMenuContent>
                  </DropdownMenu>
                </PropertyRow>

                {(draft.mcp_mode === "selected" || draft.mcp_mode === "denylist") && (
                  <PropertyRow label={draft.mcp_mode === "denylist" ? "Blocked" : "Integrations"}>
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <button
                          type="button"
                          disabled={!isAdmin}
                          className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                        >
                          <FadeText className="flex-1">
                            {draft.mcp_integrations.length === 0
                              ? "Select integrations…"
                              : draft.mcp_integrations.join(", ")}
                          </FadeText>
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="start" className="max-h-64 w-56 overflow-y-auto overscroll-none">
                        {integrations.length === 0 ? (
                          <DropdownMenuItem disabled>No workspace integrations</DropdownMenuItem>
                        ) : (
                          integrations.map((intg) => {
                            const key = intg.name;
                            const active = draft.mcp_integrations.includes(key);
                            return (
                              <DropdownMenuItem
                                key={key}
                                onSelect={(e) => {
                                  e.preventDefault();
                                  patchProperty((prev) => ({
                                    ...prev,
                                    mcp_integrations: prev.mcp_integrations.includes(key)
                                      ? prev.mcp_integrations.filter((k) => k !== key)
                                      : [...prev.mcp_integrations, key],
                                  }));
                                }}
                              >
                                <FadeText className="flex-1 text-xs">{intg.label || key}</FadeText>
                                {active && <Icon icon={Tick02Icon} className="size-3.5" />}
                              </DropdownMenuItem>
                            );
                          })
                        )}
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </PropertyRow>
                )}

                {draft.mcp_mode !== "none" && (
                  <>
                    <PropertyRow label="Allow tools" title="Comma-separated tool patterns (e.g. gitlab:*, channel_task_*)">
                      <input
                        type="text"
                        value={draft.tool_allowlist_csv}
                        disabled={!isAdmin}
                        onChange={(e) => {
                          setDirtyText(true);
                          setDraft((prev) => ({ ...prev, tool_allowlist_csv: e.target.value }));
                        }}
                        onBlur={() => {
                          if (!isCreating && dirtyText) void persistDraft(draft, { silent: true });
                        }}
                        placeholder="All (*)"
                        className="w-full rounded-md border-0 bg-transparent px-1.5 py-1 font-mono text-2xs text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none hover:bg-accent/30"
                      />
                    </PropertyRow>
                    <PropertyRow label="Deny tools" title="Comma-separated tool patterns to block">
                      <input
                        type="text"
                        value={draft.tool_denylist_csv}
                        disabled={!isAdmin}
                        onChange={(e) => {
                          setDirtyText(true);
                          setDraft((prev) => ({ ...prev, tool_denylist_csv: e.target.value }));
                        }}
                        onBlur={() => {
                          if (!isCreating && dirtyText) void persistDraft(draft, { silent: true });
                        }}
                        placeholder="None"
                        className="w-full rounded-md border-0 bg-transparent px-1.5 py-1 font-mono text-2xs text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none hover:bg-accent/30"
                      />
                    </PropertyRow>
                  </>
                )}
              </div>

              <div className="space-y-0.5 pt-1">
                <div className="px-1.5 pb-0.5 text-2xs text-muted-foreground/80">Built-in tool groups</div>
                <ToolSwitchRow
                  label="Machine shell & files"
                  hint="machine_exec, machine_read, machine_write on connected Team Machines"
                  checked={draft.include_machine_tools}
                  disabled={!isAdmin}
                  onChange={(v) => patchProperty((prev) => ({ ...prev, include_machine_tools: v }))}
                />
                <ToolSwitchRow
                  label="Spaces read & write"
                  hint="Search, read, and update documents in linked Team Spaces"
                  checked={draft.include_space_tools}
                  disabled={!isAdmin}
                  onChange={(v) => patchProperty((prev) => ({ ...prev, include_space_tools: v }))}
                />
                <ToolSwitchRow
                  label="Thread history search"
                  hint="Search and recall archived turns from immutable thread history"
                  checked={draft.include_guild_history_tools}
                  disabled={!isAdmin}
                  onChange={(v) => patchProperty((prev) => ({ ...prev, include_guild_history_tools: v }))}
                />
                <ToolSwitchRow
                  label="Show in @mentions & boards"
                  hint="Allow teammates to @mention this agent in channels and attach it to board columns"
                  checked={draft.available_in_work}
                  disabled={!isAdmin}
                  onChange={(v) => patchProperty((prev) => ({ ...prev, available_in_work: v }))}
                />
              </div>
            </div>

            {machines.length > 0 && (
              <>
                <div className="h-px bg-border/40" />
                <div className="space-y-1">
                  <div className="flex items-center justify-between px-1.5">
                    <span className="text-xs font-medium text-muted-foreground">Connected machines</span>
                    {isAdmin && onOpenExecutors && (
                      <button
                        type="button"
                        onClick={onOpenExecutors}
                        className="text-xs text-muted-foreground transition-colors hover:text-foreground"
                      >
                        Manage
                      </button>
                    )}
                  </div>
                  <div className="space-y-0.5">
                    {machines.map((m) => (
                      <div key={m.machine_id} className="flex items-center gap-2 px-1.5 py-1 text-xs">
                        <span
                          className={`size-1.5 shrink-0 rounded-full ${
                            m.connected ? "bg-emerald-500" : "bg-muted-foreground/40"
                          }`}
                        />
                        <FadeText className="flex-1 text-foreground/90">{m.name}</FadeText>
                        <span className="text-2xs text-muted-foreground">
                          {m.connected ? "online" : "offline"}
                        </span>
                      </div>
                    ))}
                  </div>
                </div>
              </>
            )}
          </div>
        </aside>
      </div>
    </div>
  );
}
