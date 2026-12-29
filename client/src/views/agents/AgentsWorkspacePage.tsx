// Top-level Agents workspace surface (`/agents`, `/agents/new`, `/agents/<id>`).
// Gives teams a dedicated Multica/Mastra-style place to inspect and configure
// persistent agents, delegation graphs (`can_invoke`), session modes
// (`singleton` vs `per_task`), runtimes (`guild` vs `external_harness`),
// linked Spaces, and live Team Machines.

import { useEffect, useMemo, useState } from "react";
import {
  Add01Icon,
  ArrowLeft02Icon,
  ArrowRight01Icon,
  CpuIcon,
  Delete02Icon,
  GitBranchIcon,
  LaptopPhoneSyncIcon,
  Layers01Icon,
  Message01Icon,
  Robot01Icon,
  Settings01Icon,
  Tick02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { Spinner } from "@guild/ui/components/spinner";
import { Textarea } from "@guild/ui/components/textarea";
import { toast } from "sonner";
import { useMachines } from "../../lib/machines-store";
import { useAdminLLMConfig } from "../org/integrations/llm-config-store";
import { useAdminProfiles } from "../org/runtime/profiles-store";
import {
  createProfile,
  deleteProfile,
  updateProfile,
  type ProfileRow,
  type UpsertProfileInput,
} from "../org/runtime/runtime-api";
import { useSpaces } from "../spaces/spaces-store";
import { useWorkProfiles } from "../thread/work-profiles-store";

const CUSTOM_MODEL_ROUTE = "__custom__";
const EXTERNAL_HARNESSES = [
  { id: "claude", label: "Claude Code" },
  { id: "codex", label: "Codex CLI" },
  { id: "agy", label: "Antigravity (agy)" },
  { id: "pi", label: "Pi Agent" },
] as const;

type DetailTab = "config" | "memory" | "runtime";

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
  curator_space_id: string;
  default_space_ids: string[];
  include_machine_tools: boolean;
  include_space_tools: boolean;
  include_guild_history_tools: boolean;
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  subagents_enabled: boolean;
  subagents_max_depth: string;
  subagents_max_concurrent: string;
  subagents_timeout_seconds: string;
  allowed_teams_csv: string;
}

function slugify(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^[^a-z0-9]+|-+$/g, "")
    .slice(0, 64);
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
    curator_space_id: "",
    default_space_ids: [],
    include_machine_tools: true,
    include_space_tools: true,
    include_guild_history_tools: true,
    available_in_work: true,
    is_default_thread: false,
    is_default_routine: false,
    subagents_enabled: true,
    subagents_max_depth: "2",
    subagents_max_concurrent: "4",
    subagents_timeout_seconds: "300",
    allowed_teams_csv: "",
  };
}

function draftFromProfile(p: ProfileRow): AgentDraft {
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
    curator_space_id: p.curator_space_id ?? "",
    default_space_ids: Array.isArray(p.default_space_ids) ? p.default_space_ids : [],
    include_machine_tools: p.mcp_policy?.include_machine_tools ?? false,
    include_space_tools: p.mcp_policy?.include_space_tools ?? true,
    include_guild_history_tools: p.mcp_policy?.include_guild_history_tools ?? true,
    available_in_work: Boolean(p.available_in_work),
    is_default_thread: Boolean(p.is_default_thread),
    is_default_routine: Boolean(p.is_default_routine),
    subagents_enabled: Boolean(p.subagent_policy?.enabled),
    subagents_max_depth: String(p.subagent_policy?.max_depth ?? 2),
    subagents_max_concurrent: String(p.subagent_policy?.max_concurrent ?? 4),
    subagents_timeout_seconds: String(p.subagent_policy?.default_timeout_seconds ?? 300),
    allowed_teams_csv: (p.allowed_teams ?? []).join(", "),
  };
}

function parseCsv(input: string): string[] {
  return input
    .split(/[\n,]/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function clampInt(value: string, fallback: number, min: number, max: number): number {
  const parsed = Number.parseInt(value, 10);
  if (Number.isNaN(parsed)) return fallback;
  return Math.max(min, Math.min(max, parsed));
}

function ToggleRow({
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
    <label
      className={`flex items-start justify-between gap-4 py-2 ${disabled ? "opacity-60" : "cursor-pointer"}`}
    >
      <div className="min-w-0">
        <div className="text-sm font-medium text-foreground">{label}</div>
        {hint && <div className="text-xs text-muted-foreground">{hint}</div>}
      </div>
      <button
        type="button"
        role="switch"
        aria-checked={checked}
        disabled={disabled}
        onClick={() => onChange(!checked)}
        className={`relative mt-0.5 inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
          checked ? "bg-foreground" : "bg-muted-foreground/30"
        }`}
      >
        <span
          className={`inline-block size-3.5 rounded-full bg-background transition-transform ${
            checked ? "translate-x-4.5" : "translate-x-0.5"
          }`}
        />
      </button>
    </label>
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
      curator_space_id: (p as unknown as ProfileRow).curator_space_id ?? null,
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

  const [tab, setTab] = useState<DetailTab>("config");
  const [draft, setDraft] = useState<AgentDraft>(emptyDraft);
  const [slugTouched, setSlugTouched] = useState(false);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);

  useEffect(() => {
    setTab("config");
    if (isCreating) {
      setDraft(emptyDraft());
      setSlugTouched(false);
    } else if (selectedProfile) {
      setDraft(draftFromProfile(selectedProfile));
      setSlugTouched(true);
    }
  }, [isCreating, selectedProfile?.id, selectedProfile?.revision]);

  const modelChoices = useMemo(() => {
    const seen = new Set<string>();
    const list: { value: string; label: string }[] = [];
    for (const m of llmConfig.routes ?? []) {
      const value = m.alias?.trim() || m.model?.trim();
      if (!value || seen.has(value)) continue;
      seen.add(value);
      list.push({ value, label: m.alias ? `${m.alias} (${m.model})` : m.model });
    }
    return list;
  }, [llmConfig.routes]);

  const modelSelectValue = useMemo(() => {
    if (!draft.model_route) return "";
    if (modelChoices.some((c) => c.value === draft.model_route)) return draft.model_route;
    return CUSTOM_MODEL_ROUTE;
  }, [draft.model_route, modelChoices]);

  const otherProfiles = useMemo(
    () => profiles.filter((p) => p.id !== selectedProfile?.id),
    [profiles, selectedProfile?.id],
  );

  const handleSave = async () => {
    if (!isAdmin || saving) return;
    const label = draft.label.trim();
    const slug = (draft.slug.trim() || slugify(label)).trim();
    if (!label) {
      toast.error("Agent name is required.");
      return;
    }
    if (!slug) {
      toast.error("Agent slug is required.");
      return;
    }
    setSaving(true);
    try {
      const payload: UpsertProfileInput = {
        slug,
        label,
        description: draft.description.trim(),
        harness_id: selectedProfile?.harness_id || undefined,
        model_route: draft.model_route.trim(),
        system_prompt: draft.system_prompt,
        mcp_policy: {
          ...(selectedProfile?.mcp_policy ?? {}),
          include_machine_tools: draft.include_machine_tools,
          include_space_tools: draft.include_space_tools,
          include_guild_history_tools: draft.include_guild_history_tools,
        },
        egress_profile: selectedProfile?.egress_profile,
        subagent_policy: {
          ...(selectedProfile?.subagent_policy ?? {}),
          enabled: draft.subagents_enabled,
          max_depth: clampInt(draft.subagents_max_depth, 2, 1, 6),
          max_concurrent: clampInt(draft.subagents_max_concurrent, 4, 1, 16),
          default_timeout_seconds: clampInt(draft.subagents_timeout_seconds, 300, 30, 3600),
          allowed_profiles: draft.can_invoke,
        },
        allowed_teams: parseCsv(draft.allowed_teams_csv),
        default_space_ids: draft.default_space_ids,
        runtime_kind: draft.runtime_kind,
        session_mode: draft.session_mode,
        can_invoke: draft.can_invoke,
        external_harness: draft.runtime_kind === "external_harness" ? draft.external_harness : "",
        machine_pool: draft.machine_pool.trim(),
        curator_space_id: draft.curator_space_id || null,
        available_in_work: draft.available_in_work,
        is_default_thread: draft.is_default_thread,
        is_default_routine: draft.is_default_routine,
      };
      if (isCreating) {
        const created = await createProfile(payload);
        toast.success(`Created ${created.label}.`);
        onSelectAgent(created.id);
      } else if (selectedProfile) {
        await updateProfile(selectedProfile.id, payload);
        toast.success(`Saved ${label}.`);
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save agent.");
    } finally {
      setSaving(false);
    }
  };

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

  const toggleCanInvoke = (slug: string) => {
    setDraft((prev) => ({
      ...prev,
      can_invoke: prev.can_invoke.includes(slug)
        ? prev.can_invoke.filter((s) => s !== slug)
        : [...prev.can_invoke, slug],
    }));
  };

  const toggleDefaultSpace = (spaceId: string) => {
    setDraft((prev) => ({
      ...prev,
      default_space_ids: prev.default_space_ids.includes(spaceId)
        ? prev.default_space_ids.filter((id) => id !== spaceId)
        : [...prev.default_space_ids, spaceId],
    }));
  };

  // Directory view (`/agents`)
  if (!profileId) {
    return (
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none bg-background">
        <div className="mx-auto max-w-4xl px-6 py-8">
          <div className="flex items-start justify-between gap-4 border-b border-border/60 pb-5">
            <div>
              <h1 className="text-lg font-semibold tracking-tight text-foreground">Agents</h1>
              <p className="mt-1 text-xs text-muted-foreground">
                Configure persistent leads, task workers, delegation graphs, Spaces memory, and Team Machine runtimes.
              </p>
            </div>
            <div className="flex shrink-0 items-center gap-2">
              {isAdmin && onOpenExecutors && (
                <Button variant="ghost" size="sm" onClick={onOpenExecutors} className="h-8 gap-1.5 text-xs">
                  <Icon icon={LaptopPhoneSyncIcon} className="size-3.5" aria-hidden="true" />
                  Team Machines
                </Button>
              )}
              {isAdmin && (
                <Button size="sm" onClick={() => onSelectAgent("new")} className="h-8 gap-1.5 text-xs">
                  <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                  New agent
                </Button>
              )}
            </div>
          </div>

          {!loaded && profiles.length === 0 ? (
            <div className="mt-6">
              <SkeletonRows rows={4} />
            </div>
          ) : profiles.length === 0 ? (
            <div className="flex flex-col items-center justify-center py-16 text-center">
              <Icon icon={Robot01Icon} className="size-8 text-muted-foreground/50" aria-hidden="true" />
              <h2 className="mt-3 text-sm font-medium text-foreground">No agents configured</h2>
              <p className="mt-1 max-w-xs text-xs text-muted-foreground">
                Create your first agent profile to assign work on channel boards and run jobs on Team Machines.
              </p>
              {isAdmin && (
                <Button size="sm" onClick={() => onSelectAgent("new")} className="mt-4 h-8 gap-1.5 text-xs">
                  <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
                  Create agent
                </Button>
              )}
            </div>
          ) : (
            <div className="mt-2 divide-y divide-border/50">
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
                    className="group flex cursor-pointer items-start justify-between gap-4 py-4 transition-colors hover:bg-accent/25 -mx-3 px-3 rounded-lg"
                  >
                    <div className="flex min-w-0 items-start gap-3">
                      <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-lg bg-blue-500/12 text-blue-600 dark:bg-blue-400/15 dark:text-blue-300">
                        <Icon icon={Robot01Icon} className="size-4" aria-hidden="true" />
                      </span>
                      <div className="min-w-0">
                        <div className="flex flex-wrap items-baseline gap-2">
                          <FadeText className="text-sm font-medium text-foreground">{p.label}</FadeText>
                          <span className="font-mono text-xs text-muted-foreground">@{p.slug}</span>
                        </div>
                        {p.description && (
                          <p className="mt-0.5 line-clamp-1 text-xs text-muted-foreground">{p.description}</p>
                        )}
                        <div className="mt-1.5 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                          <span className="inline-flex items-center gap-1.5">
                            <span
                              className={`size-1.5 rounded-full ${
                                isSingleton ? "bg-emerald-500" : "bg-muted-foreground/50"
                              }`}
                            />
                            {isSingleton ? "Unified brain (singleton)" : "Per-task worker"}
                          </span>
                          <span>
                            {isExternal
                              ? `Harness: ${p.external_harness || "external"}`
                              : `Guild runtime${p.model_route ? ` · ${p.model_route}` : ""}`}
                          </span>
                          {p.machine_pool && <span>Machine: {p.machine_pool}</span>}
                          {delegates.length > 0 && (
                            <span className="inline-flex items-center gap-1">
                              <Icon icon={GitBranchIcon} className="size-3" aria-hidden="true" />
                              {delegates.join(", ")}
                            </span>
                          )}
                        </div>
                      </div>
                    </div>
                    <div className="flex shrink-0 items-center gap-2">
                      {p.singleton_chat_id && (
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          onClick={(e) => {
                            e.stopPropagation();
                            onOpenChat(p.singleton_chat_id!);
                          }}
                          className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                        >
                          <Icon icon={Message01Icon} className="size-3.5" aria-hidden="true" />
                          Thread
                        </Button>
                      )}
                      <Icon
                        icon={ArrowRight01Icon}
                        className="size-4 text-muted-foreground/50 transition-transform group-hover:translate-x-0.5 group-hover:text-foreground"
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

  // Detail / Create view (`/agents/<id>` or `/agents/new`)
  if (!isCreating && loaded && !selectedProfile) {
    return (
      <div className="flex min-h-0 flex-1 flex-col items-center justify-center p-8 text-center">
        <p className="text-sm text-muted-foreground">Agent not found.</p>
        <Button variant="ghost" size="sm" onClick={() => onSelectAgent(null)} className="mt-3 text-xs">
          Back to Agents
        </Button>
      </div>
    );
  }

  return (
    <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none bg-background">
      <div className="mx-auto max-w-3xl px-6 py-6">
        {/* Top bar */}
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border/60 pb-4">
          <div className="flex min-w-0 items-center gap-2.5">
            <Button
              type="button"
              variant="ghost"
              size="icon"
              aria-label="Back to Agents"
              onClick={() => onSelectAgent(null)}
              className="size-7 shrink-0 text-muted-foreground hover:text-foreground"
            >
              <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
            </Button>
            <span className="flex size-7 shrink-0 items-center justify-center rounded-lg bg-blue-500/12 text-blue-600 dark:bg-blue-400/15 dark:text-blue-300">
              <Icon icon={Robot01Icon} className="size-4" aria-hidden="true" />
            </span>
            <div className="min-w-0">
              <FadeText className="text-sm font-semibold text-foreground">
                {isCreating ? "New agent" : draft.label || selectedProfile?.label || "Agent"}
              </FadeText>
              {!isCreating && selectedProfile && (
                <div className="font-mono text-xs text-muted-foreground">@{selectedProfile.slug}</div>
              )}
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-2">
            {selectedProfile?.singleton_chat_id && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                onClick={() => onOpenChat(selectedProfile.singleton_chat_id!)}
                className="h-8 gap-1.5 text-xs"
              >
                <Icon icon={Message01Icon} className="size-3.5" aria-hidden="true" />
                Open thread
              </Button>
            )}
            {isAdmin && !isCreating && selectedProfile && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={deleting}
                onClick={() => void handleDelete()}
                className="h-8 gap-1 text-xs text-destructive hover:text-destructive"
              >
                <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
                Delete
              </Button>
            )}
            {isAdmin && (
              <Button
                type="button"
                size="sm"
                disabled={saving}
                onClick={() => void handleSave()}
                className="h-8 gap-1.5 text-xs"
              >
                {saving && <Spinner className="size-3" />}
                {isCreating ? "Create agent" : "Save changes"}
              </Button>
            )}
          </div>
        </div>

        {/* Sub-navigation tabs */}
        <div className="flex items-center gap-5 border-b border-border/50 pt-1">
          {(
            [
              ["config", "Overview & Config", Settings01Icon],
              ["memory", "Memory & Spaces", Layers01Icon],
              ["runtime", "Machines & Runtime", CpuIcon],
            ] as const
          ).map(([id, label, icon]) => (
            <button
              key={id}
              type="button"
              onClick={() => setTab(id)}
              className={`-mb-px flex items-center gap-1.5 border-b-2 py-2.5 text-xs font-medium transition-colors ${
                tab === id
                  ? "border-foreground text-foreground"
                  : "border-transparent text-muted-foreground hover:text-foreground"
              }`}
            >
              <Icon icon={icon} className="size-3.5" aria-hidden="true" />
              {label}
            </button>
          ))}
        </div>

        {tab === "config" && (
          <div className="mt-6 space-y-6">
            {/* Identity */}
            <section className="space-y-4">
              <div className="grid gap-4 sm:grid-cols-2">
                <div className="space-y-1.5">
                  <label className="text-xs font-medium text-foreground">Name</label>
                  <Input
                    value={draft.label}
                    disabled={!isAdmin}
                    onChange={(e) => {
                      const val = e.target.value;
                      setDraft((prev) => ({
                        ...prev,
                        label: val,
                        ...(!slugTouched ? { slug: slugify(val) } : {}),
                      }));
                    }}
                    placeholder="e.g. Research Lead"
                    className="h-9 text-sm"
                  />
                </div>
                <div className="space-y-1.5">
                  <label className="text-xs font-medium text-foreground">Handle (@slug)</label>
                  <Input
                    value={draft.slug}
                    disabled={!isAdmin}
                    onChange={(e) => {
                      setSlugTouched(true);
                      setDraft((prev) => ({ ...prev, slug: slugify(e.target.value) }));
                    }}
                    placeholder="research-lead"
                    className="h-9 font-mono text-sm"
                  />
                </div>
              </div>

              <div className="space-y-1.5">
                <label className="text-xs font-medium text-foreground">Role summary</label>
                <Input
                  value={draft.description}
                  disabled={!isAdmin}
                  onChange={(e) => setDraft((prev) => ({ ...prev, description: e.target.value }))}
                  placeholder="Short description shown in @mention pickers and board columns"
                  className="h-9 text-sm"
                />
              </div>

              <div className="grid gap-4 sm:grid-cols-2">
                <div className="space-y-1.5">
                  <label className="text-xs font-medium text-foreground">Session mode</label>
                  <Select
                    value={draft.session_mode}
                    disabled={!isAdmin}
                    onValueChange={(v) =>
                      setDraft((prev) => ({ ...prev, session_mode: v === "singleton" ? "singleton" : "per_task" }))
                    }
                  >
                    <SelectTrigger className="h-9 text-sm">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="singleton">Unified brain (singleton persistent thread)</SelectItem>
                      <SelectItem value="per_task">Per-task worker (isolated thread per job)</SelectItem>
                    </SelectContent>
                  </Select>
                </div>

                <div className="space-y-1.5">
                  <label className="text-xs font-medium text-foreground">Model</label>
                  {modelChoices.length > 0 ? (
                    <Select
                      value={modelSelectValue || CUSTOM_MODEL_ROUTE}
                      disabled={!isAdmin}
                      onValueChange={(v) => {
                        if (v !== CUSTOM_MODEL_ROUTE) {
                          setDraft((prev) => ({ ...prev, model_route: v }));
                        }
                      }}
                    >
                      <SelectTrigger className="h-9 text-sm">
                        <SelectValue placeholder="Workspace default" />
                      </SelectTrigger>
                      <SelectContent>
                        {modelChoices.map((c) => (
                          <SelectItem key={c.value} value={c.value}>
                            {c.label}
                          </SelectItem>
                        ))}
                        <SelectItem value={CUSTOM_MODEL_ROUTE}>Custom route…</SelectItem>
                      </SelectContent>
                    </Select>
                  ) : (
                    <Input
                      value={draft.model_route}
                      disabled={!isAdmin}
                      onChange={(e) => setDraft((prev) => ({ ...prev, model_route: e.target.value }))}
                      placeholder="Workspace default"
                      className="h-9 text-sm"
                    />
                  )}
                </div>
              </div>

              <div className="space-y-1.5">
                <label className="text-xs font-medium text-foreground">Instructions (System Prompt)</label>
                <Textarea
                  value={draft.system_prompt}
                  disabled={!isAdmin}
                  onChange={(e) => setDraft((prev) => ({ ...prev, system_prompt: e.target.value }))}
                  placeholder="Describe this agent's responsibilities, delegation rules, and coding/research standards…"
                  rows={7}
                  className="font-mono text-xs leading-relaxed"
                />
              </div>
            </section>

            {/* Agent Graph */}
            <section className="border-t border-border/50 pt-5">
              <div className="flex items-center gap-2">
                <Icon icon={GitBranchIcon} className="size-4 text-muted-foreground" aria-hidden="true" />
                <h2 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
                  Delegation graph (can invoke)
                </h2>
              </div>
              <p className="mt-1 text-xs text-muted-foreground">
                Select which specialist agents this profile is allowed to spawn as subagents.
              </p>
              {otherProfiles.length === 0 ? (
                <p className="mt-3 text-xs text-muted-foreground">No other agents yet.</p>
              ) : (
                <div className="mt-3 grid gap-2 sm:grid-cols-2">
                  {otherProfiles.map((p) => {
                    const selected = draft.can_invoke.includes(p.slug);
                    return (
                      <button
                        key={p.id}
                        type="button"
                        disabled={!isAdmin}
                        onClick={() => toggleCanInvoke(p.slug)}
                        className={`flex items-center gap-2.5 rounded-lg border px-3 py-2 text-left transition-colors ${
                          selected
                            ? "border-foreground/30 bg-accent/40 text-foreground"
                            : "border-border/50 bg-transparent text-muted-foreground hover:bg-accent/20"
                        }`}
                      >
                        <Icon icon={Robot01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
                        <div className="min-w-0 flex-1">
                          <FadeText className="text-xs font-medium text-foreground">{p.label}</FadeText>
                          <div className="font-mono text-2xs text-muted-foreground">@{p.slug}</div>
                        </div>
                        {selected && <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />}
                      </button>
                    );
                  })}
                </div>
              )}
            </section>

            {/* Capabilities */}
            <section className="border-t border-border/50 pt-5">
              <h2 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
                Tools & capabilities
              </h2>
              <div className="mt-2 divide-y divide-border/40">
                <ToggleRow
                  label="Team Machine tools"
                  hint="Allow machine_exec and file reads/writes on connected Team Machines."
                  checked={draft.include_machine_tools}
                  disabled={!isAdmin}
                  onChange={(v) => setDraft((prev) => ({ ...prev, include_machine_tools: v }))}
                />
                <ToggleRow
                  label="Spaces knowledge tools"
                  hint="Allow reading and writing durable team docs in linked Spaces."
                  checked={draft.include_space_tools}
                  disabled={!isAdmin}
                  onChange={(v) => setDraft((prev) => ({ ...prev, include_space_tools: v }))}
                />
                <ToggleRow
                  label="Subagent spawning"
                  hint="Allow invoking agents checked in the delegation graph above."
                  checked={draft.subagents_enabled}
                  disabled={!isAdmin}
                  onChange={(v) => setDraft((prev) => ({ ...prev, subagents_enabled: v }))}
                />
                <ToggleRow
                  label="Available in Work & Channels"
                  hint="Show this agent in @mention pickers and board column listeners."
                  checked={draft.available_in_work}
                  disabled={!isAdmin}
                  onChange={(v) => setDraft((prev) => ({ ...prev, available_in_work: v }))}
                />
              </div>
            </section>
          </div>
        )}

        {tab === "memory" && (
          <div className="mt-6 space-y-6">
            <section className="space-y-2">
              <h2 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
                APEC Infinite-Thread Persistence
              </h2>
              <p className="text-xs leading-relaxed text-muted-foreground">
                Persistent Guild threads run Asynchronous Progressive Chunk Compaction (APEC) automatically off the
                critical path — compacting older turns into immutable prefix chunks around 30% context and swapping the
                active head at 70% with zero KV-cache churn. Full immutable history stays searchable on demand.
              </p>
            </section>

            <section className="space-y-3 border-t border-border/50 pt-5">
              <div className="space-y-1.5">
                <label className="text-xs font-medium text-foreground">Curator Space</label>
                <p className="text-xs text-muted-foreground">
                  Background compaction automatically promotes durable findings, metrics, and gotchas into this Space.
                </p>
                <Select
                  value={draft.curator_space_id || "__none__"}
                  disabled={!isAdmin}
                  onValueChange={(v) => setDraft((prev) => ({ ...prev, curator_space_id: v === "__none__" ? "" : v }))}
                >
                  <SelectTrigger className="h-9 text-sm">
                    <SelectValue placeholder="None" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="__none__">None</SelectItem>
                    {spaces.map((s) => (
                      <SelectItem key={s.id} value={s.id}>
                        {s.name}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </section>

            <section className="space-y-3 border-t border-border/50 pt-5">
              <div>
                <h2 className="text-xs font-medium text-foreground">Linked Team Spaces</h2>
                <p className="text-xs text-muted-foreground">
                  Spaces automatically mounted into this agent&apos;s working knowledge.
                </p>
              </div>
              {spaces.length === 0 ? (
                <p className="text-xs text-muted-foreground">No Spaces available.</p>
              ) : (
                <div className="grid gap-2 sm:grid-cols-2">
                  {spaces.map((s) => {
                    const selected = draft.default_space_ids.includes(s.id);
                    return (
                      <button
                        key={s.id}
                        type="button"
                        disabled={!isAdmin}
                        onClick={() => toggleDefaultSpace(s.id)}
                        className={`flex items-center gap-2.5 rounded-lg border px-3 py-2 text-left transition-colors ${
                          selected
                            ? "border-foreground/30 bg-accent/40 text-foreground"
                            : "border-border/50 bg-transparent text-muted-foreground hover:bg-accent/20"
                        }`}
                      >
                        <Icon icon={Layers01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
                        <FadeText className="flex-1 text-xs font-medium text-foreground">{s.name}</FadeText>
                        {selected && <Icon icon={Tick02Icon} className="size-3.5 shrink-0 text-foreground" aria-hidden="true" />}
                      </button>
                    );
                  })}
                </div>
              )}
            </section>
          </div>
        )}

        {tab === "runtime" && (
          <div className="mt-6 space-y-6">
            <section className="grid gap-4 sm:grid-cols-2">
              <div className="space-y-1.5">
                <label className="text-xs font-medium text-foreground">Execution runtime</label>
                <Select
                  value={draft.runtime_kind}
                  disabled={!isAdmin}
                  onValueChange={(v) =>
                    setDraft((prev) => ({
                      ...prev,
                      runtime_kind: v === "external_harness" ? "external_harness" : "guild",
                    }))
                  }
                >
                  <SelectTrigger className="h-9 text-sm">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="guild">Guild native (cloud brain + machine tools)</SelectItem>
                    <SelectItem value="external_harness">External harness (CLI on Team Machine)</SelectItem>
                  </SelectContent>
                </Select>
              </div>

              {draft.runtime_kind === "external_harness" ? (
                <div className="space-y-1.5">
                  <label className="text-xs font-medium text-foreground">External harness</label>
                  <Select
                    value={draft.external_harness}
                    disabled={!isAdmin}
                    onValueChange={(v) => setDraft((prev) => ({ ...prev, external_harness: v }))}
                  >
                    <SelectTrigger className="h-9 text-sm">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {EXTERNAL_HARNESSES.map((h) => (
                        <SelectItem key={h.id} value={h.id}>
                          {h.label}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
              ) : null}

              <div className="space-y-1.5 sm:col-span-2">
                <label className="text-xs font-medium text-foreground">Machine pool / target</label>
                <Input
                  value={draft.machine_pool}
                  disabled={!isAdmin}
                  onChange={(e) => setDraft((prev) => ({ ...prev, machine_pool: e.target.value }))}
                  placeholder="e.g. ventura (leave empty to allow any connected machine)"
                  className="h-9 text-sm"
                />
              </div>
            </section>

            <section className="border-t border-border/50 pt-5">
              <div className="flex items-center justify-between">
                <h2 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
                  Connected machines
                </h2>
                {isAdmin && onOpenExecutors && (
                  <Button variant="ghost" size="sm" onClick={onOpenExecutors} className="h-7 text-xs">
                    Manage executors
                  </Button>
                )}
              </div>
              {machines.length === 0 ? (
                <p className="mt-2 text-xs text-muted-foreground">No connected machines visible.</p>
              ) : (
                <div className="mt-2 divide-y divide-border/40">
                  {machines.map((m) => (
                    <div key={m.machine_id} className="flex items-center justify-between gap-3 py-2.5">
                      <div className="flex min-w-0 items-center gap-2.5">
                        <span
                          className={`size-2 shrink-0 rounded-full ${
                            m.connected ? "bg-emerald-500" : "bg-muted-foreground/40"
                          }`}
                        />
                        <div className="min-w-0">
                          <FadeText className="text-sm font-medium text-foreground">{m.name}</FadeText>
                          {m.roots && m.roots.length > 0 && (
                            <div className="truncate font-mono text-2xs text-muted-foreground">
                              {m.roots.map((r) => r.folder).join(" · ")}
                            </div>
                          )}
                        </div>
                      </div>
                      <span className="shrink-0 text-xs text-muted-foreground">
                        {m.connected ? "Online" : "Offline"}
                      </span>
                    </div>
                  ))}
                </div>
              )}
            </section>
          </div>
        )}
      </div>
    </div>
  );
}
