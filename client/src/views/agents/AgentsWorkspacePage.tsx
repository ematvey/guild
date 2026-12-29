// Top-level Agents workspace surface (`/agents`, `/agents/new`, `/agents/<id>`).
// Built to Guild's modern Work UI standard (`docs/work-ui.md`):
// - Shared 44px TOP_ROW toolbar with breadcrumb + chevron action menu
// - Borderless document-style main canvas (inline title, @slug, role summary,
//   auto-growing instructions editor, and clean delegation rows)
// - Right-hand Linear-style Properties inspector rail with ghost dropdown pickers
//   and immediate auto-save on property changes + blur / Cmd+S for text edits.

import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  Add01Icon,
  ArrowDown01Icon,
  ArrowRight01Icon,
  CpuIcon,
  Delete02Icon,
  GitBranchIcon,
  LaptopPhoneSyncIcon,
  Layers01Icon,
  Message01Icon,
  Robot01Icon,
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
import { useMachines } from "../../lib/machines-store";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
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

const EXTERNAL_HARNESSES = [
  { id: "claude", label: "Claude Code" },
  { id: "codex", label: "Codex CLI" },
  { id: "agy", label: "Antigravity (agy)" },
  { id: "pi", label: "Pi Agent" },
] as const;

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
    subagents_max_depth: 2,
    subagents_max_concurrent: 4,
    subagents_timeout_seconds: 300,
    allowed_teams: [],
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
    subagents_max_depth: p.subagent_policy?.max_depth ?? 2,
    subagents_max_concurrent: p.subagent_policy?.max_concurrent ?? 4,
    subagents_timeout_seconds: p.subagent_policy?.default_timeout_seconds ?? 300,
    allowed_teams: Array.isArray(p.allowed_teams) ? p.allowed_teams : [],
  };
}

function buildPayload(draft: AgentDraft, base: ProfileRow | null): UpsertProfileInput {
  const label = draft.label.trim();
  const slug = (draft.slug.trim() || slugify(label)).trim();
  return {
    slug,
    label,
    description: draft.description.trim(),
    harness_id: base?.harness_id || undefined,
    model_route: draft.model_route.trim(),
    system_prompt: draft.system_prompt,
    mcp_policy: {
      ...(base?.mcp_policy ?? {}),
      include_machine_tools: draft.include_machine_tools,
      include_space_tools: draft.include_space_tools,
      include_guild_history_tools: draft.include_guild_history_tools,
    },
    egress_profile: base?.egress_profile,
    subagent_policy: {
      ...(base?.subagent_policy ?? {}),
      enabled: draft.subagents_enabled,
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
    curator_space_id: draft.curator_space_id || null,
    available_in_work: draft.available_in_work,
    is_default_thread: draft.is_default_thread,
    is_default_routine: draft.is_default_routine,
  };
}

function PropertyRow({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div className="grid grid-cols-[100px_1fr] items-center gap-2 py-1 text-sm">
      <span className="text-xs text-muted-foreground">{label}</span>
      <div className="min-w-0">{children}</div>
    </div>
  );
}

function CapabilitySwitch({
  label,
  checked,
  disabled,
  onChange,
}: {
  label: string;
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
      onClick={() => onChange(!checked)}
      className={`flex w-full items-center justify-between gap-3 rounded-md px-1.5 py-1.5 text-left text-xs transition-colors ${
        disabled ? "cursor-default opacity-60" : "hover:bg-accent/50"
      }`}
    >
      <span className="text-foreground/90">{label}</span>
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

  const [draft, setDraft] = useState<AgentDraft>(emptyDraft);
  const [slugTouched, setSlugTouched] = useState(false);
  const [dirtyText, setDirtyText] = useState(false);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [customModelInput, setCustomModelInput] = useState("");
  const promptRef = useRef<HTMLTextAreaElement | null>(null);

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

  // Auto-size the borderless instructions editor so it reads like a document.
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

  // Immediately persist discrete property changes on existing agents.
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

  // Cmd/Ctrl+S shortcut for saving text edits.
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
                          {isSingleton ? "Unified brain" : "Per-task"}
                        </span>
                        <span aria-hidden="true">·</span>
                        <span>
                          {isExternal
                            ? `Harness ${p.external_harness || "external"}`
                            : p.model_route || "Default model"}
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
                      {p.singleton_chat_id && (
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

  const curatorSpace = spaces.find((s) => s.id === draft.curator_space_id) ?? null;
  const linkedSpaces = spaces.filter((s) => draft.default_space_ids.includes(s.id));
  const selectedModelLabel =
    modelChoices.find((c) => c.value === draft.model_route)?.label ||
    draft.model_route ||
    "Workspace default";
  const selectedHarnessLabel =
    EXTERNAL_HARNESSES.find((h) => h.id === draft.external_harness)?.label ||
    draft.external_harness ||
    "Claude Code";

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
              <DropdownMenuContent align="start" className="w-48">
                {selectedProfile.singleton_chat_id && (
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

      {/* Two-column Linear/Guild workspace layout */}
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
                    ? "No subagents"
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
          </div>
        </div>

        {/* Right: Linear-style Properties inspector rail */}
        <aside
          data-scrollable
          className="shrink-0 overflow-y-auto overscroll-none border-t border-border/50 px-5 py-5 lg:w-76 lg:border-l lg:border-t-0"
        >
          <div className="space-y-5">
            {/* Core properties */}
            <div className="space-y-0.5">
              <PropertyRow label="Session">
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      <span
                        className={`size-1.5 shrink-0 rounded-full ${
                          draft.session_mode === "singleton" ? "bg-emerald-500" : "bg-muted-foreground/50"
                        }`}
                      />
                      <FadeText className="flex-1">
                        {draft.session_mode === "singleton" ? "Unified brain" : "Per-task worker"}
                      </FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-56">
                    <DropdownMenuItem
                      onSelect={() => patchProperty((prev) => ({ ...prev, session_mode: "singleton" }))}
                    >
                      <span className="size-1.5 rounded-full bg-emerald-500" />
                      <div className="flex-1">
                        <div className="text-xs font-medium">Unified brain</div>
                        <div className="text-2xs text-muted-foreground">One infinite persistent thread</div>
                      </div>
                      {draft.session_mode === "singleton" && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      onSelect={() => patchProperty((prev) => ({ ...prev, session_mode: "per_task" }))}
                    >
                      <span className="size-1.5 rounded-full bg-muted-foreground/50" />
                      <div className="flex-1">
                        <div className="text-xs font-medium">Per-task worker</div>
                        <div className="text-2xs text-muted-foreground">Isolated thread per task</div>
                      </div>
                      {draft.session_mode === "per_task" && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>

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
                        {draft.runtime_kind === "external_harness" ? "External harness" : "Guild cloud"}
                      </FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-56">
                    <DropdownMenuItem
                      onSelect={() => patchProperty((prev) => ({ ...prev, runtime_kind: "guild" }))}
                    >
                      <div className="flex-1">
                        <div className="text-xs font-medium">Guild cloud</div>
                        <div className="text-2xs text-muted-foreground">APEC persistence + machine tools</div>
                      </div>
                      {draft.runtime_kind === "guild" && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      onSelect={() => patchProperty((prev) => ({ ...prev, runtime_kind: "external_harness" }))}
                    >
                      <div className="flex-1">
                        <div className="text-xs font-medium">External harness</div>
                        <div className="text-2xs text-muted-foreground">CLI agent on Team Machine</div>
                      </div>
                      {draft.runtime_kind === "external_harness" && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>

              {draft.runtime_kind === "external_harness" && (
                <PropertyRow label="Harness">
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <button
                        type="button"
                        disabled={!isAdmin}
                        className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                      >
                        <FadeText className="flex-1">{selectedHarnessLabel}</FadeText>
                      </button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent align="start" className="w-48">
                      {EXTERNAL_HARNESSES.map((h) => (
                        <DropdownMenuItem
                          key={h.id}
                          onSelect={() => patchProperty((prev) => ({ ...prev, external_harness: h.id }))}
                        >
                          <span className="flex-1 text-xs">{h.label}</span>
                          {draft.external_harness === h.id && <Icon icon={Tick02Icon} className="size-3.5" />}
                        </DropdownMenuItem>
                      ))}
                    </DropdownMenuContent>
                  </DropdownMenu>
                </PropertyRow>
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
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      <FadeText className="flex-1">{selectedModelLabel}</FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-60">
                    <DropdownMenuItem onSelect={() => patchProperty((prev) => ({ ...prev, model_route: "" }))}>
                      <span className="flex-1 text-xs">Workspace default</span>
                      {!draft.model_route && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    {modelChoices.map((c) => (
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
                        placeholder="Custom route…"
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

              <PropertyRow label="Machine">
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      <FadeText className="flex-1">
                        {draft.machine_pool || "Any connected machine"}
                      </FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-52">
                    <DropdownMenuItem onSelect={() => patchProperty((prev) => ({ ...prev, machine_pool: "" }))}>
                      <span className="flex-1 text-xs">Any connected machine</span>
                      {!draft.machine_pool && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    {machines.map((m) => (
                      <DropdownMenuItem
                        key={m.machine_id}
                        onSelect={() => patchProperty((prev) => ({ ...prev, machine_pool: m.name }))}
                      >
                        <span
                          className={`size-1.5 shrink-0 rounded-full ${
                            m.connected ? "bg-emerald-500" : "bg-muted-foreground/40"
                          }`}
                        />
                        <FadeText className="flex-1 text-xs">{m.name}</FadeText>
                        {draft.machine_pool === m.name && <Icon icon={Tick02Icon} className="size-3.5" />}
                      </DropdownMenuItem>
                    ))}
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>

              <PropertyRow label="Curator">
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      <Icon icon={Layers01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                      <FadeText className="flex-1">{curatorSpace?.name ?? "None"}</FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-52">
                    <DropdownMenuLabel className="text-2xs text-muted-foreground">
                      APEC Curator Space
                    </DropdownMenuLabel>
                    <DropdownMenuItem onSelect={() => patchProperty((prev) => ({ ...prev, curator_space_id: "" }))}>
                      <span className="flex-1 text-xs">None</span>
                      {!draft.curator_space_id && <Icon icon={Tick02Icon} className="size-3.5" />}
                    </DropdownMenuItem>
                    {spaces.map((s) => (
                      <DropdownMenuItem
                        key={s.id}
                        onSelect={() => patchProperty((prev) => ({ ...prev, curator_space_id: s.id }))}
                      >
                        <FadeText className="flex-1 text-xs">{s.name}</FadeText>
                        {draft.curator_space_id === s.id && <Icon icon={Tick02Icon} className="size-3.5" />}
                      </DropdownMenuItem>
                    ))}
                  </DropdownMenuContent>
                </DropdownMenu>
              </PropertyRow>

              <PropertyRow label="Spaces">
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50 disabled:opacity-70"
                    >
                      <FadeText className="flex-1">
                        {linkedSpaces.length === 0
                          ? "None"
                          : linkedSpaces.map((s) => s.name).join(", ")}
                      </FadeText>
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="w-52">
                    <DropdownMenuLabel className="text-2xs text-muted-foreground">
                      Mounted Team Spaces
                    </DropdownMenuLabel>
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

              {selectedProfile?.singleton_chat_id && (
                <PropertyRow label="Thread">
                  <button
                    type="button"
                    onClick={() => onOpenChat(selectedProfile.singleton_chat_id!)}
                    className="inline-flex items-center gap-1.5 rounded-md px-1.5 py-1 text-xs text-blue-500 transition-colors hover:bg-accent/50 dark:text-blue-400"
                  >
                    <Icon icon={Message01Icon} className="size-3.5" aria-hidden="true" />
                    Open persistent thread
                  </button>
                </PropertyRow>
              )}
            </div>

            <div className="h-px bg-border/40" />

            {/* Capabilities */}
            <div className="space-y-1">
              <div className="px-1.5 text-xs font-medium text-muted-foreground">Capabilities</div>
              <CapabilitySwitch
                label="Team Machine tools"
                checked={draft.include_machine_tools}
                disabled={!isAdmin}
                onChange={(v) => patchProperty((prev) => ({ ...prev, include_machine_tools: v }))}
              />
              <CapabilitySwitch
                label="Spaces knowledge"
                checked={draft.include_space_tools}
                disabled={!isAdmin}
                onChange={(v) => patchProperty((prev) => ({ ...prev, include_space_tools: v }))}
              />
              <CapabilitySwitch
                label="Subagent spawning"
                checked={draft.subagents_enabled}
                disabled={!isAdmin}
                onChange={(v) => patchProperty((prev) => ({ ...prev, subagents_enabled: v }))}
              />
              <CapabilitySwitch
                label="Available in Channels"
                checked={draft.available_in_work}
                disabled={!isAdmin}
                onChange={(v) => patchProperty((prev) => ({ ...prev, available_in_work: v }))}
              />
            </div>

            {machines.length > 0 && (
              <>
                <div className="h-px bg-border/40" />
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between px-1.5">
                    <span className="text-xs font-medium text-muted-foreground">Machines</span>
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
