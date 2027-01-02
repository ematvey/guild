// Top-level Agents workspace surface (`/agents`, `/agents/new`, `/agents/<id>`).
// Built to Guild's modern Work UI standard (`DESIGN.md` / `docs/work-ui.md`):
// - Shared 44px TOP_ROW toolbar with breadcrumb + chevron action menu
// - Borderless document-style main canvas (inline title, @slug, role summary,
//   auto-growing instructions editor, and per-agent memory workspace)
// - Drag-resizable right-hand Properties inspector rail with ghost dropdown
//   pickers, concrete MCP/tool configuration, and explicit Save / Revert.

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
  ArrowRight01Icon,
  CpuIcon,
  Delete02Icon,
  LaptopPhoneSyncIcon,
  Layers01Icon,
  Message01Icon,
  PlugSocketIcon,
  RefreshIcon,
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
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import { HarnessIcon, formatHarnessName } from "../../components/HarnessIcon";
import { trackDrag } from "../../lib/drag";
import { listTeamExecutors, type HarnessHealthInfo, type TeamExecutor } from "../../lib/api/executors";
import { activeSwarmRows } from "./active-swarms";
import { SwarmConversation, TaskConversation } from "./SwarmConversation";
import { useAllTasks } from "../channels/channel-tasks-store";
import {
  createAdHocSwarm,
  getSwarmInstance,
  listSwarmsWithInstances,
  type AddSwarmPeerInput,
  type AgentSwarm,
  type SwarmInstance,
} from "../../lib/api/swarms";
import { personalMachineToExecutor } from "../../lib/api/machines";
import { listAccessTeams } from "../access/access-api";
import {
  setSyncedProfileMemory,
  setSyncedSwarmInstances,
  setSyncedSwarms,
  setSyncedTeamExecutors,
  useSyncedProfileMemory,
  useSyncedSwarmInstances,
  useSyncedSwarms,
  useSyncedTeamExecutors,
  useTaskDetailReconnectEpoch,
} from "../../lib/workspace-sync-store";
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
import { useSpaces } from "../spaces/spaces-store";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import { useWorkProfiles } from "../thread/work-profiles-store";
import { AgentMemoryWorkspace, type MemoryViewMode } from "./AgentMemoryWorkspace";
import { AgentResponsibility } from "./AgentResponsibility";
import { SwarmEditorPanel } from "./SwarmEditorPanel";
import { SwarmMemberEditor, memberInput, memberInputFromSummary, type Choice } from "./SwarmMemberEditor";

type AgentHealthStatus = {
  healthy: boolean;
  reason?: string;
};

type ExecutorHarnessSupport = {
  compatible: boolean;
  reason?: string;
  harnessInfo?: HarnessHealthInfo;
};

function formatHarnessUnhealthyReason(h: HarnessHealthInfo): string {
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

function getExecutorHarnessSupport(executor: TeamExecutor, harnessName: string): ExecutorHarnessSupport {
  if (!executor.online) {
    return { compatible: false, reason: "Offline" };
  }
  const normalizedHarness = harnessName.trim().toLowerCase();
  if (!normalizedHarness) {
    return { compatible: true };
  }
  const displayHarness = formatHarnessName(harnessName);
  const harnesses = executor.harnesses ?? [];
  const harnessInfo = harnesses.find((h) => h.harness.toLowerCase() === normalizedHarness);
  if (!harnessInfo || harnessInfo.installed === false || harnessInfo.status === "unavailable") {
    return { compatible: false, reason: `${displayHarness} not available` };
  }
  if (harnessInfo.status !== "healthy") {
    return {
      compatible: false,
      reason: `${displayHarness} ${formatHarnessUnhealthyReason(harnessInfo)}`,
      harnessInfo,
    };
  }
  if ((harnessInfo.models?.length ?? 0) === 0) {
    return {
      compatible: false,
      reason: `${displayHarness} has no models`,
      harnessInfo,
    };
  }
  return { compatible: true, harnessInfo };
}

function findExecutorByPool(executors: TeamExecutor[], poolKey: string): TeamExecutor | null {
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

function getAgentHealth(
  profile: {
    runtime_kind?: string | null;
    machine_pool?: string | null;
    external_harness?: string | null;
  },
  executors: TeamExecutor[],
): AgentHealthStatus {
  if (profile.runtime_kind !== "external_harness") {
    return { healthy: true };
  }
  const harnessName = (profile.external_harness ?? "").trim();
  if (!harnessName) {
    return { healthy: false, reason: "no harness selected" };
  }
  const poolKey = (profile.machine_pool ?? "").trim();
  if (!poolKey) {
    const hasSupportingExecutor = executors.some((ex) => getExecutorHarnessSupport(ex, harnessName).compatible);
    if (hasSupportingExecutor) {
      return { healthy: true };
    }
    return {
      healthy: false,
      reason: `No online machine has a healthy ${formatHarnessName(harnessName)} harness`,
    };
  }
  const executor = findExecutorByPool(executors, poolKey);
  if (!executor || !executor.online) {
    return { healthy: false, reason: "machine offline" };
  }
  const compat = getExecutorHarnessSupport(executor, harnessName);
  if (!compat.compatible) {
    return { healthy: false, reason: compat.reason || "harness unavailable" };
  }
  return { healthy: true };
}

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
  sponsor_id: string;
  label: string;
  slug: string;
  description: string;
  model_route: string;
  system_prompt: string;
  session_mode: "singleton" | "per_task";
  runtime_kind: "guild" | "external_harness";
  external_harness: string;
  machine_pool: string;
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
  allowed_teams: string[];
}

function slugify(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^[^a-z0-9]+|-+$/g, "")
    .slice(0, 64);
}

function sanitizeHandleInput(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9-]/g, "")
    .slice(0, 64);
}

function normalizeHandle(slug: string, fallbackLabel: string): string {
  const trimmed = slug
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 64);
  return trimmed || slugify(fallbackLabel);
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
    sponsor_id: "",
    description: "",
    model_route: "",
    system_prompt: "",
    session_mode: "per_task",
    runtime_kind: "guild",
    external_harness: "claude",
    machine_pool: "",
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
    sponsor_id: p.sponsor_id ?? "",
    description: p.description ?? "",
    model_route: p.model_route ?? "",
    system_prompt: p.system_prompt ?? "",
    session_mode: p.session_mode === "singleton" ? "singleton" : "per_task",
    runtime_kind: p.runtime_kind === "external_harness" ? "external_harness" : "guild",
    external_harness: p.external_harness || "claude",
    machine_pool: p.machine_pool ?? "",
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
    allowed_teams: Array.isArray(p.allowed_teams) ? p.allowed_teams : [],
  };
}

function buildPayload(draft: AgentDraft, base: ProfileRow | null): UpsertProfileInput {
  const label = draft.label.trim();
  const slug = normalizeHandle(draft.slug, label);
  // Keep inherited permissions unset unless that control was edited.
  const original = base ? draftFromProfile(base) : null;
  const policy = { ...base?.mcp_policy };
  if (draft.mcp_mode !== original?.mcp_mode) policy.mode = draft.mcp_mode || "all_allowed";
  if (JSON.stringify(draft.mcp_integrations) !== JSON.stringify(original?.mcp_integrations))
    policy.integrations = draft.mcp_integrations;
  if (draft.tool_allowlist_csv !== original?.tool_allowlist_csv)
    policy.tool_allowlist = parseList(draft.tool_allowlist_csv);
  if (draft.tool_denylist_csv !== original?.tool_denylist_csv)
    policy.tool_denylist = parseList(draft.tool_denylist_csv);
  for (const key of ["include_machine_tools", "include_space_tools", "include_guild_history_tools"] as const) {
    if (draft[key] !== original?.[key]) policy[key] = draft[key];
  }
  return {
    slug,
    label,
    sponsor_id: draft.sponsor_id,
    description: draft.description.trim(),
    harness_id: base?.harness_id || undefined,
    model_route: draft.model_route.trim(),
    system_prompt: draft.system_prompt,
    mcp_policy: policy,
    egress_profile: base?.egress_profile,
    subagent_policy: base?.subagent_policy ?? { enabled: false },
    allowed_teams: draft.allowed_teams,
    default_space_ids: draft.default_space_ids,
    runtime_kind: draft.runtime_kind,
    session_mode: draft.session_mode,
    can_invoke: base?.can_invoke ?? [],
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

function PropertyRow({ label, title, children }: { label: string; title?: string; children: React.ReactNode }) {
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

type AdHocParticipantDraft = {
  key: string;
  profileId?: string;
  input: UpsertProfileInput;
};

function AdHocSwarmLauncher({
  templates,
  profiles,
  executors,
  modelChoices,
  integrations,
  onBack,
  onLaunched,
}: {
  templates: AgentSwarm[];
  profiles: ProfileRow[];
  executors: TeamExecutor[];
  modelChoices: Choice[];
  integrations: Choice[];
  onBack: () => void;
  onLaunched: (instance: SwarmInstance) => void;
}) {
  const [personal, setPersonal] = useState(true);
  const [teamId, setTeamId] = useState("");
  const [templateSwarmId, setTemplateSwarmId] = useState<string | null>(null);
  const [teams, setTeams] = useState<{ id: string; label: string }[]>([]);
  const [label, setLabel] = useState("");
  const [instructions, setInstructions] = useState("");
  const [machinePool, setMachinePool] = useState("");
  const [message, setMessage] = useState("");
  const [participants, setParticipants] = useState<AdHocParticipantDraft[]>([]);
  const [expandedKey, setExpandedKey] = useState<string | null>(null);
  const [launching, setLaunching] = useState(false);

  useEffect(() => {
    let cancelled = false;
    void listAccessTeams()
      .then((rows) => {
        if (!cancelled) setTeams(rows ?? []);
      })
      .catch(() => {
        /* ignore */
      });
    return () => {
      cancelled = true;
    };
  }, []);

  function applyBlueprint(tpl: AgentSwarm) {
    setTemplateSwarmId(tpl.id);
    setLabel(tpl.label);
    setPersonal(Boolean(tpl.personal || !tpl.team_id));
    setTeamId(tpl.personal ? "" : tpl.team_id || "");
    setInstructions(tpl.instructions ?? "");
    setMachinePool(tpl.machine_pool ?? "");
    const nextParts: AdHocParticipantDraft[] = (tpl.participants ?? []).map((p, idx) => ({
      key: `tpl-${tpl.id}-${idx}-${Date.now()}`,
      profileId: p.id,
      input: memberInputFromSummary(p),
    }));
    setParticipants(nextParts);
    setExpandedKey(null);
  }

  function addExistingProfile(p: ProfileRow) {
    const key = `prof-${p.id}-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`;
    setParticipants((prev) => [...prev, { key, profileId: p.id, input: memberInput(p) }]);
    setExpandedKey(key);
  }

  function addCustomPeer() {
    const key = `custom-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`;
    setParticipants((prev) => [
      ...prev,
      {
        key,
        input: {
          label: "",
          slug: "",
          description: "",
          system_prompt: "",
          model_route: "",
          runtime_kind: "guild",
          external_harness: "",
          machine_pool: "",
          mcp_policy: {
            mode: "all_allowed",
            include_machine_tools: true,
            include_space_tools: true,
            include_guild_history_tools: true,
          },
          subagent_policy: { enabled: false },
          session_mode: "per_task",
          available_in_work: false,
          allowed_teams: [],
          is_default_thread: false,
          is_default_routine: false,
        },
      },
    ]);
    setExpandedKey(key);
  }

  async function launch() {
    if (launching) return;
    if (participants.length === 0) {
      toast.error("Add at least one participant.");
      return;
    }
    if (!personal && !teamId) {
      toast.error("Select a team or switch scope to Personal.");
      return;
    }
    setLaunching(true);
    try {
      const specs: AddSwarmPeerInput[] = participants.map((item) => {
        const runtimeKind = item.input.runtime_kind || "guild";
        const extHarness = runtimeKind === "external_harness" ? (item.input.external_harness?.trim() ?? "") : "";
        return {
          profile_id: item.profileId,
          handle: item.input.slug.trim() || undefined,
          label: item.input.label.trim() || item.input.slug.trim() || "Agent",
          role_summary: item.profileId ? item.input.description.trim() : item.input.description.trim() || undefined,
          system_prompt: item.profileId
            ? item.input.system_prompt.trim()
            : item.input.system_prompt.trim() || undefined,
          model_route: item.profileId ? item.input.model_route.trim() : item.input.model_route.trim() || undefined,
          runtime_kind: runtimeKind,
          external_harness: item.profileId ? extHarness : extHarness || undefined,
          machine_pool: item.profileId
            ? (item.input.machine_pool?.trim() ?? "")
            : item.input.machine_pool?.trim() || undefined,
          harness_id: item.input.harness_id || undefined,
          mcp_policy: item.input.mcp_policy,
        };
      });
      const created = await createAdHocSwarm({
        personal,
        team_id: personal ? undefined : teamId,
        template_swarm_id: templateSwarmId || undefined,
        label: label.trim() || "Swarm",
        instructions: instructions.trim() || undefined,
        machine_pool: machinePool.trim() || undefined,
        message: message.trim() || undefined,
        participants: specs,
      });
      toast.success(`Launched ${created.label || created.slug}`);
      onLaunched(created);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not launch swarm");
    } finally {
      setLaunching(false);
    }
  }

  const selectedMachineLabel = machinePool.trim()
    ? executors.find((ex) => ex.machine_id === machinePool || ex.pool === machinePool)?.label || machinePool
    : "Any compatible machine";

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
          <span className="text-muted-foreground/50">/</span>
          <span className="font-semibold text-foreground">Launch swarm</span>
        </div>
        <Button
          type="button"
          size="sm"
          disabled={launching || participants.length === 0}
          onClick={() => void launch()}
          className="h-7 px-3 text-xs"
        >
          {launching ? "Launching…" : "Launch swarm"}
        </Button>
      </header>

      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto px-6 py-6">
        <div className="mx-auto max-w-2xl space-y-6">
          {templates.length > 0 && (
            <div className="flex items-center justify-between gap-3 border-b border-border/50 pb-4 text-xs">
              <div className="text-muted-foreground">Start from a reusable blueprint or configure from scratch.</div>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button type="button" variant="ghost" size="sm" className="h-7 gap-1 px-2 text-xs">
                    <span>Use template</span>
                    <Icon icon={ArrowDown01Icon} className="size-3.5" aria-hidden="true" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="w-60">
                  <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">
                    Swarm templates
                  </DropdownMenuLabel>
                  {templates.map((tpl) => (
                    <DropdownMenuItem key={tpl.id} onSelect={() => applyBlueprint(tpl)}>
                      <FadeText className="flex-1 text-xs">{tpl.label}</FadeText>
                      <span className="text-2xs text-muted-foreground">{tpl.participants?.length ?? 0} peers</span>
                    </DropdownMenuItem>
                  ))}
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )}

          <div className="space-y-2">
            <input
              type="text"
              aria-label="Swarm name"
              value={label}
              onChange={(e) => setLabel(e.target.value)}
              placeholder="Swarm name"
              className="w-full border-0 bg-transparent text-xl font-semibold text-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
            />
            <div className="flex flex-wrap items-center gap-4 text-xs text-muted-foreground">
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => {
                    setPersonal(true);
                    setTeamId("");
                  }}
                  className={
                    personal ? "font-medium text-foreground underline underline-offset-4" : "hover:text-foreground"
                  }
                >
                  Personal
                </button>
                {teams.length > 0 && (
                  <button
                    type="button"
                    onClick={() => {
                      setPersonal(false);
                      if (!teamId && teams[0]) setTeamId(teams[0].id);
                    }}
                    className={
                      !personal ? "font-medium text-foreground underline underline-offset-4" : "hover:text-foreground"
                    }
                  >
                    Team
                  </button>
                )}
              </div>
              {!personal && teams.length > 0 && (
                <select
                  aria-label="Owning team"
                  value={teamId}
                  onChange={(e) => setTeamId(e.target.value)}
                  className="bg-transparent text-xs text-foreground outline-none"
                >
                  {teams.map((t) => (
                    <option key={t.id} value={t.id}>
                      {t.label}
                    </option>
                  ))}
                </select>
              )}
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <button type="button" className="text-xs text-muted-foreground hover:text-foreground">
                    Machine: <span className="text-foreground">{selectedMachineLabel}</span>
                  </button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="start" className="w-60">
                  <DropdownMenuItem onSelect={() => setMachinePool("")}>
                    <span className="flex-1 text-xs">Any compatible machine</span>
                    {!machinePool && <Icon icon={Tick02Icon} className="size-3.5" />}
                  </DropdownMenuItem>
                  {executors.map((ex) => (
                    <DropdownMenuItem key={ex.machine_id} onSelect={() => setMachinePool(ex.machine_id)}>
                      <FadeText className="flex-1 text-xs">{ex.label || ex.device_name || ex.machine_id}</FadeText>
                      {machinePool === ex.machine_id && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                  ))}
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          </div>

          <div className="space-y-1.5">
            <div className="text-xs font-medium text-muted-foreground">Shared instructions</div>
            <CompactMarkdownEditor
              docKey="adhoc-swarm-instructions"
              ariaLabel="Shared instructions"
              value={instructions}
              editable
              onChange={setInstructions}
              placeholder="Shared goals, constraints, and coordination instructions for the swarm…"
              minHeightClassName="min-h-[5rem]"
            />
          </div>

          <div className="space-y-2 border-t border-border/50 pt-4">
            <div className="flex items-center justify-between gap-2">
              <div className="text-xs font-medium text-muted-foreground">Participants ({participants.length})</div>
              <div className="flex items-center gap-2">
                {profiles.length > 0 && (
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <Button type="button" variant="ghost" size="sm" className="h-7 gap-1 px-2 text-xs">
                        <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                        <span>Add agent</span>
                      </Button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent align="end" className="max-h-64 w-60 overflow-y-auto">
                      {profiles.map((p) => (
                        <DropdownMenuItem key={p.id} onSelect={() => addExistingProfile(p)}>
                          <FadeText className="flex-1 text-xs">{p.label}</FadeText>
                          <span className="font-mono text-2xs text-muted-foreground">@{p.slug}</span>
                        </DropdownMenuItem>
                      ))}
                    </DropdownMenuContent>
                  </DropdownMenu>
                )}
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={addCustomPeer}
                  className="h-7 gap-1 px-2 text-xs"
                >
                  <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                  <span>Custom peer</span>
                </Button>
              </div>
            </div>

            {participants.length === 0 ? (
              <p className="py-2 text-xs text-muted-foreground">
                Add one or more agents or custom peers to compose this swarm.
              </p>
            ) : (
              <div className="divide-y divide-border/50">
                {participants.map((item) => {
                  const isOpen = expandedKey === item.key;
                  return (
                    <div key={item.key} className="py-2">
                      <div className="flex items-center justify-between gap-2 text-xs">
                        <button
                          type="button"
                          onClick={() => setExpandedKey(isOpen ? null : item.key)}
                          className="flex min-w-0 flex-1 items-center gap-2 text-left"
                        >
                          <FadeText className="font-medium text-foreground">
                            {item.input.label || "Untitled peer"}
                          </FadeText>
                          {item.input.slug && (
                            <span className="shrink-0 font-mono text-muted-foreground">@{item.input.slug}</span>
                          )}
                          {item.input.model_route && (
                            <FadeText className="min-w-0 text-muted-foreground">· {item.input.model_route}</FadeText>
                          )}
                        </button>
                        <button
                          type="button"
                          onClick={() => setParticipants((prev) => prev.filter((p) => p.key !== item.key))}
                          className="shrink-0 text-muted-foreground hover:text-destructive"
                        >
                          Remove
                        </button>
                      </div>
                      {isOpen && (
                        <div className="mt-2">
                          <SwarmMemberEditor
                            id={item.key}
                            value={item.input}
                            existing={false}
                            compact
                            showMachinePool
                            instructionsHint="Initial instructions for this peer"
                            onChange={(nextInput) =>
                              setParticipants((prev) =>
                                prev.map((p) => (p.key === item.key ? { ...p, input: nextInput } : p)),
                              )
                            }
                            modelChoices={modelChoices}
                            integrations={integrations}
                            executors={executors}
                          />
                        </div>
                      )}
                    </div>
                  );
                })}
              </div>
            )}
          </div>

          <div className="space-y-1.5 border-t border-border/50 pt-4">
            <div className="text-xs font-medium text-muted-foreground">Opening message</div>
            <textarea
              rows={3}
              aria-label="Opening message"
              value={message}
              onChange={(e) => setMessage(e.target.value)}
              placeholder="What should the swarm work on first?"
              className="w-full resize-none border-0 bg-transparent text-sm leading-relaxed text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
            />
          </div>
        </div>
      </div>
    </div>
  );
}

function DirectSwarmRunLoader({
  instanceId,
  initialInstance,
  template,
  runView,
  changeView,
  onChat,
  onEdit,
  onBack,
  onTask,
  isAdmin,
  profiles,
  modelChoices,
  integrations,
  executors,
  onSavedTemplate,
}: {
  instanceId: string;
  initialInstance?: SwarmInstance;
  template?: AgentSwarm;
  runView?: string;
  changeView: (view: string) => void;
  onChat: (id: string) => void;
  onEdit?: () => void;
  onBack: () => void;
  onTask: (id: string) => void;
  isAdmin: boolean;
  profiles: ProfileRow[];
  modelChoices: Choice[];
  integrations: Choice[];
  executors: TeamExecutor[];
  onSavedTemplate: (saved: AgentSwarm) => void;
}) {
  const [seed, setSeed] = useState<SwarmInstance | null>(null);
  const [error, setError] = useState(false);

  useEffect(() => {
    if (initialInstance) return;
    let cancelled = false;
    setSeed(null);
    setError(false);
    void getSwarmInstance(instanceId)
      .then((inst) => {
        if (!cancelled) setSeed(inst);
      })
      .catch(() => {
        if (!cancelled) setError(true);
      });
    return () => {
      cancelled = true;
    };
  }, [instanceId, initialInstance]);

  const resolved = initialInstance ?? seed;
  if (!resolved) {
    return (
      <div className="p-6 text-sm text-muted-foreground">
        <button type="button" onClick={onBack}>
          Agents
        </button>{" "}
        · {error ? "Conversation unavailable" : "Loading swarm…"}
      </div>
    );
  }
  return (
    <SwarmConversation
      runView={runView}
      changeView={changeView}
      swarm={template}
      instance={resolved}
      onChat={onChat}
      onEdit={onEdit}
      onBack={onBack}
      onTask={onTask}
      isAdmin={isAdmin}
      profiles={profiles}
      modelChoices={modelChoices}
      integrations={integrations}
      executors={executors}
      onSavedTemplate={onSavedTemplate}
    />
  );
}

export function AgentsWorkspacePage({
  profileId,
  memoryFile = null,
  memoryMode = "preview",
  role,
  onSelectAgent,
  onOpenTask,
  onSelectMemoryFile,
  onChangeMemoryMode,
  onOpenChat,
  onOpenExecutors,
}: {
  profileId: string | null;
  memoryFile?: string | null;
  memoryMode?: MemoryViewMode;
  role: string;
  onOpenTask: (id: string) => void;
  onSelectAgent: (nextProfileId: string | null) => void;
  onSelectMemoryFile?: (path: string | null) => void;
  onChangeMemoryMode?: (mode: MemoryViewMode) => void;
  onOpenChat: (chatId: string) => void;
  onOpenExecutors?: () => void;
}) {
  const { tasks, loaded: tasksLoaded } = useAllTasks();
  const isAdmin = role === "admin";
  const adminStore = useAdminProfiles();
  const workStore = useWorkProfiles();
  const llmConfig = useAdminLLMConfig();
  const { spaces } = useSpaces();
  const machines = useMachines() ?? [];

  const [integrations, setIntegrations] = useState<IntegrationRow[]>([]);
  const [executors, setExecutors] = useState<TeamExecutor[]>([]);
  const [refreshingExecutors, setRefreshingExecutors] = useState(false);
  const [swarms, setSwarms] = useState<AgentSwarm[]>([]);
  const [swarmInstances, setSwarmInstances] = useState<SwarmInstance[]>([]);
  const [swarmsLoaded, setSwarmsLoaded] = useState(false);
  const swarmRoute = profileId?.startsWith("swarm:") ? profileId.slice("swarm:".length) : null;
  const [swarmIdFromRoute = null, runView = ""] = swarmRoute?.split("~") ?? [];
  const effectiveProfileId = profileId && profileId.startsWith("swarm:") ? null : profileId;
  const [selectedSwarmId, setSelectedSwarmId] = useState<string | null>(swarmIdFromRoute);
  const syncedSwarms = useSyncedSwarms();
  const syncedSwarmInstances = useSyncedSwarmInstances();
  const syncedExecutors = useSyncedTeamExecutors();

  useEffect(() => {
    if (syncedSwarmInstances !== null) {
      setSwarmInstances(syncedSwarmInstances);
    }
  }, [syncedSwarmInstances]);

  useEffect(() => {
    if (syncedSwarms !== null) {
      setSwarms(syncedSwarms);
      setSwarmsLoaded(true);
      if (syncedSwarmInstances !== null) {
        return;
      }
    }
    let cancelled = false;
    void listSwarmsWithInstances()
      .then(({ swarms: rows, instances: insts }) => {
        if (!cancelled) {
          const list = Array.isArray(rows) ? rows : [];
          const instList = Array.isArray(insts) ? insts : [];
          setSyncedSwarms(list);
          setSyncedSwarmInstances(instList);
          setSwarms(list);
          setSwarmInstances(instList);
        }
      })
      .catch(() => {
        /* ignore if swarms endpoint is unavailable */
      })
      .finally(() => {
        if (!cancelled) setSwarmsLoaded(true);
      });
    return () => {
      cancelled = true;
    };
  }, [syncedSwarms, syncedSwarmInstances]);

  useEffect(() => {
    if (swarmIdFromRoute) {
      setSelectedSwarmId(swarmIdFromRoute);
    } else if (effectiveProfileId) {
      setSelectedSwarmId(null);
    } else {
      setSelectedSwarmId(null);
    }
  }, [swarmIdFromRoute, effectiveProfileId]);

  const handleSelectSwarm = useCallback(
    (nextSwarmId: string | null) => {
      setSelectedSwarmId(nextSwarmId);
      if (nextSwarmId) {
        onSelectAgent(`swarm:${nextSwarmId}`);
      } else {
        onSelectAgent(null);
      }
    },
    [onSelectAgent],
  );

  const handleSwarmSaved = useCallback(
    (saved: AgentSwarm) => {
      setSwarms((prev) => {
        const idx = prev.findIndex((s) => s.id === saved.id);
        const next = idx >= 0 ? prev.map((s) => (s.id === saved.id ? saved : s)) : [...prev, saved];
        return [...next].sort((a, b) => a.label.localeCompare(b.label));
      });
      setSelectedSwarmId(saved.id);
      onSelectAgent(`swarm:${saved.id}`);
      window.dispatchEvent(new Event("guild:swarms-changed"));
    },
    [onSelectAgent],
  );

  const handleSwarmDeleted = useCallback(
    (deletedId: string) => {
      setSwarms((prev) => prev.filter((s) => s.id !== deletedId));
      setSelectedSwarmId(null);
      onSelectAgent(null);
      window.dispatchEvent(new Event("guild:swarms-changed"));
    },
    [onSelectAgent],
  );

  const refreshExecutors = useCallback(async () => {
    if (!isAdmin) return;
    setRefreshingExecutors(true);
    try {
      const rows = await listTeamExecutors();
      const list = rows ?? [];
      setSyncedTeamExecutors(list);
      setExecutors(list);
    } catch {
      /* ignore */
    } finally {
      setRefreshingExecutors(false);
    }
  }, [isAdmin]);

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
    return () => {
      cancelled = true;
    };
  }, [isAdmin]);

  useEffect(() => {
    if (!isAdmin) return;
    if (syncedExecutors !== null) {
      setExecutors(syncedExecutors);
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
      });
    return () => {
      cancelled = true;
    };
  }, [isAdmin, syncedExecutors]);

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
    if (isAdmin) {
      return adminStore.profiles;
    }
    return workStore.profiles.map((p) => ({
      id: p.id,
      org_id: "",
      slug: p.slug,
      label: p.label,
      sponsor_id: p.sponsor_id,
      sponsor_name: p.sponsor_name,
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

  const loaded = isAdmin ? adminStore.loaded : workStore.loaded;

  const isCreating = effectiveProfileId === "new";
  const selectedProfile = useMemo(
    () =>
      !effectiveProfileId || isCreating
        ? null
        : (profiles.find((p) => p.id === effectiveProfileId || p.slug === effectiveProfileId) ?? null),
    [effectiveProfileId, isCreating, profiles],
  );

  const [draft, setDraft] = useState<AgentDraft>(emptyDraft);
  const [savedDraft, setSavedDraft] = useState<AgentDraft>(emptyDraft);
  const [slugTouched, setSlugTouched] = useState(false);
  const [saving, setSaving] = useState(false);
  const savingRef = useRef(saving);
  useEffect(() => {
    savingRef.current = saving;
  }, [saving]);
  const [deleting, setDeleting] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const [customModelInput, setCustomModelInput] = useState("");
  const labelRef = useRef<HTMLTextAreaElement | null>(null);
  const descriptionRef = useRef<HTMLTextAreaElement | null>(null);

  // Per-agent built-in Memory & Dreaming state.
  const [memoryFiles, setMemoryFiles] = useState<AgentMemoryFile[]>([]);
  const [dreamRuns, setDreamRuns] = useState<AgentDreamRun[]>([]);
  const [lastDreamAt, setLastDreamAt] = useState<string | null>(null);
  const [loadingMemory, setLoadingMemory] = useState(false);
  const [dreamingProfileId, setDreamingProfileId] = useState<string | null>(null);
  const dreaming = Boolean(selectedProfile?.id && dreamingProfileId === selectedProfile.id);
  const memoryReqSeqRef = useRef(0);
  const lastMemoryProfileIdRef = useRef<string | null>(null);
  const syncedMemory = useSyncedProfileMemory(selectedProfile?.id);
  const workspaceReconnectEpoch = useTaskDetailReconnectEpoch();

  const refreshMemory = useCallback(async (id: string) => {
    if (lastMemoryProfileIdRef.current !== id) return;
    const seq = ++memoryReqSeqRef.current;
    setLoadingMemory(true);
    try {
      const snap = await getProfileMemory(id);
      if (memoryReqSeqRef.current !== seq || lastMemoryProfileIdRef.current !== id) return;
      setSyncedProfileMemory(id, snap);
      setMemoryFiles(snap.files ?? []);
      setDreamRuns(snap.dream_runs ?? []);
      setLastDreamAt(snap.last_dream_at ?? null);
    } catch {
      if (memoryReqSeqRef.current !== seq || lastMemoryProfileIdRef.current !== id) return;
      setMemoryFiles([]);
      setDreamRuns([]);
      setLastDreamAt(null);
    } finally {
      if (memoryReqSeqRef.current === seq && lastMemoryProfileIdRef.current === id) {
        setLoadingMemory(false);
      }
    }
  }, []);

  useEffect(() => {
    if (!selectedProfile?.id || isCreating || !syncedMemory) return;
    memoryReqSeqRef.current += 1;
    setMemoryFiles(syncedMemory.files ?? []);
    setDreamRuns(syncedMemory.dream_runs ?? []);
    setLastDreamAt(syncedMemory.last_dream_at ?? null);
    setLoadingMemory(false);
  }, [selectedProfile?.id, isCreating, syncedMemory]);

  useEffect(() => {
    setDeleteDialogOpen(false);
    if (!selectedProfile?.id || isCreating) {
      lastMemoryProfileIdRef.current = null;
      memoryReqSeqRef.current += 1;
      setLoadingMemory(false);
      setMemoryFiles([]);
      setDreamRuns([]);
      setLastDreamAt(null);
      return;
    }
    const profileChanged = lastMemoryProfileIdRef.current !== selectedProfile.id;
    lastMemoryProfileIdRef.current = selectedProfile.id;
    if (syncedMemory) {
      setMemoryFiles(syncedMemory.files ?? []);
      setDreamRuns(syncedMemory.dream_runs ?? []);
      setLastDreamAt(syncedMemory.last_dream_at ?? null);
      setLoadingMemory(false);
    } else {
      if (profileChanged) {
        setMemoryFiles([]);
        setDreamRuns([]);
        setLastDreamAt(null);
        setLoadingMemory(true);
      }
      void refreshMemory(selectedProfile.id);
    }
  }, [selectedProfile?.id, isCreating, refreshMemory, workspaceReconnectEpoch]);

  const handleSaveMemoryFile = async (path: string, content: string, title?: string, original?: AgentMemoryFile) => {
    if (!isAdmin || !selectedProfile) return;
    const targetProfileId = selectedProfile.id;
    try {
      await upsertProfileMemoryFile(targetProfileId, {
        path,
        title,
        content,
        file_id: original?.id,
        expected_updated_at: original?.updated_at,
      });
      toast.success(`Saved ${path}.`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save memory note.");
    }
  };

  const handleDeleteMemoryFile = async (path: string) => {
    if (!isAdmin || !selectedProfile) return;
    const targetProfileId = selectedProfile.id;
    try {
      await deleteProfileMemoryFile(targetProfileId, path);
      toast.success(`Removed ${path}.`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete memory note.");
    }
  };

  const handleDreamNow = async () => {
    if (!isAdmin || !selectedProfile || dreaming) return;
    const targetProfileId = selectedProfile.id;
    setDreamingProfileId(targetProfileId);
    try {
      const run = await triggerProfileDream(targetProfileId);
      if (run.status === "failed") {
        toast.error("Dream failed", {
          description: run.error || "Memory consolidation failed.",
        });
      } else {
        const changed = run.files_changed?.length ?? 0;
        if (run.status === "skipped" || changed === 0) {
          toast.success("Memory is up to date", {
            description: "No new durable facts found since the last dream.",
          });
        } else {
          toast.success(`Memory updated (${changed} ${changed === 1 ? "note" : "notes"})`, {
            description: run.summary || undefined,
          });
        }
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not consolidate memory.");
    } finally {
      setDreamingProfileId((prev) => (prev === targetProfileId ? null : prev));
    }
  };

  const isDirty = useMemo(() => JSON.stringify(draft) !== JSON.stringify(savedDraft), [draft, savedDraft]);
  const isDirtyRef = useRef(isDirty);
  isDirtyRef.current = isDirty;
  const loadedProfileKeyRef = useRef<string | null>(null);

  useEffect(() => {
    const nextKey = isCreating ? "__new__" : (selectedProfile?.id ?? null);
    const switchedProfile = loadedProfileKeyRef.current !== nextKey;

    if (isCreating) {
      if (!switchedProfile && isDirtyRef.current) return;
      loadedProfileKeyRef.current = nextKey;
      const fresh = emptyDraft();
      setDraft(fresh);
      setSavedDraft(fresh);
      setSlugTouched(false);
    } else if (selectedProfile) {
      if (!switchedProfile && isDirtyRef.current) return;
      loadedProfileKeyRef.current = nextKey;
      const loadedDraft = draftFromProfile(selectedProfile);
      setDraft(loadedDraft);
      setSavedDraft(loadedDraft);
      setSlugTouched(true);
    } else {
      loadedProfileKeyRef.current = null;
      const fresh = emptyDraft();
      setDraft(fresh);
      setSavedDraft(fresh);
      setSlugTouched(false);
    }
  }, [isCreating, selectedProfile?.id, selectedProfile?.revision]);

  useLayoutEffect(() => {
    const el = labelRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${el.scrollHeight}px`;
  }, [draft.label, selectedProfile?.id, isCreating]);

  useLayoutEffect(() => {
    const el = descriptionRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${el.scrollHeight}px`;
  }, [draft.description, selectedProfile?.id, isCreating]);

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

  // Match selected Machine (by machine_id, pool, or label) to inspect its live detected harnesses.
  const isExternalRuntime = draft.runtime_kind === "external_harness";
  const selectedExecutor = useMemo(
    () => findExecutorByPool(executors, draft.machine_pool),
    [executors, draft.machine_pool],
  );

  // Aggregate all unique harnesses detected across ALL enrolled executors
  // (plus the currently selected draft.external_harness if not currently detected).
  const aggregatedHarnesses = useMemo(() => {
    const byKey = new Map<
      string,
      {
        harness: string;
        displayName: string;
        compatibleMachineCount: number;
      }
    >();

    for (const ex of executors) {
      const raw = ex.harnesses ?? [];
      for (const h of raw) {
        const installed = h.installed === true || (h.installed === undefined && h.status !== "unavailable");
        if (!installed) continue;
        const key = h.harness.trim().toLowerCase();
        if (!key) continue;
        const existing = byKey.get(key) ?? {
          harness: h.harness,
          displayName: formatHarnessName(h.harness),
          compatibleMachineCount: 0,
        };
        if (ex.online && h.status === "healthy" && (h.models?.length ?? 0) > 0) {
          existing.compatibleMachineCount += 1;
        }
        byKey.set(key, existing);
      }
    }

    const currentHarness = draft.external_harness.trim();
    if (currentHarness && !byKey.has(currentHarness.toLowerCase())) {
      byKey.set(currentHarness.toLowerCase(), {
        harness: currentHarness,
        displayName: formatHarnessName(currentHarness),
        compatibleMachineCount: 0,
      });
    }

    return Array.from(byKey.values()).sort((a, b) => a.displayName.localeCompare(b.displayName));
  }, [executors, draft.external_harness]);

  const availableExternalModels = useMemo(() => {
    if (!isExternalRuntime) return [];
    const harnessName = draft.external_harness.trim();
    if (!harnessName) return [];

    if (!draft.machine_pool.trim()) {
      const seen = new Set<string>();
      const union: string[] = [];
      for (const ex of executors) {
        const compat = getExecutorHarnessSupport(ex, harnessName);
        if (!compat.compatible || !compat.harnessInfo?.models) continue;
        for (const m of compat.harnessInfo.models) {
          if (!m || seen.has(m)) continue;
          seen.add(m);
          union.push(m);
        }
      }
      return union;
    }

    if (!selectedExecutor) return [];
    const compat = getExecutorHarnessSupport(selectedExecutor, harnessName);
    if (!compat.compatible || !compat.harnessInfo?.models) return [];
    return compat.harnessInfo.models;
  }, [isExternalRuntime, draft.external_harness, draft.machine_pool, executors, selectedExecutor]);

  const activeModelChoices = useMemo(() => {
    if (isExternalRuntime) {
      return availableExternalModels.map((m) => ({ value: m, label: m }));
    }
    return modelChoices;
  }, [isExternalRuntime, availableExternalModels, modelChoices]);

  const draftHealth = useMemo(() => getAgentHealth(draft, executors), [draft, executors]);
  const externalModelUnavailableReason = useMemo(() => {
    if (!isExternalRuntime || !draft.external_harness) return null;
    if (!draftHealth.healthy) return draftHealth.reason ?? "unavailable";
    return null;
  }, [isExternalRuntime, draft.external_harness, draftHealth]);

  const latestDraftRef = useRef(draft);
  latestDraftRef.current = draft;

  const persistDraft = useCallback(
    async (nextDraft: AgentDraft, opts?: { silent?: boolean }) => {
      if (!isAdmin || savingRef.current) return;
      const label = nextDraft.label.trim();
      const slug = normalizeHandle(nextDraft.slug, label);
      if (!label || !slug) {
        if (!opts?.silent) toast.error("Name and handle are required.");
        return;
      }
      const targetKey = isCreating ? "__new__" : (selectedProfile?.id ?? null);
      const targetId = selectedProfile?.id ?? null;
      const normalizedDraft = slug === nextDraft.slug ? nextDraft : { ...nextDraft, slug };
      savingRef.current = true;
      setSaving(true);
      try {
        const payload = buildPayload(normalizedDraft, selectedProfile);
        if (isCreating) {
          const created = await createProfile(payload);
          toast.success(`Created ${created.label}.`);
          if (loadedProfileKeyRef.current === targetKey) {
            setSavedDraft(normalizedDraft);
            if (latestDraftRef.current === nextDraft) {
              setDraft(normalizedDraft);
            }
            onSelectAgent(created.id);
          }
        } else if (targetId) {
          await updateProfile(targetId, payload);
          if (loadedProfileKeyRef.current === targetKey) {
            setSavedDraft(normalizedDraft);
            if (latestDraftRef.current === nextDraft) {
              setDraft(normalizedDraft);
            }
          }
          if (!opts?.silent) toast.success("Saved.");
        }
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not save agent.");
      } finally {
        savingRef.current = false;
        setSaving(false);
      }
    },
    [isAdmin, isCreating, selectedProfile, onSelectAgent],
  );

  const patchProperty = useCallback((updater: (prev: AgentDraft) => AgentDraft) => {
    setDraft((prev) => updater(prev));
  }, []);

  const handleRevert = useCallback(() => {
    setDraft(savedDraft);
  }, [savedDraft]);

  useEffect(() => {
    if (!effectiveProfileId || selectedSwarmId !== null || !isAdmin) return;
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
  }, [effectiveProfileId, selectedSwarmId, isAdmin, isCreating, isDirty, draft, persistDraft]);

  const handleConfirmDelete = async () => {
    if (!isAdmin || !selectedProfile || deleting) return;
    setDeleting(true);
    try {
      await deleteProfile(selectedProfile.id);
      setDeleteDialogOpen(false);
      toast.success(`Deleted ${selectedProfile.label}.`);
      onSelectAgent(null);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete agent.");
    } finally {
      setDeleting(false);
    }
  };

  // =========================================================================
  // Swarm Detail / Create / Launch View
  // =========================================================================
  const combinedExecutors = useMemo(() => {
    const map = new Map<string, TeamExecutor>();
    for (const ex of executors) map.set(ex.machine_id, ex);
    for (const m of machines) {
      if (!map.has(m.machine_id)) map.set(m.machine_id, personalMachineToExecutor(m));
    }
    return Array.from(map.values());
  }, [executors, machines]);
  const integrationChoices = useMemo(() => integrations.map((i) => ({ value: i.name, label: i.name })), [integrations]);
  const runs = activeSwarmRows(swarms, tasks, swarmInstances);
  if (swarmIdFromRoute === "launch") {
    return (
      <AdHocSwarmLauncher
        templates={swarms}
        profiles={profiles}
        executors={combinedExecutors}
        modelChoices={modelChoices}
        integrations={integrationChoices}
        onBack={() => handleSelectSwarm(null)}
        onLaunched={(created) => {
          setSwarmInstances((prev) => [created, ...prev.filter((i) => i.id !== created.id)]);
          setSyncedSwarmInstances([created, ...swarmInstances.filter((i) => i.id !== created.id)]);
          handleSelectSwarm("run:" + created.id);
        }}
      />
    );
  }
  if (swarmIdFromRoute?.startsWith("task:")) {
    const task = tasks.find(
      (t) => t.id === swarmIdFromRoute.slice(5) && t.assignee_type === "swarm" && t.swarm_instance_slug,
    );
    if (!task)
      return (
        <div className="p-6 text-sm text-muted-foreground">
          <button onClick={() => handleSelectSwarm(null)}>Agents</button> ·{" "}
          {tasksLoaded ? "Conversation unavailable" : "Loading swarm…"}
        </div>
      );
    const template = swarms.find((s) => s.id === task.assignee_id);
    return (
      <TaskConversation
        key={task.id + task.swarm_instance_slug}
        runView={runView}
        changeView={(view) => onSelectAgent("swarm:" + swarmIdFromRoute + "~" + view)}
        task={task}
        template={template}
        onChat={onOpenChat}
        onBack={() => handleSelectSwarm(null)}
        onTask={onOpenTask}
        onEdit={isAdmin && template ? () => handleSelectSwarm(template.id) : undefined}
        isAdmin={isAdmin}
        profiles={profiles}
        modelChoices={modelChoices}
        integrations={integrationChoices}
        executors={combinedExecutors}
        onSavedTemplate={handleSwarmSaved}
      />
    );
  }
  const direct = swarms.flatMap((swarm) => (swarm.instances ?? []).map((instance) => ({ swarm, instance })));
  if (swarmIdFromRoute?.startsWith("start:")) {
    const team = swarms.find((s) => s.id === swarmIdFromRoute.slice(6));
    if (!team?.can_start)
      return (
        <div className="p-6 text-sm text-muted-foreground">
          <button onClick={() => handleSelectSwarm(null)}>Agents</button> · Conversation unavailable
        </div>
      );
    return (
      <SwarmConversation
        key={swarmIdFromRoute}
        runView={runView}
        changeView={(view) => onSelectAgent("swarm:" + swarmIdFromRoute + "~" + view)}
        swarm={team}
        onChat={onOpenChat}
        onEdit={isAdmin || team.personal ? () => handleSelectSwarm(team.id) : undefined}
        onBack={() => handleSelectSwarm(null)}
        onStarted={(id) => handleSelectSwarm("run:" + id)}
        onTask={onOpenTask}
        isAdmin={isAdmin}
        profiles={profiles}
        modelChoices={modelChoices}
        integrations={integrationChoices}
        executors={combinedExecutors}
        onSavedTemplate={handleSwarmSaved}
      />
    );
  }
  if (swarmIdFromRoute?.startsWith("run:")) {
    const instanceId = swarmIdFromRoute.slice(4);
    const activeFromDirect = direct.find(({ instance }) => instance.id === instanceId);
    const activeFromAll = swarmInstances.find((inst) => inst.id === instanceId);
    const resolvedInstance = activeFromAll ?? activeFromDirect?.instance;
    const template =
      activeFromDirect?.swarm ??
      (resolvedInstance?.swarm_id ? swarms.find((s) => s.id === resolvedInstance.swarm_id) : undefined);
    return (
      <DirectSwarmRunLoader
        key={instanceId}
        instanceId={instanceId}
        initialInstance={resolvedInstance}
        template={template}
        runView={runView}
        changeView={(view) => onSelectAgent("swarm:" + swarmIdFromRoute + "~" + view)}
        onChat={onOpenChat}
        onEdit={template && (isAdmin || template.personal) ? () => handleSelectSwarm(template.id) : undefined}
        onBack={() => handleSelectSwarm(null)}
        onTask={onOpenTask}
        isAdmin={isAdmin}
        profiles={profiles}
        modelChoices={modelChoices}
        integrations={integrationChoices}
        executors={combinedExecutors}
        onSavedTemplate={handleSwarmSaved}
      />
    );
  }
  if (selectedSwarmId !== null) {
    const isCreatingSwarm = selectedSwarmId === "new";
    const activeSwarm = isCreatingSwarm
      ? null
      : (swarms.find((s) => s.id === selectedSwarmId || s.slug === selectedSwarmId) ?? null);
    return (
      <SwarmEditorPanel
        swarm={activeSwarm}
        onStart={() => handleSelectSwarm("start:" + selectedSwarmId)}
        isCreating={isCreatingSwarm}
        profiles={profiles}
        isAdmin={isAdmin}
        onBack={() => handleSelectSwarm(null)}
        modelChoices={modelChoices}
        integrations={integrations.map((i) => ({ value: i.name, label: i.name }))}
        onSaved={handleSwarmSaved}
        onDeleted={handleSwarmDeleted}
      />
    );
  }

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
            <MobileShellHeaderLeading />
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
          <div className="flex shrink-0 items-center gap-1">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => handleSelectSwarm("launch")}
              className="h-7 gap-1.5 px-2 text-xs text-muted-foreground hover:text-foreground"
            >
              <Icon icon={UserGroupIcon} className="size-3.5" aria-hidden="true" />
              New swarm
            </Button>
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
          </div>
        </header>

        <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
          {runs.length > 0 && (
            <section aria-label="Active swarms" className="border-b border-border/50 py-2">
              <h2 className="px-4 py-1 text-xs font-semibold text-muted-foreground">Active swarms</h2>
              {runs.map((run) => (
                <button
                  key={run.route}
                  onClick={() => handleSelectSwarm(run.route)}
                  className="flex w-full items-center gap-3 px-4 py-2 text-left hover:bg-accent/50"
                >
                  <div className="min-w-0 flex-1">
                    <FadeText className="text-sm font-medium">{run.slug}</FadeText>
                    <FadeText className="text-xs text-muted-foreground">{run.detail}</FadeText>
                  </div>
                  <span className="shrink-0 text-xs text-muted-foreground">
                    {run.total} members · {run.working ? run.working + " working" : run.idle}
                  </span>
                  <Icon icon={ArrowRight01Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                </button>
              ))}
            </section>
          )}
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
                const health = getAgentHealth(p, executors);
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
                      <div className="flex min-w-0 items-center gap-2">
                        <FadeText className="text-sm font-medium text-foreground">{p.label}</FadeText>
                        {isExternal && !health.healthy && (
                          <span
                            className="size-1.5 shrink-0 rounded-full bg-amber-500"
                            title={health.reason}
                            aria-label={`Unhealthy: ${health.reason}`}
                          />
                        )}
                        <span className="shrink-0 font-mono text-xs text-muted-foreground/75">@{p.slug}</span>
                        {p.description && (
                          <FadeText className="hidden min-w-0 text-xs text-muted-foreground md:block">
                            {p.description}
                          </FadeText>
                        )}
                      </div>
                      {(() => {
                        const metaItems: React.ReactNode[] = [];
                        if (isSingleton) {
                          metaItems.push(
                            <span key="persistence" className="inline-flex items-center gap-1.5">
                              <span className="size-1.5 rounded-full bg-emerald-500" />
                              Persistent
                            </span>,
                          );
                        }
                        if (isExternal && p.external_harness) {
                          metaItems.push(
                            <span key="harness" className="inline-flex items-center gap-1">
                              <HarnessIcon harness={p.external_harness} className="size-3.5 shrink-0" />
                              <span>{formatHarnessName(p.external_harness)}</span>
                            </span>,
                          );
                        }
                        if (p.model_route) {
                          metaItems.push(<span key="model">{p.model_route}</span>);
                        }
                        if (p.machine_pool) {
                          metaItems.push(<span key="machine">{p.machine_pool}</span>);
                        }
                        if (metaItems.length === 0) return null;
                        return (
                          <div className="flex flex-wrap items-center gap-x-2 text-xs text-muted-foreground/80">
                            {metaItems.map((item, idx) => (
                              <span key={idx} className="inline-flex items-center gap-x-2">
                                {idx > 0 && <span aria-hidden="true">·</span>}
                                {item}
                              </span>
                            ))}
                          </div>
                        );
                      })()}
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
                          className="h-7 gap-1 px-2 text-xs text-muted-foreground opacity-0 transition-opacity hover:text-foreground group-hover:opacity-100 focus-visible:opacity-100 pointer-coarse:opacity-100"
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

          {/* Swarms section */}
          <div className="border-t border-border/50">
            <div className="flex items-center justify-between gap-2 px-4 py-2.5">
              <div className="flex items-center gap-1.5">
                <h2 className="text-xs font-semibold text-muted-foreground">Swarm templates</h2>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label="New swarm template"
                  title="New swarm template"
                  onClick={() => handleSelectSwarm("new")}
                  className="size-6 text-muted-foreground hover:text-foreground"
                >
                  <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                </Button>
              </div>
              {swarms.length > 0 && (
                <span className="text-xs text-muted-foreground/70 tabular-nums">{swarms.length}</span>
              )}
            </div>

            {swarms.length === 0 ? (
              swarmsLoaded && (
                <div className="flex flex-col items-start gap-1.5 px-4 pb-6 pt-1">
                  <p className="text-xs text-muted-foreground">
                    Choose agents to work together on a shared or personal task.
                  </p>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => handleSelectSwarm("new")}
                    className="-ml-2 h-7 gap-1.5 px-2 text-xs text-muted-foreground hover:text-foreground"
                  >
                    <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                    New swarm template
                  </Button>
                </div>
              )
            ) : (
              <div className="divide-y divide-border/40">
                {swarms.map((s) => {
                  const participantCount = s.participant_profile_ids?.length ?? s.participants?.length ?? 0;
                  return (
                    <div
                      key={s.id}
                      role="button"
                      tabIndex={0}
                      onClick={() => handleSelectSwarm(s.id)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter" || e.key === " ") {
                          e.preventDefault();
                          handleSelectSwarm(s.id);
                        }
                      }}
                      className="group flex cursor-pointer items-center gap-3 px-4 py-3 transition-colors hover:bg-accent/25"
                    >
                      <Icon
                        icon={UserGroupIcon}
                        className="size-4 shrink-0 text-violet-500 dark:text-violet-400"
                        aria-hidden="true"
                      />
                      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                        <div className="flex min-w-0 items-center gap-2">
                          <FadeText className="text-sm font-medium text-foreground">{s.label}</FadeText>
                          <span className="shrink-0 font-mono text-xs text-muted-foreground/75">@{s.slug}</span>
                          {s.description && (
                            <FadeText className="hidden min-w-0 text-xs text-muted-foreground md:block">
                              {s.description}
                            </FadeText>
                          )}
                        </div>
                        <div className="flex flex-wrap items-center gap-x-2 text-xs text-muted-foreground/80">
                          <span className="tabular-nums">
                            {s.personal ? "Personal" : s.team_name || "Select team"} · {participantCount}{" "}
                            {participantCount === 1 ? "participant" : "participants"}
                          </span>
                        </div>
                      </div>
                      <Icon
                        icon={ArrowRight01Icon}
                        className="size-3.5 shrink-0 text-muted-foreground/40 transition-colors group-hover:text-foreground"
                        aria-hidden="true"
                      />
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        </div>
      </div>
    );
  }

  // =========================================================================
  // Detail / Create View (`/agents/<id>` or `/agents/new`)
  // =========================================================================
  if (!isCreating && loaded && !selectedProfile) {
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
              onClick={() => onSelectAgent(null)}
              className="shrink-0 text-muted-foreground transition-colors hover:text-foreground"
            >
              Agents
            </button>
          </div>
        </header>
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center p-8 text-center">
          <p className="text-sm text-muted-foreground">Agent not found.</p>
          <Button variant="ghost" size="sm" onClick={() => onSelectAgent(null)} className="mt-2 text-xs">
            Back to Agents
          </Button>
        </div>
      </div>
    );
  }

  const isPersistent = draft.session_mode === "singleton";
  const showPersistentThread = isPersistent && Boolean(selectedProfile?.singleton_chat_id);
  const linkedSpaces = spaces.filter((s) => draft.default_space_ids.includes(s.id));
  const selectedCadenceLabel =
    DREAM_CADENCES.find((c) => c.hours === draft.dream_interval_hours)?.label ?? `Every ${draft.dream_interval_hours}h`;

  const selectedMachineLabel = draft.machine_pool.trim()
    ? selectedExecutor?.label || selectedExecutor?.device_name || draft.machine_pool
    : "Any compatible machine";
  const selectedHarnessLabel = draft.external_harness.trim()
    ? formatHarnessName(draft.external_harness)
    : "Select a harness…";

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
          <MobileShellHeaderLeading />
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
                      onSelect={() => setDeleteDialogOpen(true)}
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
          {!isCreating && isExternalRuntime && !draftHealth.healthy && (
            <>
              <span
                className="inline-flex items-center xl:hidden"
                role="status"
                title={`Unhealthy · ${draftHealth.reason}`}
                aria-label={`Unhealthy · ${draftHealth.reason}`}
              >
                <span className="size-1.5 shrink-0 rounded-full bg-amber-500" aria-hidden="true" />
              </span>
              <span
                className="hidden max-w-56 items-center gap-1.5 text-xs text-muted-foreground xl:inline-flex"
                title={draftHealth.reason}
              >
                <span className="size-1.5 shrink-0 rounded-full bg-amber-500" aria-hidden="true" />
                <span className="shrink-0">Unhealthy ·</span>
                <FadeText className="min-w-0">{draftHealth.reason}</FadeText>
              </span>
            </>
          )}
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
                disabled={!draft.label.trim()}
                onClick={() => void persistDraft(draft)}
                className="h-7 px-3 text-xs"
              >
                Save changes
              </Button>
            </>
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

      {/* Two-column document + drag-resizable properties inspector (stacks cleanly on < lg) */}
      <div
        data-scrollable
        className="flex min-h-0 flex-1 flex-col overflow-y-auto overscroll-none lg:flex-row lg:overflow-hidden"
      >
        {/* Left: borderless document canvas */}
        <div data-scrollable className="px-6 py-7 lg:min-h-0 lg:flex-1 lg:overflow-y-auto lg:overscroll-none lg:px-10">
          <div className="mx-auto max-w-3xl space-y-6">
            {/* Inline borderless title + @handle + summary */}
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
                    ...(!slugTouched ? { slug: slugify(val) } : {}),
                  }));
                }}
                placeholder="Agent name"
                aria-label="Agent name"
                className="w-full resize-none overflow-hidden border-0 bg-transparent text-lg font-semibold leading-snug text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
              />
              <div className="flex items-center gap-1 font-mono text-xs text-muted-foreground">
                <span>@</span>
                <input
                  type="text"
                  value={draft.slug}
                  disabled={!isAdmin}
                  onChange={(e) => {
                    setSlugTouched(true);
                    setDraft((prev) => ({ ...prev, slug: sanitizeHandleInput(e.target.value) }));
                  }}
                  placeholder="agent-handle"
                  aria-label="Agent handle"
                  className="min-w-0 flex-1 border-0 bg-transparent font-mono text-xs text-muted-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
                />
              </div>
              <textarea
                ref={descriptionRef}
                rows={1}
                value={draft.description}
                disabled={!isAdmin}
                onChange={(e) => {
                  setDraft((prev) => ({ ...prev, description: e.target.value }));
                }}
                placeholder="Add a short role summary…"
                aria-label="Role summary"
                className="w-full resize-none overflow-hidden border-0 bg-transparent pt-1 text-sm leading-snug text-muted-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
              />
            </div>

            <div className="h-px bg-border/40" />

            <AgentResponsibility
              profile={selectedProfile}
              sponsor={draft.sponsor_id}
              isAdmin={isAdmin}
              defaultProfileId={
                (profiles.find((p) => p.is_default_routine) ?? profiles.find((p) => p.is_default_thread))?.id
              }
              onSponsor={(id) => setDraft((prev) => ({ ...prev, sponsor_id: id }))}
            />
            {/* Borderless Instructions editor */}
            {isAdmin && (
              <section className="space-y-2">
                <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
                  <span className="text-sm font-medium">Standing instructions</span>
                  <span className="text-sm text-muted-foreground">Applies to future runs</span>
                </div>
                <CompactMarkdownEditor
                  docKey={`agent:${isCreating ? "new" : (selectedProfile?.id ?? "unknown")}`}
                  value={draft.system_prompt}
                  editable={isAdmin}
                  onChange={(md) => {
                    setDraft((prev) => ({ ...prev, system_prompt: md }));
                  }}
                  onSaveImmediate={(md) => {
                    if (!isAdmin) return;
                    const nextDraft = { ...draft, system_prompt: md };
                    setDraft(nextDraft);
                    if (isCreating || JSON.stringify(nextDraft) !== JSON.stringify(savedDraft)) {
                      void persistDraft(nextDraft);
                    }
                  }}
                  placeholder="Write this agent's responsibilities, delegation boundaries, and workflow instructions… (type '/' for formatting)"
                  ariaLabel="Agent instructions"
                  minHeightClassName="min-h-[10rem]"
                />
              </section>
            )}
          </div>

          {/* Built-in per-agent Memory & Dreaming workspace — full canvas width for split file tree + editor */}
          {!isCreating && selectedProfile && (
            <div className="mx-auto mt-8 max-w-5xl space-y-6">
              <div className="h-px bg-border/40" />
              <AgentMemoryWorkspace
                key={selectedProfile.id}
                files={memoryFiles}
                dreamRuns={dreamRuns}
                lastDreamAt={lastDreamAt}
                loading={loadingMemory}
                dreaming={dreaming}
                isAdmin={isAdmin}
                selectedPath={memoryFile}
                viewMode={memoryMode}
                onSelectPath={onSelectMemoryFile}
                onChangeViewMode={onChangeMemoryMode}
                onSaveFile={handleSaveMemoryFile}
                onDeleteFile={handleDeleteMemoryFile}
                onDreamNow={handleDreamNow}
              />
            </div>
          )}
        </div>

        {/* Right: Drag-resizable Properties inspector rail */}
        <aside
          data-scrollable
          style={{ width: undefined }}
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
            className="space-y-5 lg:w-[var(--inspector-w)]"
            style={{ "--inspector-w": `${inspectorWidth - 40}px` } as React.CSSProperties}
          >
            {/* Persistence & Runtime */}
            <div className="space-y-0.5">
              <PropertyRow
                label="Persistence"
                title="Whether this agent keeps one infinite thread or starts fresh per task"
              >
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
                      <FadeText className="flex-1">{isPersistent ? "Persistent" : "Per-task"}</FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-60">
                    <DropdownMenuItem
                      onSelect={() => patchProperty((prev) => ({ ...prev, session_mode: "singleton" }))}
                    >
                      <span className="size-1.5 rounded-full bg-emerald-500" />
                      <div className="flex-1">
                        <div className="text-xs font-medium">Persistent (Unified brain)</div>
                        <div className="text-2xs text-muted-foreground">One persistent thread across channels</div>
                      </div>
                      {isPersistent && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    <DropdownMenuItem onSelect={() => patchProperty((prev) => ({ ...prev, session_mode: "per_task" }))}>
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
                <PropertyRow label="Persistent thread">
                  <button
                    type="button"
                    onClick={() => onOpenChat(selectedProfile!.singleton_chat_id!)}
                    className="inline-flex items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-blue-500 whitespace-nowrap transition-colors hover:bg-accent/50 dark:text-blue-400"
                  >
                    <Icon icon={Message01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
                    Open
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
                      <FadeText className="flex-1">{isExternalRuntime ? "External harness" : "Guild"}</FadeText>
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
                        <div className="text-2xs text-muted-foreground">
                          Guild hosted runtime with persistent thread
                        </div>
                      </div>
                      {!isExternalRuntime && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      onSelect={() =>
                        patchProperty((prev) => ({
                          ...prev,
                          runtime_kind: "external_harness",
                          external_harness: "",
                          machine_pool: "",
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
                  <PropertyRow label="Harness">
                    <div className="flex items-center gap-1">
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <button
                            type="button"
                            disabled={!isAdmin}
                            className="flex min-w-0 flex-1 items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-50"
                          >
                            <HarnessIcon harness={draft.external_harness || "guild"} className="size-3.5 shrink-0" />
                            {draft.external_harness && !draftHealth.healthy && (
                              <span className="size-1.5 shrink-0 rounded-full bg-amber-500" aria-hidden="true" />
                            )}
                            <FadeText className="flex-1">{selectedHarnessLabel}</FadeText>
                          </button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="start" className="w-64">
                          <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                            Detected across Team Machines
                          </DropdownMenuLabel>
                          {aggregatedHarnesses.length === 0 ? (
                            <DropdownMenuItem disabled>No installed harnesses detected yet</DropdownMenuItem>
                          ) : (
                            aggregatedHarnesses.map((h) => {
                              const hasHealthy = h.compatibleMachineCount > 0;
                              const isSelected =
                                draft.external_harness.trim().toLowerCase() === h.harness.toLowerCase();
                              return (
                                <DropdownMenuItem
                                  key={h.harness}
                                  onSelect={() =>
                                    patchProperty((prev) => {
                                      const nextMachinePool =
                                        prev.machine_pool.trim() &&
                                        (() => {
                                          const ex = findExecutorByPool(executors, prev.machine_pool);
                                          return ex ? getExecutorHarnessSupport(ex, h.harness).compatible : false;
                                        })()
                                          ? prev.machine_pool
                                          : "";
                                      const nextModels = new Set<string>();
                                      if (!nextMachinePool) {
                                        for (const ex of executors) {
                                          const c = getExecutorHarnessSupport(ex, h.harness);
                                          if (c.compatible && c.harnessInfo?.models) {
                                            for (const m of c.harnessInfo.models) nextModels.add(m);
                                          }
                                        }
                                      } else {
                                        const ex = findExecutorByPool(executors, nextMachinePool);
                                        const c = ex ? getExecutorHarnessSupport(ex, h.harness) : null;
                                        if (c?.compatible && c.harnessInfo?.models) {
                                          for (const m of c.harnessInfo.models) nextModels.add(m);
                                        }
                                      }
                                      return {
                                        ...prev,
                                        external_harness: h.harness,
                                        machine_pool: nextMachinePool,
                                        model_route: nextModels.has(prev.model_route) ? prev.model_route : "",
                                      };
                                    })
                                  }
                                >
                                  <HarnessIcon harness={h.harness} className="size-3.5 shrink-0" />
                                  {!hasHealthy && (
                                    <span className="size-1.5 shrink-0 rounded-full bg-amber-500" aria-hidden="true" />
                                  )}
                                  <div className="min-w-0 flex-1">
                                    <div className="text-xs font-medium">{h.displayName}</div>
                                    <div className="text-2xs text-muted-foreground">
                                      {hasHealthy
                                        ? `${h.compatibleMachineCount} compatible ${
                                            h.compatibleMachineCount === 1 ? "machine" : "machines"
                                          }`
                                        : "No healthy machine"}
                                    </div>
                                  </div>
                                  {isSelected && <Icon icon={Tick02Icon} className="size-3.5 shrink-0" />}
                                </DropdownMenuItem>
                              );
                            })
                          )}
                        </DropdownMenuContent>
                      </DropdownMenu>
                      {isAdmin && (
                        <button
                          type="button"
                          disabled={refreshingExecutors}
                          title="Refresh machines and detected harnesses"
                          aria-label="Refresh machines and detected harnesses"
                          onClick={() => void refreshExecutors()}
                          className="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent/50 hover:text-foreground disabled:opacity-50"
                        >
                          {refreshingExecutors ? (
                            <Spinner className="size-3" />
                          ) : (
                            <Icon icon={RefreshIcon} className="size-3.5" aria-hidden="true" />
                          )}
                        </button>
                      )}
                    </div>
                  </PropertyRow>

                  <PropertyRow label="Machine">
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
                                getExecutorHarnessSupport(selectedExecutor, draft.external_harness).compatible
                                  ? "bg-emerald-500"
                                  : "bg-amber-500"
                              }`}
                            />
                          )}
                          <FadeText className="flex-1">{selectedMachineLabel}</FadeText>
                        </button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="start" className="w-64">
                        <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                          Machine placement
                        </DropdownMenuLabel>
                        <DropdownMenuItem
                          onSelect={() =>
                            patchProperty((prev) => ({
                              ...prev,
                              machine_pool: "",
                            }))
                          }
                        >
                          <div className="min-w-0 flex-1">
                            <div className="text-xs font-medium">Any compatible machine</div>
                            <div className="text-2xs text-muted-foreground">
                              Auto-route to any online machine with this harness
                            </div>
                          </div>
                          {draft.machine_pool.trim() === "" && <Icon icon={Tick02Icon} className="size-3.5 shrink-0" />}
                        </DropdownMenuItem>
                        <DropdownMenuSeparator />
                        {executors.length === 0 ? (
                          <DropdownMenuItem disabled>No Team Machines enrolled</DropdownMenuItem>
                        ) : (
                          executors.map((ex) => {
                            const exKey = ex.pool || ex.machine_id;
                            const exName = ex.label || ex.device_name || ex.machine_id;
                            const compat = getExecutorHarnessSupport(ex, draft.external_harness);
                            const isSelected =
                              draft.machine_pool.trim() !== "" && selectedExecutor?.machine_id === ex.machine_id;
                            const installedCount = (ex.harnesses ?? []).filter(
                              (h) => h.installed === true || (h.installed === undefined && h.status !== "unavailable"),
                            ).length;
                            return (
                              <DropdownMenuItem
                                key={ex.machine_id}
                                disabled={!compat.compatible}
                                onSelect={() => {
                                  if (!compat.compatible) return;
                                  patchProperty((prev) => ({
                                    ...prev,
                                    machine_pool: exKey,
                                    model_route: compat.harnessInfo?.models?.includes(prev.model_route)
                                      ? prev.model_route
                                      : "",
                                  }));
                                }}
                              >
                                <span
                                  className={`size-1.5 shrink-0 rounded-full ${
                                    compat.compatible ? "bg-emerald-500" : "bg-muted-foreground/40"
                                  }`}
                                />
                                <div className="min-w-0 flex-1">
                                  <FadeText className="text-xs font-medium">{exName}</FadeText>
                                  <div className="text-2xs text-muted-foreground">
                                    {!compat.compatible
                                      ? compat.reason
                                      : draft.external_harness.trim()
                                        ? `${formatHarnessName(draft.external_harness)} ready`
                                        : installedCount > 0
                                          ? `${installedCount} ${installedCount === 1 ? "harness" : "harnesses"} detected`
                                          : "Online"}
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
                  {!draftHealth.healthy && (
                    <PropertyRow label="Status">
                      <div
                        className="flex items-center gap-1.5 px-1.5 py-1 text-xs text-muted-foreground"
                        title={draftHealth.reason}
                      >
                        <span className="size-1.5 shrink-0 rounded-full bg-amber-500" aria-hidden="true" />
                        <FadeText className="flex-1">Unhealthy · {draftHealth.reason}</FadeText>
                      </div>
                    </PropertyRow>
                  )}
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
                      disabled={
                        !isAdmin ||
                        (isExternalRuntime && (!draft.external_harness || Boolean(externalModelUnavailableReason)))
                      }
                      className={`flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs transition-colors hover:bg-accent/50 disabled:opacity-50 ${
                        externalModelUnavailableReason ? "text-muted-foreground" : "text-foreground"
                      }`}
                    >
                      <FadeText className="flex-1">
                        {isExternalRuntime && !draft.external_harness
                          ? "Select a harness first"
                          : externalModelUnavailableReason
                            ? `Unavailable (${externalModelUnavailableReason})`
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
                      <Icon
                        icon={Layers01Icon}
                        className="size-3.5 shrink-0 text-muted-foreground"
                        aria-hidden="true"
                      />
                      <FadeText className="flex-1">
                        {linkedSpaces.length === 0 ? "None" : linkedSpaces.map((s) => s.name).join(", ")}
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
                        <Icon
                          icon={PlugSocketIcon}
                          className="size-3.5 shrink-0 text-muted-foreground"
                          aria-hidden="true"
                        />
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
                    <PropertyRow
                      label="Allow tools"
                      title="Comma-separated tool patterns (e.g. gitlab:*, channel_task_*)"
                    >
                      <input
                        type="text"
                        value={draft.tool_allowlist_csv}
                        disabled={!isAdmin}
                        onChange={(e) => {
                          setDraft((prev) => ({ ...prev, tool_allowlist_csv: e.target.value }));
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
                          setDraft((prev) => ({ ...prev, tool_denylist_csv: e.target.value }));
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
                        <span className="text-2xs text-muted-foreground">{m.connected ? "online" : "offline"}</span>
                      </div>
                    ))}
                  </div>
                </div>
              </>
            )}
          </div>
        </aside>
      </div>

      {/* Delete agent confirmation */}
      <AlertDialog
        open={deleteDialogOpen}
        onOpenChange={(open) => {
          if (!deleting) setDeleteDialogOpen(open);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete agent?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently deletes "{selectedProfile?.label}" and its configuration.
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
