import { useEffect, useMemo, useState } from "react";
import { CpuIcon, Tick02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { FadeText } from "@guild/ui/components/fade-text";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { HarnessIcon, formatHarnessName } from "../../components/HarnessIcon";
import type { TeamExecutor } from "../../lib/api/executors";
import type { SwarmPeer, SwarmProfileSummary } from "../../lib/api/swarms";
import { getProfile, type MCPPolicy, type ProfileRow, type UpsertProfileInput } from "../org/runtime/runtime-api";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";

export type Choice = { value: string; label: string };

const MCP_MODE_OPTIONS = [
  { id: "all_allowed", label: "All allowed", hint: "Every workspace integration" },
  { id: "selected", label: "Selected only", hint: "Restrict to chosen integrations" },
  { id: "denylist", label: "All except blocked", hint: "Block specific integrations" },
  { id: "none", label: "No MCP tools", hint: "Built-in tools only" },
] as const;

const BUILTIN_HARNESS_OPTIONS = ["agy", "claude", "codex", "pi"] as const;

function sanitizeHandle(raw: string): string {
  return raw
    .toLowerCase()
    .replace(/^@+/, "")
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^-+/, "")
    .slice(0, 64);
}

export function memberInput(profile?: ProfileRow): UpsertProfileInput {
  return {
    label: profile?.label ?? "",
    slug: profile?.slug ?? "",
    description: profile?.description ?? "",
    system_prompt: profile?.system_prompt ?? "",
    model_route: profile?.model_route ?? "",
    runtime_kind: profile?.runtime_kind || "guild",
    external_harness: profile?.external_harness ?? "",
    machine_pool: profile?.machine_pool ?? "",
    harness_id: profile?.harness_id || undefined,
    mcp_policy: profile?.mcp_policy ?? {
      mode: "all_allowed",
      include_machine_tools: true,
      include_space_tools: true,
      include_guild_history_tools: true,
    },
    egress_profile: profile?.egress_profile,
    subagent_policy: profile?.subagent_policy ?? { enabled: false },
    default_space_ids: profile?.default_space_ids,
    can_invoke: profile?.can_invoke,
    sponsor_id: profile?.sponsor_id,
    dream_enabled: profile?.dream_enabled,
    dream_interval_hours: profile?.dream_interval_hours,
    dream_min_events: profile?.dream_min_events,
    session_mode: "per_task",
    available_in_work: false,
    allowed_teams: profile?.swarm_id ? profile.allowed_teams : [],
    is_default_thread: false,
    is_default_routine: false,
  };
}

export function memberInputFromPeer(peer: SwarmPeer): UpsertProfileInput {
  const runtimeKind = peer.runtime_kind || "guild";
  const externalHarness = runtimeKind === "external_harness" ? (peer.harness ?? "") : "";
  return {
    label: peer.profile_label || peer.handle || "",
    slug: peer.handle || peer.profile_slug || "",
    description: peer.role_summary ?? "",
    system_prompt: peer.system_prompt ?? "",
    model_route: peer.model_override || peer.model_route || "",
    runtime_kind: runtimeKind,
    external_harness: externalHarness,
    machine_pool: peer.machine_pool ?? "",
    harness_id: peer.harness_id || undefined,
    mcp_policy: peer.mcp_policy ?? {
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
  };
}

export function memberInputFromSummary(summary: SwarmProfileSummary): UpsertProfileInput {
  const runtimeKind = summary.runtime_kind || "guild";
  const externalHarness = summary.external_harness || (runtimeKind === "external_harness" ? summary.harness : "") || "";
  return {
    label: summary.label ?? "",
    slug: summary.slug ?? "",
    description: summary.role_summary ?? "",
    system_prompt: summary.system_prompt ?? "",
    model_route: summary.model_route ?? "",
    runtime_kind: runtimeKind,
    external_harness: externalHarness,
    machine_pool: summary.machine_pool ?? "",
    harness_id: summary.harness_id || undefined,
    mcp_policy: summary.mcp_policy ?? {
      mode: "all_allowed",
      include_machine_tools: true,
      include_space_tools: true,
      include_guild_history_tools: true,
    },
    egress_profile: summary.egress_profile,
    subagent_policy: summary.subagent_policy ?? { enabled: false },
    default_space_ids: summary.default_space_ids,
    can_invoke: summary.can_invoke,
    sponsor_id: summary.sponsor_id ?? undefined,
    dream_enabled: summary.dream_enabled,
    dream_interval_hours: summary.dream_interval_hours,
    dream_min_events: summary.dream_min_events,
    session_mode: "per_task",
    available_in_work: false,
    allowed_teams: summary.swarm_id ? (summary.allowed_teams ?? []) : [],
    is_default_thread: false,
    is_default_routine: false,
  };
}

function MemberPropertyRow({ label, title, children }: { label: string; title?: string; children: React.ReactNode }) {
  return (
    <div className="grid grid-cols-[120px_minmax(0,1fr)] items-center gap-2 py-0.5 text-sm">
      <span title={title} className="text-xs text-muted-foreground">
        {label}
      </span>
      <div className="min-w-0">{children}</div>
    </div>
  );
}

function MemberSwitchRow({
  label,
  hint,
  checked,
  onChange,
}: {
  label: string;
  hint?: string;
  checked: boolean;
  onChange: (next: boolean) => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      title={hint}
      onClick={() => onChange(!checked)}
      className="flex w-full items-center justify-between gap-3 rounded-md px-1.5 py-1.5 text-left text-xs transition-colors hover:bg-accent/45"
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

export function SwarmMemberEditor({
  id,
  value,
  initial,
  initialProfile,
  existing,
  templateId,
  onChange,
  modelChoices,
  integrations,
  executors = [],
  showMachinePool = false,
  instructionsHint = "Applies to future runs",
  compact = false,
}: {
  id: string;
  value?: UpsertProfileInput;
  initial?: SwarmProfileSummary;
  initialProfile?: ProfileRow;
  existing: boolean;
  templateId?: string;
  onChange: (value: UpsertProfileInput) => void;
  modelChoices: Choice[];
  integrations: Choice[];
  executors?: TeamExecutor[];
  showMachinePool?: boolean;
  instructionsHint?: string;
  compact?: boolean;
}) {
  const hydratedInitial = useMemo(() => {
    if (initial) {
      if (existing && templateId && initial.swarm_id && initial.swarm_id !== templateId) return undefined;
      return memberInputFromSummary(initial);
    }
    if (!existing && initialProfile) {
      return memberInput(initialProfile);
    }
    return undefined;
  }, [initial, initialProfile, existing, templateId]);

  const [loaded, setLoaded] = useState<UpsertProfileInput>();
  const [error, setError] = useState(false);
  const [customSlug, setCustomSlug] = useState(Boolean(value?.slug || hydratedInitial?.slug));
  const [customModelInput, setCustomModelInput] = useState("");
  const hasSeed = Boolean(value || hydratedInitial);

  useEffect(() => {
    if (hasSeed) return;
    let cancelled = false;
    void getProfile(id)
      .then((profile) => {
        if (!cancelled) {
          if (existing && (!templateId || profile.swarm_id !== templateId)) {
            setError(true);
            return;
          }
          setLoaded(memberInput(profile));
          setCustomSlug(true);
        }
      })
      .catch(() => {
        if (!cancelled) setError(true);
      });
    return () => {
      cancelled = true;
    };
  }, [id, hasSeed, existing, templateId]);

  const member = value ?? hydratedInitial ?? loaded;

  const detectedHarnesses = useMemo(() => {
    const names = new Set<string>(BUILTIN_HARNESS_OPTIONS);
    for (const ex of executors) {
      for (const h of ex.harnesses ?? ex.harness_status ?? []) {
        if (h.harness) names.add(h.harness);
      }
    }
    if (member?.external_harness) names.add(member.external_harness);
    return Array.from(names);
  }, [executors, member?.external_harness]);

  const externalHarnessModels = useMemo(() => {
    const harness = member?.external_harness?.trim().toLowerCase();
    if (!harness) return [];
    const seen = new Set<string>();
    for (const ex of executors) {
      for (const h of ex.harnesses ?? ex.harness_status ?? []) {
        if (h.harness.toLowerCase() === harness && h.models) {
          for (const m of h.models) seen.add(m);
        }
      }
    }
    return Array.from(seen).map((m) => ({ value: m, label: m }));
  }, [executors, member?.external_harness]);

  if (!member)
    return (
      <p className="py-3 pl-5 text-xs text-muted-foreground">
        {error ? "Could not load this agent. Close and reopen to retry." : "Loading agent…"}
      </p>
    );

  const change = (patch: Partial<UpsertProfileInput>) => onChange({ ...member, ...patch });
  const policy = member.mcp_policy ?? {};
  const setTools = (patch: MCPPolicy) => change({ mcp_policy: { ...policy, ...patch } });
  const selected = policy.integrations ?? [];
  const mode =
    policy.mode === "allowlist" ? "selected" : policy.mode === "all" ? "all_allowed" : policy.mode || "all_allowed";
  const isExternalRuntime = member.runtime_kind === "external_harness";
  const activeModelChoices = isExternalRuntime ? externalHarnessModels : modelChoices;
  const selectedModelLabel =
    activeModelChoices.find((c) => c.value === member.model_route)?.label ||
    member.model_route ||
    (isExternalRuntime ? "Harness default" : "Workspace default");
  const selectedModeMeta = MCP_MODE_OPTIONS.find((m) => m.id === mode) ?? MCP_MODE_OPTIONS[0];

  return (
    <div className={compact ? "space-y-4 pt-2 pb-2" : "mb-3 ml-5 space-y-5 border-l border-border/50 pl-5 pt-2 pb-3"}>
      {/* Borderless inline identity (matches standalone Agent editor) */}
      <div className="space-y-1">
        <input
          type="text"
          aria-label="Name"
          value={member.label}
          placeholder="Agent name"
          onChange={(e) => {
            const label = e.target.value;
            change({
              label,
              ...(!customSlug && !existing
                ? {
                    slug: sanitizeHandle(label).replace(/-+$/g, ""),
                  }
                : {}),
            });
          }}
          className="w-full border-0 bg-transparent text-base font-semibold leading-snug text-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
        />
        <div className="flex items-center gap-0.5 font-mono text-xs text-muted-foreground">
          <span className="select-none text-muted-foreground/60">@</span>
          <input
            type="text"
            aria-label="Handle"
            value={member.slug}
            placeholder="agent-handle"
            onChange={(e) => {
              setCustomSlug(true);
              change({ slug: sanitizeHandle(e.target.value) });
            }}
            className="min-w-0 flex-1 border-0 bg-transparent font-mono text-xs text-muted-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
          />
        </div>
        <input
          type="text"
          aria-label="Role summary"
          value={member.description}
          placeholder="Add a short role summary…"
          onChange={(e) => change({ description: e.target.value })}
          className="w-full border-0 bg-transparent pt-0.5 text-xs text-muted-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
        />
      </div>

      <div className="h-px bg-border/40" />

      {/* Borderless Agent instructions */}
      <div className="space-y-1.5">
        <div className="flex items-baseline justify-between gap-2">
          <span className="text-xs font-medium text-muted-foreground">Agent instructions</span>
          <span className="text-2xs text-muted-foreground/65">{instructionsHint}</span>
        </div>
        <CompactMarkdownEditor
          docKey={"participant:" + id}
          ariaLabel="Agent instructions"
          value={member.system_prompt}
          editable
          onChange={(system_prompt) => change({ system_prompt })}
          placeholder="Describe this agent’s responsibilities and how it should collaborate…"
          minHeightClassName="min-h-[6rem]"
        />
      </div>

      <div className="h-px bg-border/40" />

      {/* Clean 2-column hairline-divided Properties grid */}
      <div className="space-y-0.5">
        <MemberPropertyRow label="Runtime">
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                aria-label="Runtime"
                className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50"
              >
                <Icon icon={CpuIcon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
                <FadeText className="flex-1">{isExternalRuntime ? "External harness" : "Guild"}</FadeText>
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="w-56">
              <DropdownMenuItem
                onSelect={() =>
                  change({
                    runtime_kind: "guild",
                    external_harness: "",
                  })
                }
              >
                <div className="flex-1">
                  <div className="text-xs font-medium">Guild</div>
                  <div className="text-2xs text-muted-foreground">Hosted Guild runtime</div>
                </div>
                {!isExternalRuntime && <Icon icon={Tick02Icon} className="size-3.5" />}
              </DropdownMenuItem>
              <DropdownMenuItem
                onSelect={() =>
                  change({
                    runtime_kind: "external_harness",
                    external_harness: member.external_harness || "agy",
                  })
                }
              >
                <div className="flex-1">
                  <div className="text-xs font-medium">External harness</div>
                  <div className="text-2xs text-muted-foreground">CLI harness on a Team Machine</div>
                </div>
                {isExternalRuntime && <Icon icon={Tick02Icon} className="size-3.5" />}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </MemberPropertyRow>

        {isExternalRuntime && (
          <MemberPropertyRow label="Harness">
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  aria-label="Harness"
                  className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50"
                >
                  <HarnessIcon harness={member.external_harness || "guild"} className="size-3.5 shrink-0" />
                  <FadeText className="flex-1">
                    {member.external_harness ? formatHarnessName(member.external_harness) : "Select harness"}
                  </FadeText>
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="w-52">
                <DropdownMenuLabel className="text-2xs font-normal text-muted-foreground">
                  External harness
                </DropdownMenuLabel>
                {detectedHarnesses.map((h) => (
                  <DropdownMenuItem key={h} onSelect={() => change({ external_harness: h })}>
                    <HarnessIcon harness={h} className="size-3.5 shrink-0" />
                    <span className="flex-1 text-xs">{formatHarnessName(h)}</span>
                    {(member.external_harness ?? "").toLowerCase() === h.toLowerCase() && (
                      <Icon icon={Tick02Icon} className="size-3.5" />
                    )}
                  </DropdownMenuItem>
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
          </MemberPropertyRow>
        )}

        <MemberPropertyRow label="Model">
          <DropdownMenu
            onOpenChange={(open) => {
              if (open) setCustomModelInput(member.model_route);
            }}
          >
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                aria-label="Model"
                className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50"
              >
                <FadeText className="flex-1">{selectedModelLabel}</FadeText>
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="w-60">
              <DropdownMenuItem onSelect={() => change({ model_route: "" })}>
                <span className="flex-1 text-xs">{isExternalRuntime ? "Harness default" : "Workspace default"}</span>
                {!member.model_route && <Icon icon={Tick02Icon} className="size-3.5" />}
              </DropdownMenuItem>
              {activeModelChoices.map((c) => (
                <DropdownMenuItem key={c.value} onSelect={() => change({ model_route: c.value })}>
                  <FadeText className="flex-1 text-xs">{c.label}</FadeText>
                  {member.model_route === c.value && <Icon icon={Tick02Icon} className="size-3.5" />}
                </DropdownMenuItem>
              ))}
              <DropdownMenuSeparator />
              <form
                className="flex items-center gap-1 px-2 py-1"
                onSubmit={(e) => {
                  e.preventDefault();
                  change({ model_route: customModelInput.trim() });
                }}
              >
                <input
                  type="text"
                  aria-label="Custom model"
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
        </MemberPropertyRow>

        {showMachinePool && (
          <MemberPropertyRow label="Machine pool">
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  aria-label="Machine pool"
                  className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50"
                >
                  <FadeText className="flex-1">
                    {member.machine_pool
                      ? executors.find((ex) => ex.machine_id === member.machine_pool || ex.pool === member.machine_pool)
                          ?.label || member.machine_pool
                      : "Inherit swarm pool"}
                  </FadeText>
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="w-60">
                <DropdownMenuItem onSelect={() => change({ machine_pool: "" })}>
                  <span className="flex-1 text-xs">Inherit swarm pool</span>
                  {!member.machine_pool && <Icon icon={Tick02Icon} className="size-3.5" />}
                </DropdownMenuItem>
                {executors.map((ex) => (
                  <DropdownMenuItem key={ex.machine_id} onSelect={() => change({ machine_pool: ex.machine_id })}>
                    <FadeText className="flex-1 text-xs">{ex.label || ex.device_name || ex.machine_id}</FadeText>
                    {member.machine_pool === ex.machine_id && <Icon icon={Tick02Icon} className="size-3.5" />}
                  </DropdownMenuItem>
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
          </MemberPropertyRow>
        )}

        <MemberPropertyRow label="MCP integrations">
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                aria-label="MCP integrations"
                className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50"
              >
                <FadeText className="flex-1">{selectedModeMeta.label}</FadeText>
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="w-60">
              {MCP_MODE_OPTIONS.map((opt) => (
                <DropdownMenuItem key={opt.id} onSelect={() => setTools({ mode: opt.id })}>
                  <div className="flex-1">
                    <div className="text-xs font-medium">{opt.label}</div>
                    <div className="text-2xs text-muted-foreground">{opt.hint}</div>
                  </div>
                  {mode === opt.id && <Icon icon={Tick02Icon} className="size-3.5 shrink-0" />}
                </DropdownMenuItem>
              ))}
            </DropdownMenuContent>
          </DropdownMenu>
        </MemberPropertyRow>

        {(mode === "selected" || mode === "denylist") && (
          <div className="pt-1.5 pl-1">
            <div className="px-1.5 pb-1 text-2xs font-medium text-muted-foreground">
              {mode === "selected" ? "Allowed integrations" : "Blocked integrations"}
            </div>
            {integrations.length === 0 ? (
              <p className="px-1.5 py-1 text-xs text-muted-foreground">No workspace integrations</p>
            ) : (
              <div className="space-y-0.5">
                {integrations.map(({ value: key, label }) => (
                  <MemberSwitchRow
                    key={key}
                    label={label}
                    checked={selected.includes(key)}
                    onChange={(next) =>
                      setTools({
                        integrations: next ? [...selected, key] : selected.filter((x) => x !== key),
                      })
                    }
                  />
                ))}
              </div>
            )}
          </div>
        )}
      </div>

      <div className="h-px bg-border/40" />

      {/* Built-in tools & tool overrides */}
      <div className="space-y-1">
        <div className="px-1.5 pb-0.5 text-xs font-medium text-muted-foreground">Built-in tools</div>
        <MemberSwitchRow
          label="Machine"
          hint="Shell and filesystem tools on paired Team Machines"
          checked={policy.include_machine_tools ?? false}
          onChange={(next) => setTools({ include_machine_tools: next })}
        />
        <MemberSwitchRow
          label="Spaces"
          hint="Read and search workspace Knowledge Spaces"
          checked={policy.include_space_tools ?? true}
          onChange={(next) => setTools({ include_space_tools: next })}
        />
        <MemberSwitchRow
          label="History"
          hint="Read thread and channel history"
          checked={policy.include_guild_history_tools ?? true}
          onChange={(next) => setTools({ include_guild_history_tools: next })}
        />
      </div>

      <div className="space-y-0.5">
        <MemberPropertyRow label="Allowed tools">
          <input
            type="text"
            aria-label="Allowed tools"
            defaultValue={(policy.tool_allowlist ?? []).join(", ")}
            placeholder="Comma-separated names"
            onChange={(e) =>
              setTools({
                tool_allowlist: e.target.value
                  .split(",")
                  .map((t) => t.trim())
                  .filter(Boolean),
              })
            }
            className="w-full rounded-md border-0 bg-transparent px-1.5 py-1 font-mono text-xs text-foreground placeholder:text-muted-foreground/45 transition-colors hover:bg-accent/40 shadow-none outline-none"
          />
        </MemberPropertyRow>
        <MemberPropertyRow label="Blocked tools">
          <input
            type="text"
            aria-label="Blocked tools"
            defaultValue={(policy.tool_denylist ?? []).join(", ")}
            placeholder="Comma-separated names"
            onChange={(e) =>
              setTools({
                tool_denylist: e.target.value
                  .split(",")
                  .map((t) => t.trim())
                  .filter(Boolean),
              })
            }
            className="w-full rounded-md border-0 bg-transparent px-1.5 py-1 font-mono text-xs text-foreground placeholder:text-muted-foreground/45 transition-colors hover:bg-accent/40 shadow-none outline-none"
          />
        </MemberPropertyRow>
      </div>
    </div>
  );
}
