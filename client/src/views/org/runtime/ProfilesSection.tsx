import { useCallback, useMemo, useState } from "react";
import {
  Add01Icon,
  AlertCircleIcon,
  ArrowLeft02Icon,
  ArrowRight01Icon,
  CpuIcon,
  Delete02Icon,
  GitBranchIcon,
  PencilEdit01Icon,
  Robot01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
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
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonForm, SkeletonRows } from "@guild/ui/components/skeleton";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { PageHeader } from "../../../components/page-header";
import { Field } from "../../settings/components/field";
import { useAdminLLMConfig } from "../integrations/llm-config-store";
import { useAdminProfiles } from "./profiles-store";
import { createProfile, deleteProfile, updateProfile, type ProfileRow, type UpsertProfileInput } from "./runtime-api";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";

const CUSTOM_MODEL_ROUTE = "__custom__";
const MAX_SYSTEM_PROMPT_CHARS = 32_768;

interface ProfileDraft {
  label: string;
  slug: string;
  description: string;
  model_route: string;
  system_prompt: string;
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  subagents_enabled: boolean;
  subagents_max_depth: string;
  subagents_max_concurrent: string;
  subagents_timeout_seconds: string;
  allowed_teams_csv: string;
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

export function emptyDraft(): ProfileDraft {
  return {
    label: "",
    slug: "",
    description: "",
    model_route: "",
    system_prompt: "",
    available_in_work: true,
    is_default_thread: false,
    is_default_routine: false,
    subagents_enabled: true,
    subagents_max_depth: "2",
    subagents_max_concurrent: "4",
    subagents_timeout_seconds: "300",
    allowed_teams_csv: "",
    egress_name: "",
    https_allowlist_text: "",
  };
}

export function draftFromProfile(profile: ProfileRow): ProfileDraft {
  return {
    label: profile.label ?? "",
    slug: profile.slug ?? "",
    description: profile.description ?? "",
    model_route: profile.model_route ?? "",
    system_prompt: profile.system_prompt ?? "",
    available_in_work: Boolean(profile.available_in_work),
    is_default_thread: Boolean(profile.is_default_thread),
    is_default_routine: Boolean(profile.is_default_routine),
    subagents_enabled: Boolean(profile.subagent_policy?.enabled),
    subagents_max_depth: String(profile.subagent_policy?.max_depth ?? 2),
    subagents_max_concurrent: String(profile.subagent_policy?.max_concurrent ?? 4),
    subagents_timeout_seconds: String(profile.subagent_policy?.default_timeout_seconds ?? 300),
    allowed_teams_csv: (profile.allowed_teams ?? []).join(", "),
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
}: {
  detail?: string | null;
  onDetailChange?: (detail: string | null) => void;
}) {
  const { profiles, loaded } = useAdminProfiles();
  const [localDetail, setLocalDetail] = useState<string | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<ProfileRow | null>(null);
  const [deleting, setDeleting] = useState(false);

  const activeDetail = onDetailChange ? detail : localDetail;
  const setDetail = useCallback(
    (next: string | null) => {
      if (onDetailChange) onDetailChange(next);
      else setLocalDetail(next);
    },
    [onDetailChange],
  );

  const editingProfile = useMemo(() => {
    if (!activeDetail || activeDetail === "new" || !loaded) return null;
    return profiles.find((p) => p.id === activeDetail || p.slug === activeDetail) ?? null;
  }, [activeDetail, profiles, loaded]);

  const handleConfirmDelete = async () => {
    if (!deleteTarget || deleting) return;
    const profile = deleteTarget;
    setDeleting(true);
    try {
      await deleteProfile(profile.id);
      setDeleteTarget(null);
      toast.success("Profile deleted", { description: profile.label || profile.slug });
      if (activeDetail === profile.id || activeDetail === profile.slug) setDetail(null);
    } catch (cause) {
      toast.error("Could not delete profile", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    } finally {
      setDeleting(false);
    }
  };

  const deleteDialog = (
    <AlertDialog
      open={deleteTarget !== null}
      onOpenChange={(open) => {
        if (!open && !deleting) setDeleteTarget(null);
      }}
    >
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>Delete execution profile?</AlertDialogTitle>
          <AlertDialogDescription>
            This permanently deletes &ldquo;{deleteTarget?.label || deleteTarget?.slug}&rdquo;.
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
  );

  if (activeDetail !== null) {
    if (!loaded) {
      return (
        <section>
          <PageHeader
            title={activeDetail === "new" ? "New execution profile" : "Edit profile"}
            description="Stateless execution profile with a model route, system prompt, and subagent policy."
          />
          <div className="min-w-0 max-w-4xl rounded-xl border border-border bg-card p-5">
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
                <Icon icon={ArrowLeft02Icon} className="size-3.5" /> Back to profiles
              </Button>
            }
          />
        </section>
      );
    }

    return (
      <>
        <ProfileEditor
          key={editingProfile?.id ?? "new"}
          existing={editingProfile}
          onBack={() => setDetail(null)}
          onSaved={async () => {
            setDetail(null);
          }}
          onDelete={editingProfile ? () => setDeleteTarget(editingProfile) : undefined}
        />
        {deleteDialog}
      </>
    );
  }

  return (
    <section className="space-y-5">
      <PageHeader
        title="Profiles"
        description="Stateless execution profiles with a model route, system prompt, and subagent limits."
        actions={
          <Button type="button" size="sm" onClick={() => setDetail("new")}>
            <Icon icon={Add01Icon} className="size-3.5" /> New profile
          </Button>
        }
      />

      {!loaded && (
        <div className="min-w-0 rounded-xl border border-border bg-card p-5">
          <SkeletonRows rows={4} />
        </div>
      )}

      {loaded && profiles.length === 0 && (
        <EmptyState
          icon={Robot01Icon}
          title="No execution profiles yet"
          hint="Create an execution profile to choose the model route, system prompt, and subagent limits used by Work threads and routines."
          action={
            <Button type="button" size="sm" onClick={() => setDetail("new")}>
              <Icon icon={Add01Icon} className="size-3.5" /> Create first profile
            </Button>
          }
          className="max-w-2xl"
        />
      )}

      {loaded && profiles.length > 0 && (
        <div className="min-w-0 divide-y divide-border overflow-hidden rounded-xl border border-border bg-card">
          {profiles.map((profile) => (
            <div
              key={profile.id}
              className="flex flex-col gap-3 px-4 py-4 transition-colors hover:bg-muted/35 sm:flex-row sm:items-center sm:justify-between sm:px-5"
            >
              <div className="min-w-0 flex-1 space-y-1.5">
                <div className="flex flex-wrap items-center gap-2">
                  <FadeText
                    as="button"
                    type="button"
                    onClick={() => setDetail(profile.id)}
                    className="text-left text-sm font-semibold text-foreground hover:text-primary hover:underline"
                  >
                    {profile.label || profile.slug}
                  </FadeText>
                  <code className="font-mono text-sm text-muted-foreground">
                    {profile.slug}
                  </code>
                  <span className="font-mono text-sm text-muted-foreground">rev {profile.revision}</span>
                  {profile.is_default_thread && (
                    <span className="text-sm font-medium text-primary">· Default Thread</span>
                  )}
                  {profile.is_default_routine && (
                    <span className="text-sm font-medium text-primary">· Default Routine</span>
                  )}
                  {profile.available_in_work ? (
                    <span className="text-sm text-emerald-700 dark:text-emerald-400">· Visible in Work</span>
                  ) : (
                    <span className="text-sm text-muted-foreground">· Hidden from Work</span>
                  )}
                </div>

                {profile.description && (
                  <p className="line-clamp-2 text-sm text-muted-foreground">{stripMarkdown(profile.description)}</p>
                )}

                <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-sm text-muted-foreground">
                  <span className="inline-flex items-center gap-1.5">
                    <Icon icon={CpuIcon} className="size-3.5 shrink-0" />
                    <span>Model:</span>
                    <span className="font-mono text-foreground">{profile.model_route || "default"}</span>
                  </span>
                  {profile.subagent_policy?.enabled && (
                    <span className="inline-flex items-center gap-1.5">
                      <Icon icon={GitBranchIcon} className="size-3.5 shrink-0" />
                      <span>
                        Subagents (depth {profile.subagent_policy.max_depth ?? 2}, max{" "}
                        {profile.subagent_policy.max_concurrent ?? 4})
                      </span>
                    </span>
                  )}
                </div>
              </div>

              <div className="flex shrink-0 items-center gap-1.5">
                <Button type="button" variant="outline" size="sm" onClick={() => setDetail(profile.id)}>
                  <Icon icon={PencilEdit01Icon} className="size-3.5" /> Edit
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  aria-label={`Delete ${profile.label || profile.slug}`}
                  className="text-destructive hover:text-destructive"
                  onClick={() => setDeleteTarget(profile)}
                >
                  <Icon icon={Delete02Icon} className="size-3.5" />
                </Button>
              </div>
            </div>
          ))}
        </div>
      )}
      {deleteDialog}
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

  const httpsAllowlist = parseList(draft.https_allowlist_text);
  return {
    payload: {
      slug: cleanSlug,
      label: cleanLabel,
      description: draft.description.trim(),
      ...(existing ? { harness_id: existing.harness_id } : {}),
      model_route: draft.model_route.trim(),
      system_prompt: draft.system_prompt,
      mcp_policy: existing?.mcp_policy ?? {},
      egress_profile: {
        ...(existing?.egress_profile ?? {}),
        ...(draft.egress_name.trim() ? { name: draft.egress_name.trim() } : { name: undefined }),
        https_allowlist: httpsAllowlist.length > 0 ? httpsAllowlist : undefined,
      },
      subagent_policy: {
        ...(existing?.subagent_policy ?? {}),
        enabled: draft.subagents_enabled,
        max_depth: clampInt(draft.subagents_max_depth, 2, 1, 3),
        max_concurrent: clampInt(draft.subagents_max_concurrent, 4, 1, 32),
        default_timeout_seconds: clampInt(draft.subagents_timeout_seconds, 300, 30, 900),
      },
      allowed_teams: parseList(draft.allowed_teams_csv),
      ...(existing?.default_space_ids !== undefined ? { default_space_ids: existing.default_space_ids } : {}),
      ...(existing?.runtime_kind !== undefined ? { runtime_kind: existing.runtime_kind } : {}),
      ...(existing?.session_mode !== undefined ? { session_mode: existing.session_mode } : {}),
      ...(existing?.can_invoke !== undefined ? { can_invoke: existing.can_invoke } : {}),
      ...(existing?.external_harness !== undefined ? { external_harness: existing.external_harness } : {}),
      ...(existing?.machine_pool !== undefined ? { machine_pool: existing.machine_pool } : {}),
      ...(existing?.dream_enabled !== undefined ? { dream_enabled: existing.dream_enabled } : {}),
      ...(existing?.dream_interval_hours !== undefined ? { dream_interval_hours: existing.dream_interval_hours } : {}),
      ...(existing?.dream_min_events !== undefined ? { dream_min_events: existing.dream_min_events } : {}),
      available_in_work: draft.available_in_work,
      is_default_thread: draft.is_default_thread,
      is_default_routine: draft.is_default_routine,
    },
  };
}

function ProfileEditor({
  existing,
  onBack,
  onSaved,
  onDelete,
}: {
  existing: ProfileRow | null;
  onBack: () => void;
  onSaved: () => Promise<void>;
  onDelete?: () => void;
}) {
  const { routes: allRoutes } = useAdminLLMConfig();
  const routes = useMemo(() => allRoutes.filter((r) => r.enabled), [allRoutes]);

  const [draft, setDraft] = useState<ProfileDraft>(() => (existing ? draftFromProfile(existing) : emptyDraft()));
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
            : "Define a stateless execution profile with a model route, system prompt, and subagent policy."
        }
        actions={
          <Button type="button" variant="outline" size="sm" onClick={onBack}>
            <Icon icon={ArrowLeft02Icon} className="size-3.5" /> Back to profiles
          </Button>
        }
      />

      <form onSubmit={(e) => void handleSubmit(e)} className="max-w-4xl space-y-5">
        {error && (
          <div
            role="alert"
            className="flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
          >
            <Icon icon={AlertCircleIcon} className="mt-0.5 size-4 shrink-0" />
            <span>{error}</span>
          </div>
        )}

        {/* Basics */}
        <div className="min-w-0 rounded-xl border border-border bg-card">
          <h2 className="border-b border-border px-4 py-3 text-sm font-semibold sm:px-5">Basics</h2>
          <fieldset disabled={saving} className="space-y-5 p-4 sm:p-5">
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label="Label" hint="Display name shown across the organization.">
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

            <div className="border-t border-border pt-5">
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
                  <p className="text-sm font-medium text-foreground">Default Thread</p>
                  <p className="text-sm text-muted-foreground">Used for new Work threads</p>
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
                  <p className="text-sm font-medium text-foreground">Default Routine</p>
                  <p className="text-sm text-muted-foreground">Used for scheduled routines</p>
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
                  <p className="text-sm font-medium text-foreground">Visible in Work</p>
                  <p className="text-sm text-muted-foreground">Selectable by members</p>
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
        <div className="min-w-0 rounded-xl border border-border bg-card">
          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3 text-sm font-semibold sm:px-5">
            <h2>System prompt</h2>
            <span className="text-sm font-normal tabular-nums text-muted-foreground">
              {draft.system_prompt.length.toLocaleString()} / {MAX_SYSTEM_PROMPT_CHARS.toLocaleString()} characters
            </span>
          </div>
          <fieldset disabled={saving} className="p-4 sm:p-5">
            <label className="block">
              <span className="sr-only">System prompt</span>
              <textarea
                className="min-h-60 w-full resize-y rounded-md border border-input bg-background px-3.5 py-2.5 font-mono text-sm leading-relaxed outline-none transition-colors disabled:opacity-50"
                maxLength={MAX_SYSTEM_PROMPT_CHARS}
                placeholder="Leave blank to use Guild's default assistant prompt, or enter custom instructions for this profile…"
                value={draft.system_prompt}
                onChange={(e) => update("system_prompt", e.currentTarget.value)}
              />
            </label>
          </fieldset>
        </div>

        {/* Native Subagents */}
        <div className="min-w-0 rounded-xl border border-border bg-card">
          <div className="flex items-center justify-between gap-3 border-b border-border px-4 py-3 text-sm font-semibold sm:px-5">
            <div>
              <h2>Native subagents</h2>
              <p className="mt-0.5 text-sm font-normal text-muted-foreground">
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

        {/* Egress & Access (collapsed details) */}
        <details className="group min-w-0 rounded-xl border border-border bg-card">
          <summary className="flex cursor-pointer list-none items-center justify-between px-4 py-3 text-sm font-semibold sm:px-5">
            <span className="flex items-center gap-2">
              <Icon
                icon={ArrowRight01Icon}
                className="size-4 text-muted-foreground transition-transform group-open:rotate-90"
              />
              Egress &amp; access control
            </span>
            <span className="text-sm font-normal text-muted-foreground">
              {parseList(draft.allowed_teams_csv).length > 0
                ? `${parseList(draft.allowed_teams_csv).length} team(s)`
                : "All members"}
              {parseList(draft.https_allowlist_text).length > 0
                ? ` · ${parseList(draft.https_allowlist_text).length} HTTPS host(s)`
                : ""}
            </span>
          </summary>
          <fieldset disabled={saving} className="space-y-4 border-t border-border p-4 sm:p-5">
            <Field
              label="Allowed Guild teams (optional)"
              hint="Comma-separated Guild team names allowed to use this profile. Leave empty to allow all workspace members."
            >
              <Input
                className="font-mono text-sm"
                placeholder="e.g. Engineering, DevOps"
                value={draft.allowed_teams_csv}
                onChange={(e) => update("allowed_teams_csv", e.currentTarget.value)}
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
                className="w-full resize-y rounded-md border border-input bg-background px-3 py-2 font-mono text-sm outline-none transition-colors disabled:opacity-50"
                placeholder={"api.github.com\nregistry.npmjs.org"}
                value={draft.https_allowlist_text}
                onChange={(e) => update("https_allowlist_text", e.currentTarget.value)}
              />
            </Field>
          </fieldset>
        </details>

        {/* Actions */}
        <div className="flex flex-wrap items-center justify-end gap-2 rounded-xl border border-border bg-card px-4 py-3 sm:px-5">
          {existing && onDelete && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={saving}
              className="mr-auto text-destructive hover:text-destructive"
              onClick={onDelete}
            >
              <Icon icon={Delete02Icon} className="size-3.5" /> Delete profile
            </Button>
          )}
          <Button type="button" variant="ghost" size="sm" disabled={saving} onClick={onBack}>
            Cancel
          </Button>
          <Button type="submit" size="sm" disabled={saving || !draft.slug.trim()}>
            {saving && <Spinner className="size-3.5" />}
            {existing ? "Save profile" : "Create profile"}
          </Button>
        </div>
      </form>
    </section>
  );
}
