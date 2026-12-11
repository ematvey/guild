import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AlertCircle,
  ArrowLeft,
  ArrowUpRight,
  Bot,
  ChevronRight,
  Cpu,
  GitBranch,
  Layers,
  Loader2,
  Pencil,
  Plus,
  Trash2,
  Webhook,
} from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonForm, SkeletonRows } from "@guild/ui/components/skeleton";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { PageHeader } from "../../../client/src/components/page-header";
import { Field } from "../../../client/src/views/settings/components/field";
import { listLLMRoutes, type LLMModelRouteRow } from "../integrations/gateway-api";
import {
  createProfile,
  deleteProfile,
  listHarnesses,
  listProfiles,
  normalizeLifecycleHooks,
  updateProfile,
  type HarnessRow,
  type HookEvent,
  type LifecycleHook,
  type ProfileRow,
  type UpsertProfileInput,
} from "./runtime-api";

const CUSTOM_MODEL_ROUTE = "__custom__";
const MAX_SYSTEM_PROMPT_CHARS = 32_768;

const HOOK_EVENTS: { value: HookEvent; label: string; hint: string }[] = [
  { value: "on_session_start", label: "on_session_start", hint: "Recall context when a Thread actor boots" },
  { value: "before_turn", label: "before_turn", hint: "Recall context before each user Turn" },
  { value: "after_turn", label: "after_turn", hint: "Persist turn summary after settlement" },
  { value: "on_subagent_complete", label: "on_subagent_complete", hint: "Run after a child subagent settles" },
  { value: "on_session_end", label: "on_session_end", hint: "Flush state when a session ends" },
];

interface HookDraft {
  key: string;
  original?: LifecycleHook;
  event: HookEvent;
  mcp_url: string;
  tool_name: string;
  timeout_ms: string;
  fail_open: boolean;
}

interface ProfileDraft {
  label: string;
  slug: string;
  description: string;
  harness_id: string;
  model_route: string;
  system_prompt: string;
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  subagents_enabled: boolean;
  subagents_max_depth: string;
  subagents_max_concurrent: string;
  subagents_timeout_seconds: string;
  inherit_org_hooks: boolean;
  hooks: HookDraft[];
  allowed_roles_csv: string;
  egress_name: string;
  https_allowlist_text: string;
}

function slugify(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^[^a-z0-9]+|-+$/g, "")
    .slice(0, 64);
}

function makeHookKey(): string {
  return `hook-${Math.random().toString(36).slice(2, 10)}`;
}

export function emptyDraft(defaultHarnessId: string, defaultModelRoute: string): ProfileDraft {
  return {
    label: "",
    slug: "",
    description: "",
    harness_id: defaultHarnessId,
    model_route: defaultModelRoute,
    system_prompt: "",
    available_in_work: true,
    is_default_thread: false,
    is_default_routine: false,
    subagents_enabled: true,
    subagents_max_depth: "2",
    subagents_max_concurrent: "4",
    subagents_timeout_seconds: "300",
    inherit_org_hooks: true,
    hooks: [],
    allowed_roles_csv: "",
    egress_name: "",
    https_allowlist_text: "",
  };
}

export function draftFromProfile(profile: ProfileRow): ProfileDraft {
  const inheritOrgHooks = profile.hooks_config == null;
  const hooks = normalizeLifecycleHooks(profile.hooks_config).map((h) => ({
    key: makeHookKey(),
    original: h,
    event: h.event,
    mcp_url: h.mcp_url ?? "",
    tool_name: h.tool_name ?? "",
    timeout_ms: String(h.timeout_ms ?? 4000),
    fail_open: h.fail_open !== false,
  }));
  return {
    label: profile.label ?? "",
    slug: profile.slug ?? "",
    description: profile.description ?? "",
    harness_id: profile.harness_id ?? "",
    model_route: profile.model_route ?? "",
    system_prompt: profile.system_prompt ?? "",
    available_in_work: Boolean(profile.available_in_work),
    is_default_thread: Boolean(profile.is_default_thread),
    is_default_routine: Boolean(profile.is_default_routine),
    subagents_enabled: Boolean(profile.subagent_policy?.enabled),
    subagents_max_depth: String(profile.subagent_policy?.max_depth ?? 2),
    subagents_max_concurrent: String(profile.subagent_policy?.max_concurrent ?? 4),
    subagents_timeout_seconds: String(profile.subagent_policy?.default_timeout_seconds ?? 300),
    inherit_org_hooks: inheritOrgHooks,
    hooks,
    allowed_roles_csv: (profile.allowed_roles ?? []).join(", "),
    egress_name: profile.egress_profile?.name ?? "",
    https_allowlist_text: (profile.egress_profile?.https_allowlist ?? []).join("\n"),
  };
}

function parseList(input: string): string[] {
  return input
    .split(/[\n,]/)
    .map((item) => item.trim())
    .filter(Boolean);
}

function clampInt(value: string, fallback: number, min: number, max: number): number {
  const parsed = Number.parseInt(value, 10);
  if (Number.isNaN(parsed)) return fallback;
  return Math.max(min, Math.min(max, parsed));
}

function SwitchControl({
  checked,
  disabled,
  label,
  onChange,
}: {
  checked: boolean;
  disabled?: boolean;
  label: string;
  onChange: (checked: boolean) => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      disabled={disabled}
      onClick={() => onChange(!checked)}
      className={`relative inline-flex h-5 w-9 shrink-0 cursor-pointer items-center rounded-full border border-transparent transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/60 focus-visible:ring-offset-1 focus-visible:ring-offset-background disabled:cursor-not-allowed disabled:opacity-50 ${
        checked ? "bg-primary" : "bg-input"
      }`}
    >
      <span
        aria-hidden="true"
        className={`pointer-events-none block size-4 rounded-full shadow-sm transition-transform ${
          checked ? "translate-x-4 bg-primary-foreground" : "translate-x-0.5 bg-background dark:bg-foreground/85"
        }`}
      />
    </button>
  );
}

export function ProfilesSection({
  detail = null,
  onDetailChange,
  onOpenHarnesses,
}: {
  detail?: string | null;
  onDetailChange?: (detail: string | null) => void;
  onOpenHarnesses?: () => void;
}) {
  const [profiles, setProfiles] = useState<ProfileRow[] | null>(null);
  const [harnesses, setHarnesses] = useState<HarnessRow[]>([]);
  const [routes, setRoutes] = useState<LLMModelRouteRow[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [localDetail, setLocalDetail] = useState<string | null>(null);

  const activeDetail = onDetailChange ? detail : localDetail;
  const setDetail = useCallback(
    (next: string | null) => {
      if (onDetailChange) onDetailChange(next);
      else setLocalDetail(next);
    },
    [onDetailChange],
  );

  const loadAll = useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    try {
      const [pRes, hRes, rRes] = await Promise.all([
        listProfiles(),
        listHarnesses().catch(() => ({ harnesses: [] as HarnessRow[] })),
        listLLMRoutes().catch(() => ({ routes: [] as LLMModelRouteRow[] })),
      ]);
      setProfiles(pRes.profiles ?? []);
      setHarnesses(hRes.harnesses ?? []);
      setRoutes((rRes.routes ?? []).filter((r) => r.enabled));
    } catch (cause) {
      setLoadError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadAll();
  }, [loadAll]);

  const harnessById = useMemo(() => {
    const map = new Map<string, HarnessRow>();
    for (const h of harnesses) map.set(h.id, h);
    return map;
  }, [harnesses]);

  const editingProfile = useMemo(() => {
    if (!activeDetail || activeDetail === "new" || !profiles) return null;
    return profiles.find((p) => p.id === activeDetail || p.slug === activeDetail) ?? null;
  }, [activeDetail, profiles]);

  const handleDelete = async (profile: ProfileRow) => {
    if (!window.confirm(`Delete execution profile "${profile.label || profile.slug}"?`)) return;
    try {
      await deleteProfile(profile.id);
      toast.success("Profile deleted", { description: profile.label || profile.slug });
      if (activeDetail === profile.id || activeDetail === profile.slug) setDetail(null);
      await loadAll();
    } catch (cause) {
      toast.error("Could not delete profile", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    }
  };

  if (activeDetail !== null) {
    if (loading && profiles === null) {
      return (
        <section>
          <PageHeader
            title={activeDetail === "new" ? "New execution profile" : "Edit profile"}
            description="Stateless execution profile binding a Harness, model route, prompt, subagent policy, and MCP hooks."
          />
          <div className="console-panel max-w-4xl p-5">
            <SkeletonForm />
          </div>
        </section>
      );
    }

    if (activeDetail !== "new" && !editingProfile) {
      return (
        <section className="space-y-4">
          <PageHeader
            title="Profile not found"
            description="The requested execution profile does not exist or was deleted."
            actions={
              <Button type="button" variant="outline" size="sm" onClick={() => setDetail(null)}>
                <ArrowLeft className="size-3.5" /> Back to profiles
              </Button>
            }
          />
        </section>
      );
    }

    return (
      <ProfileEditor
        key={editingProfile?.id ?? "new"}
        existing={editingProfile}
        harnesses={harnesses}
        routes={routes}
        onBack={() => setDetail(null)}
        onOpenHarnesses={onOpenHarnesses}
        onSaved={async () => {
          await loadAll();
          setDetail(null);
        }}
        onDelete={editingProfile ? () => void handleDelete(editingProfile) : undefined}
      />
    );
  }

  return (
    <section className="space-y-5">
      <PageHeader
        title="Profiles"
        description="Stateless execution profiles binding a container Harness, LLM route, system prompt, native subagent limits, and swappable MCP lifecycle hooks."
        actions={
          <div className="flex flex-wrap items-center gap-2">
            {onOpenHarnesses && (
              <Button type="button" variant="outline" size="sm" onClick={onOpenHarnesses}>
                <Layers className="size-3.5" /> Harnesses <ArrowUpRight className="size-3.5" />
              </Button>
            )}
            <Button type="button" size="sm" onClick={() => setDetail("new")}>
              <Plus className="size-3.5" /> New profile
            </Button>
          </div>
        }
      />

      {loading && profiles === null && (
        <div className="console-panel p-5">
          <SkeletonRows rows={4} />
        </div>
      )}

      {loadError && !profiles && (
        <div
          role="alert"
          className="flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
        >
          <AlertCircle className="mt-0.5 size-4 shrink-0" />
          <span>{loadError}</span>
        </div>
      )}

      {profiles && profiles.length === 0 && (
        <EmptyState
          icon={Bot}
          title="No execution profiles yet"
          hint="Create an execution profile to choose the Harness, model route, system prompt, and optional MCP hooks used by Work threads and routines."
          action={
            <Button type="button" size="sm" onClick={() => setDetail("new")}>
              <Plus className="size-3.5" /> Create first profile
            </Button>
          }
          className="max-w-2xl"
        />
      )}

      {profiles && profiles.length > 0 && (
        <div className="console-panel divide-y divide-border overflow-hidden">
          {profiles.map((profile) => {
            const harness = harnessById.get(profile.harness_id);
            const hookCount = normalizeLifecycleHooks(profile.hooks_config).length;
            return (
              <div
                key={profile.id}
                className="flex flex-col gap-3 px-4 py-4 transition-colors hover:bg-muted/35 sm:flex-row sm:items-center sm:justify-between sm:px-5"
              >
                <div className="min-w-0 flex-1 space-y-1.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <button
                      type="button"
                      onClick={() => setDetail(profile.id)}
                      className="truncate text-left text-sm font-semibold text-foreground hover:text-primary hover:underline"
                    >
                      {profile.label || profile.slug}
                    </button>
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
                      {profile.slug}
                    </code>
                    <Badge variant="outline" className="font-mono text-2xs">
                      rev {profile.revision}
                    </Badge>
                    {profile.is_default_thread && (
                      <Badge variant="secondary" className="border-primary/20 bg-primary/10 text-primary">
                        Default Thread
                      </Badge>
                    )}
                    {profile.is_default_routine && (
                      <Badge variant="secondary" className="border-primary/20 bg-primary/10 text-primary">
                        Default Routine
                      </Badge>
                    )}
                    {profile.available_in_work ? (
                      <Badge
                        variant="outline"
                        className="border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400"
                      >
                        Visible in Work
                      </Badge>
                    ) : (
                      <Badge variant="outline" className="text-muted-foreground">
                        Hidden from Work
                      </Badge>
                    )}
                  </div>

                  {profile.description && (
                    <p className="line-clamp-2 text-xs text-muted-foreground">{stripMarkdown(profile.description)}</p>
                  )}

                  <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
                    <span className="inline-flex items-center gap-1.5">
                      <Layers className="size-3.5 shrink-0" />
                      <span>Harness:</span>
                      <span className="font-mono text-foreground">
                        {harness ? harness.label || harness.slug : profile.harness_id.slice(0, 8)}
                      </span>
                    </span>
                    <span className="inline-flex items-center gap-1.5">
                      <Cpu className="size-3.5 shrink-0" />
                      <span>Model:</span>
                      <span className="font-mono text-foreground">{profile.model_route || "default"}</span>
                    </span>
                    {profile.subagent_policy?.enabled && (
                      <span className="inline-flex items-center gap-1.5">
                        <GitBranch className="size-3.5 shrink-0" />
                        <span>
                          Subagents (depth {profile.subagent_policy.max_depth ?? 2}, max{" "}
                          {profile.subagent_policy.max_concurrent ?? 4})
                        </span>
                      </span>
                    )}
                    {hookCount > 0 && (
                      <span className="inline-flex items-center gap-1.5">
                        <Webhook className="size-3.5 shrink-0" />
                        <span>
                          {hookCount} {hookCount === 1 ? "MCP hook" : "MCP hooks"}
                        </span>
                      </span>
                    )}
                  </div>
                </div>

                <div className="flex shrink-0 items-center gap-1.5">
                  <Button type="button" variant="outline" size="sm" onClick={() => setDetail(profile.id)}>
                    <Pencil className="size-3.5" /> Edit
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    aria-label={`Delete ${profile.label || profile.slug}`}
                    className="text-destructive hover:text-destructive"
                    onClick={() => void handleDelete(profile)}
                  >
                    <Trash2 className="size-3.5" />
                  </Button>
                </div>
              </div>
            );
          })}
        </div>
      )}
    </section>
  );
}

export function buildProfileUpsertPayload(
  draft: ProfileDraft,
  existing: ProfileRow | null,
): { payload?: UpsertProfileInput; error?: string } {
  const cleanSlug = draft.slug.trim();
  const cleanLabel = draft.label.trim() || cleanSlug;
  if (!cleanSlug) {
    return { error: "Profile slug is required." };
  }
  if (!draft.harness_id) {
    return { error: "Select a container Harness for this profile." };
  }

  let hooksConfig: { hooks: LifecycleHook[] } | null = null;
  if (!draft.inherit_org_hooks) {
    const hooks: LifecycleHook[] = [];
    for (const h of draft.hooks) {
      const mcpUrl = h.mcp_url.trim();
      const toolName = h.tool_name.trim();
      if (!mcpUrl && !toolName) continue;
      if (!mcpUrl || !toolName) {
        return { error: "Every lifecycle hook requires both an MCP URL and a tool name." };
      }
      hooks.push({
        ...(h.original ?? {}),
        event: h.event,
        mcp_url: mcpUrl,
        tool_name: toolName,
        timeout_ms: clampInt(h.timeout_ms, 4000, 100, 30_000),
        fail_open: h.fail_open,
      });
    }
    hooksConfig = { hooks };
  }

  const httpsAllowlist = parseList(draft.https_allowlist_text);
  return {
    payload: {
      slug: cleanSlug,
      label: cleanLabel,
      description: draft.description.trim(),
      harness_id: draft.harness_id,
      model_route: draft.model_route.trim(),
      system_prompt: draft.system_prompt,
      mcp_policy: existing?.mcp_policy ?? {},
      egress_profile: {
        ...(existing?.egress_profile ?? {}),
        ...(draft.egress_name.trim() ? { name: draft.egress_name.trim() } : { name: undefined }),
        https_allowlist: httpsAllowlist.length > 0 ? httpsAllowlist : undefined,
      },
      hooks_config: hooksConfig,
      subagent_policy: {
        ...(existing?.subagent_policy ?? {}),
        enabled: draft.subagents_enabled,
        max_depth: clampInt(draft.subagents_max_depth, 2, 1, 3),
        max_concurrent: clampInt(draft.subagents_max_concurrent, 4, 1, 32),
        default_timeout_seconds: clampInt(draft.subagents_timeout_seconds, 300, 30, 900),
      },
      allowed_roles: parseList(draft.allowed_roles_csv),
      available_in_work: draft.available_in_work,
      is_default_thread: draft.is_default_thread,
      is_default_routine: draft.is_default_routine,
    },
  };
}

function ProfileEditor({
  existing,
  harnesses,
  routes,
  onBack,
  onOpenHarnesses,
  onSaved,
  onDelete,
}: {
  existing: ProfileRow | null;
  harnesses: HarnessRow[];
  routes: LLMModelRouteRow[];
  onBack: () => void;
  onOpenHarnesses?: () => void;
  onSaved: () => Promise<void>;
  onDelete?: () => void;
}) {
  const defaultHarnessId = harnesses.find((h) => h.enabled)?.id ?? harnesses[0]?.id ?? "";
  const defaultRoute = routes[0]?.model ?? "";
  const [draft, setDraft] = useState<ProfileDraft>(() =>
    existing ? draftFromProfile(existing) : emptyDraft(defaultHarnessId, defaultRoute),
  );
  const [slugTouched, setSlugTouched] = useState(Boolean(existing));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const routeNames = useMemo(() => new Set(routes.map((r) => r.model)), [routes]);
  const selectedRouteOption =
    draft.model_route.trim() !== "" && routeNames.has(draft.model_route.trim())
      ? draft.model_route.trim()
      : CUSTOM_MODEL_ROUTE;

  const update = <K extends keyof ProfileDraft>(key: K, value: ProfileDraft[K]) => {
    setDraft((prev) => ({ ...prev, [key]: value }));
  };

  const addHook = () => {
    setDraft((prev) => ({
      ...prev,
      inherit_org_hooks: false,
      hooks: [
        ...prev.hooks,
        {
          key: makeHookKey(),
          event: "before_turn",
          mcp_url: "",
          tool_name: "",
          timeout_ms: "4000",
          fail_open: true,
        },
      ],
    }));
  };

  const updateHook = (key: string, patch: Partial<HookDraft>) => {
    setDraft((prev) => ({
      ...prev,
      hooks: prev.hooks.map((h) => (h.key === key ? { ...h, ...patch } : h)),
    }));
  };

  const removeHook = (key: string) => {
    setDraft((prev) => ({
      ...prev,
      hooks: prev.hooks.filter((h) => h.key !== key),
    }));
  };

  const handleSubmit = async (event: React.FormEvent) => {
    event.preventDefault();
    if (saving) return;

    const { payload, error: validationError } = buildProfileUpsertPayload(draft, existing);
    if (validationError || !payload) {
      setError(validationError ?? "Invalid profile configuration.");
      return;
    }

    setSaving(true);
    setError(null);
    try {
      if (existing) {
        await updateProfile(existing.id, payload);
        toast.success("Profile updated", { description: payload.label });
      } else {
        await createProfile(payload);
        toast.success("Profile created", { description: payload.label });
      }
      await onSaved();
    } catch (cause) {
      const msg = cause instanceof Error ? cause.message : String(cause);
      setError(msg);
      toast.error("Could not save profile", { description: msg });
    } finally {
      setSaving(false);
    }
  };

  return (
    <section className="space-y-5">
      <PageHeader
        title={existing ? existing.label || existing.slug : "New execution profile"}
        description={
          existing
            ? `Revision ${existing.revision} · Changes apply to newly spawned actors and subsequent turns.`
            : "Define a stateless execution profile combining a Harness, model route, system prompt, subagent policy, and optional MCP hooks."
        }
        actions={
          <Button type="button" variant="outline" size="sm" onClick={onBack}>
            <ArrowLeft className="size-3.5" /> Back to profiles
          </Button>
        }
      />

      <form onSubmit={(e) => void handleSubmit(e)} className="max-w-4xl space-y-5">
        {error && (
          <div
            role="alert"
            className="flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
          >
            <AlertCircle className="mt-0.5 size-4 shrink-0" />
            <span>{error}</span>
          </div>
        )}

        {/* Basics */}
        <div className="console-panel">
          <h2 className="console-panel-heading">Basics</h2>
          <fieldset disabled={saving} className="space-y-5 p-4 sm:p-5">
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label="Label" hint="Display name shown in Control Center and Work.">
                <Input
                  required
                  maxLength={120}
                  placeholder="e.g. Default Assistant"
                  value={draft.label}
                  onChange={(e) => {
                    const next = e.currentTarget.value;
                    update("label", next);
                    if (!slugTouched) update("slug", slugify(next));
                  }}
                />
              </Field>
              <Field label="Slug" hint="Lowercase identifier used by API runs and subagent policies.">
                <Input
                  required
                  pattern="[a-z0-9][a-z0-9_-]{0,63}"
                  placeholder="e.g. default-assistant"
                  className="font-mono"
                  value={draft.slug}
                  onChange={(e) => {
                    setSlugTouched(true);
                    update("slug", e.currentTarget.value);
                  }}
                />
              </Field>
            </div>

            <Field label="Description" hint="Optional summary of when members or routines should use this profile.">
              <Input
                maxLength={280}
                placeholder="General-purpose coding and research profile"
                value={draft.description}
                onChange={(e) => update("description", e.currentTarget.value)}
              />
            </Field>

            <div className="grid gap-4 border-t border-border pt-5 sm:grid-cols-2">
              <Field label="Harness" hint="Container runtime image executed by Substrate.">
                {harnesses.length > 0 ? (
                  <Select value={draft.harness_id} onValueChange={(v) => update("harness_id", v)}>
                    <SelectTrigger>
                      <SelectValue placeholder="Select a harness" />
                    </SelectTrigger>
                    <SelectContent>
                      {harnesses.map((h) => (
                        <SelectItem key={h.id} value={h.id}>
                          {h.label || h.slug} ({h.slug}){h.builtin ? " · Built-in" : ""}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                ) : (
                  <div className="flex items-center justify-between gap-2 rounded-md border border-amber-500/30 bg-amber-500/5 px-3 py-2 text-xs text-amber-700 dark:text-amber-400">
                    <span>No harnesses registered yet.</span>
                    {onOpenHarnesses && (
                      <Button type="button" variant="outline" size="sm" onClick={onOpenHarnesses}>
                        Register harness
                      </Button>
                    )}
                  </div>
                )}
              </Field>

              <Field label="Model route" hint="Gateway model route name or alias (leave blank for org default).">
                <div className="space-y-2">
                  {routes.length > 0 && (
                    <Select
                      value={selectedRouteOption}
                      onValueChange={(next) => {
                        if (next !== CUSTOM_MODEL_ROUTE) update("model_route", next);
                      }}
                    >
                      <SelectTrigger>
                        <SelectValue placeholder="Select a gateway model route" />
                      </SelectTrigger>
                      <SelectContent>
                        {routes.map((r) => (
                          <SelectItem key={r.model} value={r.model}>
                            {r.alias && r.alias !== r.model ? `${r.alias} (${r.model})` : r.model}
                          </SelectItem>
                        ))}
                        <SelectItem value={CUSTOM_MODEL_ROUTE}>Custom model route…</SelectItem>
                      </SelectContent>
                    </Select>
                  )}
                  <Input
                    className="font-mono text-sm"
                    placeholder="e.g. claude-sonnet-4-5 or gpt-4.1"
                    value={draft.model_route}
                    onChange={(e) => update("model_route", e.currentTarget.value)}
                  />
                </div>
              </Field>
            </div>

            <div className="grid gap-3 border-t border-border pt-5 sm:grid-cols-3">
              <div className="flex items-center justify-between gap-3 rounded-md border border-border bg-muted/20 px-3 py-2.5">
                <div className="min-w-0">
                  <p className="text-xs font-medium text-foreground">Default Thread</p>
                  <p className="text-2xs text-muted-foreground">Used for new Work threads</p>
                </div>
                <SwitchControl
                  checked={draft.is_default_thread}
                  disabled={saving}
                  label="Default Thread profile"
                  onChange={(v) => update("is_default_thread", v)}
                />
              </div>

              <div className="flex items-center justify-between gap-3 rounded-md border border-border bg-muted/20 px-3 py-2.5">
                <div className="min-w-0">
                  <p className="text-xs font-medium text-foreground">Default Routine</p>
                  <p className="text-2xs text-muted-foreground">Used for scheduled routines</p>
                </div>
                <SwitchControl
                  checked={draft.is_default_routine}
                  disabled={saving}
                  label="Default Routine profile"
                  onChange={(v) => update("is_default_routine", v)}
                />
              </div>

              <div className="flex items-center justify-between gap-3 rounded-md border border-border bg-muted/20 px-3 py-2.5">
                <div className="min-w-0">
                  <p className="text-xs font-medium text-foreground">Visible in Work</p>
                  <p className="text-2xs text-muted-foreground">Selectable by members</p>
                </div>
                <SwitchControl
                  checked={draft.available_in_work}
                  disabled={saving}
                  label="Visible in Work"
                  onChange={(v) => update("available_in_work", v)}
                />
              </div>
            </div>
          </fieldset>
        </div>

        {/* System Prompt */}
        <div className="console-panel">
          <div className="console-panel-heading flex flex-wrap items-center justify-between gap-2">
            <h2>System prompt</h2>
            <span className="text-xs font-normal tabular-nums text-muted-foreground">
              {draft.system_prompt.length.toLocaleString()} / {MAX_SYSTEM_PROMPT_CHARS.toLocaleString()} characters
            </span>
          </div>
          <fieldset disabled={saving} className="p-4 sm:p-5">
            <label className="block">
              <span className="sr-only">System prompt</span>
              <textarea
                className="min-h-60 w-full resize-y rounded-md border border-input bg-background px-3.5 py-2.5 font-mono text-sm leading-relaxed outline-none transition-colors focus-visible:ring-1 focus-visible:ring-ring/50 disabled:opacity-50"
                maxLength={MAX_SYSTEM_PROMPT_CHARS}
                placeholder="Instructions applied to every session using this profile…"
                value={draft.system_prompt}
                onChange={(e) => update("system_prompt", e.currentTarget.value)}
              />
            </label>
          </fieldset>
        </div>

        {/* Native Subagents */}
        <div className="console-panel">
          <div className="console-panel-heading flex items-center justify-between gap-3">
            <div>
              <h2>Native subagents</h2>
              <p className="mt-0.5 text-xs font-normal text-muted-foreground">
                Allow this profile to spawn isolated child subagents inside a Thread.
              </p>
            </div>
            <SwitchControl
              checked={draft.subagents_enabled}
              disabled={saving}
              label="Enable native subagents"
              onChange={(v) => update("subagents_enabled", v)}
            />
          </div>
          {draft.subagents_enabled && (
            <fieldset disabled={saving} className="grid gap-4 p-4 sm:grid-cols-3 sm:p-5">
              <Field label="Max depth (1–3)" hint="Maximum nesting depth for child subagents.">
                <Input
                  type="number"
                  min={1}
                  max={3}
                  value={draft.subagents_max_depth}
                  onChange={(e) => update("subagents_max_depth", e.currentTarget.value)}
                />
              </Field>
              <Field label="Max concurrent" hint="Active child subagents allowed per Thread.">
                <Input
                  type="number"
                  min={1}
                  max={32}
                  value={draft.subagents_max_concurrent}
                  onChange={(e) => update("subagents_max_concurrent", e.currentTarget.value)}
                />
              </Field>
              <Field label="Timeout (seconds)" hint="Default execution timeout per child subagent (30–900s).">
                <Input
                  type="number"
                  min={30}
                  max={900}
                  value={draft.subagents_timeout_seconds}
                  onChange={(e) => update("subagents_timeout_seconds", e.currentTarget.value)}
                />
              </Field>
            </fieldset>
          )}
        </div>

        {/* Swappable MCP Lifecycle Hooks */}
        <div className="console-panel">
          <div className="console-panel-heading flex flex-wrap items-center justify-between gap-2">
            <div>
              <h2>Lifecycle hooks (MCP)</h2>
              <p className="mt-0.5 text-xs font-normal text-muted-foreground">
                Invoke any MCP server tool at session or turn boundaries. Guild stamps verified principal headers
                automatically.
              </p>
            </div>
            <div className="flex items-center gap-3">
              <div className="flex items-center gap-2">
                <span className="text-xs text-muted-foreground">Inherit organization defaults</span>
                <SwitchControl
                  checked={draft.inherit_org_hooks}
                  disabled={saving}
                  label="Inherit organization default lifecycle hooks"
                  onChange={(v) => update("inherit_org_hooks", v)}
                />
              </div>
              {!draft.inherit_org_hooks && (
                <Button type="button" variant="outline" size="sm" disabled={saving} onClick={addHook}>
                  <Plus className="size-3.5" /> Add hook
                </Button>
              )}
            </div>
          </div>
          <fieldset disabled={saving} className="space-y-3 p-4 sm:p-5">
            {draft.inherit_org_hooks ? (
              <p className="rounded-md border border-dashed border-border px-4 py-5 text-center text-xs text-muted-foreground">
                Inheriting organization default lifecycle hooks. Turn off inheritance to override with profile-specific
                hooks or disable hooks for this profile.
              </p>
            ) : draft.hooks.length === 0 ? (
              <p className="rounded-md border border-dashed border-border px-4 py-5 text-center text-xs text-muted-foreground">
                Overriding organization defaults with no hooks — lifecycle hooks are disabled for this profile. Add a
                hook to connect a memory, audit, or context MCP server.
              </p>
            ) : (
              draft.hooks.map((hook, idx) => (
                <div key={hook.key} className="space-y-3 rounded-lg border border-border bg-muted/15 p-3.5">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-xs font-medium text-muted-foreground">Hook #{idx + 1}</span>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="h-7 px-2 text-destructive hover:text-destructive"
                      onClick={() => removeHook(hook.key)}
                    >
                      <Trash2 className="size-3.5" /> Remove
                    </Button>
                  </div>
                  <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
                    <Field label="Event">
                      <Select
                        value={hook.event}
                        onValueChange={(val) => updateHook(hook.key, { event: val as HookEvent })}
                      >
                        <SelectTrigger className="font-mono text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {HOOK_EVENTS.map((ev) => (
                            <SelectItem key={ev.value} value={ev.value}>
                              <span className="font-mono text-xs">{ev.label}</span>
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </Field>

                    <Field label="MCP URL">
                      <Input
                        type="url"
                        className="font-mono text-xs"
                        placeholder="https://memory-mcp.internal/mcp"
                        value={hook.mcp_url}
                        onChange={(e) => updateHook(hook.key, { mcp_url: e.currentTarget.value })}
                      />
                    </Field>

                    <Field label="Tool name">
                      <Input
                        className="font-mono text-xs"
                        placeholder="recall_context"
                        value={hook.tool_name}
                        onChange={(e) => updateHook(hook.key, { tool_name: e.currentTarget.value })}
                      />
                    </Field>

                    <Field label="Timeout (ms)">
                      <div className="flex items-center gap-3">
                        <Input
                          type="number"
                          min={100}
                          max={30000}
                          className="font-mono text-xs"
                          value={hook.timeout_ms}
                          onChange={(e) => updateHook(hook.key, { timeout_ms: e.currentTarget.value })}
                        />
                        <div
                          className="flex shrink-0 items-center gap-1.5"
                          title="Ignore hook errors instead of failing turns"
                        >
                          <SwitchControl
                            checked={hook.fail_open}
                            disabled={saving}
                            label={`Hook ${idx + 1} fail open`}
                            onChange={(val) => updateHook(hook.key, { fail_open: val })}
                          />
                          <span className="text-xs text-muted-foreground">Fail open</span>
                        </div>
                      </div>
                    </Field>
                  </div>
                </div>
              ))
            )}
          </fieldset>
        </div>

        {/* Egress & Access (collapsed details) */}
        <details className="console-panel group">
          <summary className="flex cursor-pointer list-none items-center justify-between px-4 py-3 text-sm font-semibold sm:px-5">
            <span className="flex items-center gap-2">
              <ChevronRight className="size-4 text-muted-foreground transition-transform group-open:rotate-90" />
              Egress &amp; access control
            </span>
            <span className="text-xs font-normal text-muted-foreground">
              {parseList(draft.allowed_roles_csv).length > 0
                ? `${parseList(draft.allowed_roles_csv).length} role(s)`
                : "All members"}
              {parseList(draft.https_allowlist_text).length > 0
                ? ` · ${parseList(draft.https_allowlist_text).length} HTTPS host(s)`
                : ""}
            </span>
          </summary>
          <fieldset disabled={saving} className="space-y-4 border-t border-border p-4 sm:p-5">
            <Field
              label="Allowed OIDC / identity provider roles (optional)"
              hint="Comma-separated role names allowed to use this profile. Leave empty to allow all workspace members."
            >
              <Input
                className="font-mono text-sm"
                placeholder="e.g. engineering, platform-ops"
                value={draft.allowed_roles_csv}
                onChange={(e) => update("allowed_roles_csv", e.currentTarget.value)}
              />
            </Field>
            <Field
              label="Egress profile name (optional)"
              hint="Named Substrate egress policy preset (e.g. guild-gateway-only)."
            >
              <Input
                className="font-mono text-sm"
                placeholder="guild-gateway-only"
                value={draft.egress_name}
                onChange={(e) => update("egress_name", e.currentTarget.value)}
              />
            </Field>
            <Field
              label="HTTPS allowlist (optional)"
              hint="Additional outbound HTTPS hostnames allowed for actors running this profile (one per line or comma-separated)."
            >
              <textarea
                rows={3}
                className="w-full resize-y rounded-md border border-input bg-background px-3 py-2 font-mono text-xs outline-none transition-colors focus-visible:ring-1 focus-visible:ring-ring/50 disabled:opacity-50"
                placeholder={"api.github.com\nregistry.npmjs.org"}
                value={draft.https_allowlist_text}
                onChange={(e) => update("https_allowlist_text", e.currentTarget.value)}
              />
            </Field>
          </fieldset>
        </details>

        {/* Actions */}
        <div className="console-panel-footer rounded-lg border border-border bg-card">
          {existing && onDelete && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={saving}
              className="mr-auto text-destructive hover:text-destructive"
              onClick={onDelete}
            >
              <Trash2 className="size-3.5" /> Delete profile
            </Button>
          )}
          <Button type="button" variant="ghost" size="sm" disabled={saving} onClick={onBack}>
            Cancel
          </Button>
          <Button type="submit" size="sm" disabled={saving || !draft.slug.trim() || !draft.harness_id}>
            {saving && <Loader2 className="size-3.5 animate-spin" />}
            {existing ? "Save profile" : "Create profile"}
          </Button>
        </div>
      </form>
    </section>
  );
}
