import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AlertCircle,
  ArrowLeft,
  CheckCircle2,
  Cpu,
  HardDrive,
  Layers,
  Loader2,
  Pencil,
  Plus,
  Server,
  Trash2,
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
import {
  createHarness,
  deleteHarness,
  isDigestPinnedImage,
  listHarnesses,
  updateHarness,
  type HarnessCapabilities,
  type HarnessRow,
  type SnapshotFidelity,
  type UpsertHarnessInput,
} from "./runtime-api";

const MIB = 1024 * 1024;

const FIDELITY_OPTIONS: { value: SnapshotFidelity; label: string; hint: string }[] = [
  { value: "volumes", label: "Volumes", hint: "Snapshot attached workspace volumes on idle" },
  { value: "disk", label: "Disk (rootfs)", hint: "Snapshot container filesystem and volumes" },
  { value: "memory", label: "Memory", hint: "Full memory + disk checkpoint for instant resume" },
  { value: "none", label: "None", hint: "Ephemeral container without suspension snapshots" },
];

const CAPABILITY_ITEMS: {
  key: keyof Pick<
    HarnessCapabilities,
    | "supports_thinking"
    | "supports_compaction"
    | "supports_steering"
    | "supports_approvals"
    | "supports_ask_user"
    | "supports_subagents"
  >;
  label: string;
}[] = [
  { key: "supports_thinking", label: "Thinking" },
  { key: "supports_compaction", label: "Compaction" },
  { key: "supports_steering", label: "Steering" },
  { key: "supports_approvals", label: "Approvals" },
  { key: "supports_ask_user", label: "Ask User" },
  { key: "supports_subagents", label: "Subagents" },
];

interface HarnessDraft {
  label: string;
  slug: string;
  description: string;
  image_ref: string;
  cpu_millicores: string;
  memory_mib: string;
  snapshot_fidelity: SnapshotFidelity;
  wakeup_probe_port: string;
  wakeup_probe_path: string;
  worker_pool: string;
  idle_timeout_seconds: string;
  enabled: boolean;
  capabilities: HarnessCapabilities;
}

function slugify(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^[^a-z0-9]+|-+$/g, "")
    .slice(0, 64);
}

function normalizeFidelity(raw: string | undefined): SnapshotFidelity {
  switch ((raw ?? "").toLowerCase()) {
    case "none":
    case "volumes":
    case "disk":
    case "memory":
      return raw!.toLowerCase() as SnapshotFidelity;
    default:
      return "volumes";
  }
}

function emptyHarnessDraft(): HarnessDraft {
  return {
    label: "",
    slug: "",
    description: "",
    image_ref: "",
    cpu_millicores: "1000",
    memory_mib: "2048",
    snapshot_fidelity: "volumes",
    wakeup_probe_port: "8080",
    wakeup_probe_path: "/healthz",
    worker_pool: "guild-default",
    idle_timeout_seconds: "600",
    enabled: true,
    capabilities: {
      supports_thinking: true,
      supports_compaction: true,
      supports_steering: true,
      supports_approvals: true,
      supports_ask_user: true,
      supports_subagents: true,
    },
  };
}

function draftFromHarness(h: HarnessRow): HarnessDraft {
  return {
    label: h.label ?? "",
    slug: h.slug ?? "",
    description: h.description ?? "",
    image_ref: h.image_ref ?? "",
    cpu_millicores: String(h.default_cpu_millicores || 1000),
    memory_mib: String(Math.max(256, Math.round((h.default_memory_bytes || 2048 * MIB) / MIB))),
    snapshot_fidelity: normalizeFidelity(h.snapshot_fidelity),
    wakeup_probe_port: String(h.wakeup_probe_port || 8080),
    wakeup_probe_path: h.wakeup_probe_path || "/healthz",
    worker_pool: h.worker_pool || "guild-default",
    idle_timeout_seconds: String(h.idle_timeout_seconds || 600),
    enabled: h.enabled !== false,
    capabilities: {
      harness_id: h.capabilities?.harness_id,
      harness_version: h.capabilities?.harness_version,
      supports_thinking: Boolean(h.capabilities?.supports_thinking),
      supports_compaction: Boolean(h.capabilities?.supports_compaction),
      compaction_command: h.capabilities?.compaction_command,
      supports_steering: Boolean(h.capabilities?.supports_steering),
      supports_approvals: Boolean(h.capabilities?.supports_approvals),
      supports_ask_user: Boolean(h.capabilities?.supports_ask_user),
      supports_subagents: Boolean(h.capabilities?.supports_subagents),
      context_window_tokens: h.capabilities?.context_window_tokens,
      supported_protocols: h.capabilities?.supported_protocols,
    },
  };
}

function formatMemoryMiB(bytes: number): string {
  const mib = Math.round(bytes / MIB);
  if (mib >= 1024 && mib % 1024 === 0) return `${mib / 1024} GiB`;
  return `${mib} MiB`;
}

function clampInt(value: string, fallback: number, min: number, max: number): number {
  const parsed = Number.parseInt(value, 10);
  if (Number.isNaN(parsed)) return fallback;
  return Math.max(min, Math.min(max, parsed));
}

export function HarnessesSection({
  detail = null,
  onDetailChange,
}: {
  detail?: string | null;
  onDetailChange?: (detail: string | null) => void;
}) {
  const [harnesses, setHarnesses] = useState<HarnessRow[] | null>(null);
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

  const loadHarnesses = useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    try {
      const res = await listHarnesses();
      setHarnesses(res.harnesses ?? []);
    } catch (cause) {
      setLoadError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadHarnesses();
  }, [loadHarnesses]);

  const editingHarness = useMemo(() => {
    if (!activeDetail || activeDetail === "new" || !harnesses) return null;
    return harnesses.find((h) => h.id === activeDetail || h.slug === activeDetail) ?? null;
  }, [activeDetail, harnesses]);

  const handleDelete = async (harness: HarnessRow) => {
    if (harness.builtin) return;
    if (!window.confirm(`Delete custom harness "${harness.label || harness.slug}"?`)) return;
    try {
      await deleteHarness(harness.id);
      toast.success("Harness deleted", { description: harness.label || harness.slug });
      if (activeDetail === harness.id || activeDetail === harness.slug) setDetail(null);
      await loadHarnesses();
    } catch (cause) {
      toast.error("Could not delete harness", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    }
  };

  if (activeDetail !== null) {
    if (loading && harnesses === null) {
      return (
        <section>
          <PageHeader
            title={activeDetail === "new" ? "Register harness" : "Edit harness"}
            description="Digest-pinned container runtime executed by Substrate."
          />
          <div className="console-panel max-w-4xl p-5">
            <SkeletonForm />
          </div>
        </section>
      );
    }

    if (activeDetail !== "new" && !editingHarness) {
      return (
        <section className="space-y-4">
          <PageHeader
            title="Harness not found"
            description="The requested harness does not exist or was removed."
            actions={
              <Button type="button" variant="outline" size="sm" onClick={() => setDetail(null)}>
                <ArrowLeft className="size-3.5" /> Back to harnesses
              </Button>
            }
          />
        </section>
      );
    }

    return (
      <HarnessEditor
        key={editingHarness?.id ?? "new"}
        existing={editingHarness}
        onBack={() => setDetail(null)}
        onSaved={async () => {
          await loadHarnesses();
          setDetail(null);
        }}
        onDelete={editingHarness && !editingHarness.builtin ? () => void handleDelete(editingHarness) : undefined}
      />
    );
  }

  return (
    <section className="space-y-5">
      <PageHeader
        title="Harnesses"
        description="Containerized agent runtimes executed by Substrate. Every Harness image must be digest-pinned (@sha256:…) for reproducible actor launches."
        actions={
          <Button type="button" size="sm" onClick={() => setDetail("new")}>
            <Plus className="size-3.5" /> Register harness
          </Button>
        }
      />

      {loading && harnesses === null && (
        <div className="console-panel p-5">
          <SkeletonRows rows={4} />
        </div>
      )}

      {loadError && !harnesses && (
        <div
          role="alert"
          className="flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
        >
          <AlertCircle className="mt-0.5 size-4 shrink-0" />
          <span>{loadError}</span>
        </div>
      )}

      {harnesses && harnesses.length === 0 && (
        <EmptyState
          icon={Layers}
          title="No harnesses registered"
          hint="Register a digest-pinned container harness to attach it to execution profiles."
          action={
            <Button type="button" size="sm" onClick={() => setDetail("new")}>
              <Plus className="size-3.5" /> Register harness
            </Button>
          }
          className="max-w-2xl"
        />
      )}

      {harnesses && harnesses.length > 0 && (
        <div className="console-panel divide-y divide-border overflow-hidden">
          {harnesses.map((harness) => {
            const activeCaps = CAPABILITY_ITEMS.filter((item) => Boolean(harness.capabilities?.[item.key]));
            return (
              <div
                key={harness.id}
                className="flex flex-col gap-3 px-4 py-4 transition-colors hover:bg-muted/35 sm:flex-row sm:items-start sm:justify-between sm:px-5"
              >
                <div className="min-w-0 flex-1 space-y-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <button
                      type="button"
                      onClick={() => setDetail(harness.id)}
                      className="truncate text-left text-sm font-semibold text-foreground hover:text-primary hover:underline"
                    >
                      {harness.label || harness.slug}
                    </button>
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
                      {harness.slug}
                    </code>
                    {harness.builtin ? (
                      <Badge variant="secondary" className="border-primary/20 bg-primary/10 text-primary">
                        Built-in
                      </Badge>
                    ) : (
                      <Badge variant="outline">Custom</Badge>
                    )}
                    {!harness.enabled && (
                      <Badge
                        variant="outline"
                        className="border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-400"
                      >
                        Disabled
                      </Badge>
                    )}
                  </div>

                  {harness.description && (
                    <p className="line-clamp-2 text-xs text-muted-foreground">{stripMarkdown(harness.description)}</p>
                  )}

                  <div className="truncate font-mono text-xs text-muted-foreground" title={harness.image_ref}>
                    {harness.image_ref}
                  </div>

                  <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
                    <span className="inline-flex items-center gap-1.5">
                      <Cpu className="size-3.5 shrink-0" />
                      <span>{harness.default_cpu_millicores}m CPU</span>
                    </span>
                    <span className="inline-flex items-center gap-1.5">
                      <HardDrive className="size-3.5 shrink-0" />
                      <span>{formatMemoryMiB(harness.default_memory_bytes)}</span>
                    </span>
                    <span className="inline-flex items-center gap-1.5">
                      <Server className="size-3.5 shrink-0" />
                      <span>Pool: {harness.worker_pool}</span>
                    </span>
                    <span>Snapshot: {harness.snapshot_fidelity}</span>
                    <span className="font-mono">
                      Probe :{harness.wakeup_probe_port}
                      {harness.wakeup_probe_path}
                    </span>
                  </div>

                  {activeCaps.length > 0 && (
                    <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
                      {activeCaps.map((cap) => (
                        <Badge key={cap.key} variant="outline" className="text-2xs font-normal">
                          {cap.label}
                        </Badge>
                      ))}
                    </div>
                  )}
                </div>

                <div className="flex shrink-0 items-center gap-1.5">
                  <Button type="button" variant="outline" size="sm" onClick={() => setDetail(harness.id)}>
                    <Pencil className="size-3.5" /> {harness.builtin ? "Configure" : "Edit"}
                  </Button>
                  {!harness.builtin && (
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      aria-label={`Delete ${harness.label || harness.slug}`}
                      className="text-destructive hover:text-destructive"
                      onClick={() => void handleDelete(harness)}
                    >
                      <Trash2 className="size-3.5" />
                    </Button>
                  )}
                </div>
              </div>
            );
          })}
        </div>
      )}
    </section>
  );
}

function HarnessEditor({
  existing,
  onBack,
  onSaved,
  onDelete,
}: {
  existing: HarnessRow | null;
  onBack: () => void;
  onSaved: () => Promise<void>;
  onDelete?: () => void;
}) {
  const [draft, setDraft] = useState<HarnessDraft>(() => (existing ? draftFromHarness(existing) : emptyHarnessDraft()));
  const [slugTouched, setSlugTouched] = useState(Boolean(existing));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const imageValid = draft.image_ref.trim() === "" ? null : isDigestPinnedImage(draft.image_ref);

  const update = <K extends keyof HarnessDraft>(key: K, value: HarnessDraft[K]) => {
    setDraft((prev) => ({ ...prev, [key]: value }));
  };

  const toggleCapability = (
    key: keyof Pick<
      HarnessCapabilities,
      | "supports_thinking"
      | "supports_compaction"
      | "supports_steering"
      | "supports_approvals"
      | "supports_ask_user"
      | "supports_subagents"
    >,
  ) => {
    setDraft((prev) => ({
      ...prev,
      capabilities: {
        ...prev.capabilities,
        [key]: !prev.capabilities[key],
      },
    }));
  };

  const handleSubmit = async (event: React.FormEvent) => {
    event.preventDefault();
    if (saving) return;

    const cleanSlug = draft.slug.trim();
    const cleanImage = draft.image_ref.trim();
    if (!cleanSlug) {
      setError("Harness slug is required.");
      return;
    }
    if (!isDigestPinnedImage(cleanImage)) {
      setError("Image reference must be digest-pinned with @sha256:<64-hex-characters>.");
      return;
    }

    const cpu = clampInt(draft.cpu_millicores, 1000, 100, 64_000);
    const memoryMiB = clampInt(draft.memory_mib, 2048, 256, 262_144);
    const probePort = clampInt(draft.wakeup_probe_port, 8080, 1, 65_535);
    const idleTimeout = clampInt(draft.idle_timeout_seconds, 600, 30, 86_400);

    const payload: UpsertHarnessInput = {
      slug: cleanSlug,
      label: draft.label.trim() || cleanSlug,
      description: draft.description.trim(),
      image_ref: cleanImage,
      capabilities: draft.capabilities,
      default_cpu_millicores: cpu,
      default_memory_bytes: memoryMiB * MIB,
      snapshot_fidelity: draft.snapshot_fidelity,
      wakeup_probe_port: probePort,
      wakeup_probe_path: draft.wakeup_probe_path.trim() || "/healthz",
      worker_pool: draft.worker_pool.trim() || "guild-default",
      idle_timeout_seconds: idleTimeout,
      default_env: existing?.default_env ?? {},
      enabled: draft.enabled,
    };

    setSaving(true);
    setError(null);
    try {
      if (existing) {
        await updateHarness(existing.id, payload);
        toast.success("Harness updated", { description: payload.label });
      } else {
        await createHarness(payload);
        toast.success("Harness registered", { description: payload.label });
      }
      await onSaved();
    } catch (cause) {
      const msg = cause instanceof Error ? cause.message : String(cause);
      setError(msg);
      toast.error("Could not save harness", { description: msg });
    } finally {
      setSaving(false);
    }
  };

  return (
    <section className="space-y-5">
      <PageHeader
        title={existing ? existing.label || existing.slug : "Register harness"}
        description={
          existing?.builtin
            ? "Built-in harness runtime. Built-in harnesses cannot be deleted."
            : "Register a digest-pinned container image for Substrate actor execution."
        }
        actions={
          <Button type="button" variant="outline" size="sm" onClick={onBack}>
            <ArrowLeft className="size-3.5" /> Back to harnesses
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

        <div className="console-panel">
          <h2 className="console-panel-heading">Image &amp; identity</h2>
          <fieldset disabled={saving} className="space-y-5 p-4 sm:p-5">
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label="Label" hint="Human-readable runtime name.">
                <Input
                  required
                  maxLength={120}
                  placeholder="e.g. Claude Code Runtime"
                  value={draft.label}
                  onChange={(e) => {
                    const next = e.currentTarget.value;
                    update("label", next);
                    if (!slugTouched) update("slug", slugify(next));
                  }}
                />
              </Field>
              <Field label="Slug" hint="Lowercase letters, digits, hyphens, and underscores.">
                <Input
                  required
                  pattern="[a-z0-9][a-z0-9_-]{0,63}"
                  className="font-mono"
                  placeholder="e.g. claude-code"
                  value={draft.slug}
                  onChange={(e) => {
                    setSlugTouched(true);
                    update("slug", e.currentTarget.value);
                  }}
                />
              </Field>
            </div>

            <Field label="Description" hint="Optional notes on tools, preinstalled SDKs, or intended workloads.">
              <Input
                maxLength={280}
                placeholder="Containerized harness supporting streaming turns, steering, and subagents"
                value={draft.description}
                onChange={(e) => update("description", e.currentTarget.value)}
              />
            </Field>

            <Field
              label="Digest-pinned image reference"
              hint="Must include an immutable SHA-256 digest (@sha256:<64 hex chars>)."
            >
              <div className="space-y-1.5">
                <Input
                  required
                  className="font-mono text-xs"
                  placeholder="registry.example.com/guild/harness@sha256:0123456789abcdef..."
                  value={draft.image_ref}
                  onChange={(e) => update("image_ref", e.currentTarget.value)}
                />
                {imageValid === true && (
                  <p className="flex items-center gap-1.5 text-xs text-emerald-700 dark:text-emerald-400">
                    <CheckCircle2 className="size-3.5 shrink-0" /> Digest-pinned image reference valid
                  </p>
                )}
                {imageValid === false && (
                  <p className="flex items-center gap-1.5 text-xs text-amber-700 dark:text-amber-400">
                    <AlertCircle className="size-3.5 shrink-0" /> Must end with <code>@sha256:</code> followed by 64
                    hexadecimal characters.
                  </p>
                )}
              </div>
            </Field>
          </fieldset>
        </div>

        <div className="console-panel">
          <h2 className="console-panel-heading">Resources &amp; Substrate lifecycle</h2>
          <fieldset disabled={saving} className="space-y-5 p-4 sm:p-5">
            <div className="grid gap-4 sm:grid-cols-3">
              <Field label="CPU (millicores)" hint="e.g. 1000 = 1 vCPU, 2000 = 2 vCPU.">
                <Input
                  type="number"
                  min={100}
                  max={64000}
                  step={100}
                  value={draft.cpu_millicores}
                  onChange={(e) => update("cpu_millicores", e.currentTarget.value)}
                />
              </Field>
              <Field label="Memory (MiB)" hint="Minimum 256 MiB (e.g. 2048 = 2 GiB).">
                <Input
                  type="number"
                  min={256}
                  max={262144}
                  step={256}
                  value={draft.memory_mib}
                  onChange={(e) => update("memory_mib", e.currentTarget.value)}
                />
              </Field>
              <Field label="Snapshot fidelity" hint="State preserved when an idle actor suspends.">
                <Select
                  value={draft.snapshot_fidelity}
                  onValueChange={(v) => update("snapshot_fidelity", v as SnapshotFidelity)}
                >
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {FIDELITY_OPTIONS.map((opt) => (
                      <SelectItem key={opt.value} value={opt.value}>
                        {opt.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </Field>
            </div>

            <div className="grid gap-4 border-t border-border pt-5 sm:grid-cols-2 lg:grid-cols-4">
              <Field label="Worker pool" hint="Substrate pool name.">
                <Input
                  className="font-mono text-sm"
                  value={draft.worker_pool}
                  onChange={(e) => update("worker_pool", e.currentTarget.value)}
                />
              </Field>
              <Field label="Wakeup probe port" hint="HTTP readiness port.">
                <Input
                  type="number"
                  min={1}
                  max={65535}
                  className="font-mono text-sm"
                  value={draft.wakeup_probe_port}
                  onChange={(e) => update("wakeup_probe_port", e.currentTarget.value)}
                />
              </Field>
              <Field label="Wakeup probe path" hint="HTTP readiness path.">
                <Input
                  className="font-mono text-sm"
                  value={draft.wakeup_probe_path}
                  onChange={(e) => update("wakeup_probe_path", e.currentTarget.value)}
                />
              </Field>
              <Field label="Idle timeout (s)" hint="Seconds before suspension.">
                <Input
                  type="number"
                  min={30}
                  max={86400}
                  className="font-mono text-sm"
                  value={draft.idle_timeout_seconds}
                  onChange={(e) => update("idle_timeout_seconds", e.currentTarget.value)}
                />
              </Field>
            </div>
          </fieldset>
        </div>

        <div className="console-panel">
          <h2 className="console-panel-heading">Capabilities</h2>
          <fieldset disabled={saving} className="space-y-4 p-4 sm:p-5">
            <p className="text-xs text-muted-foreground">
              Declared harness capabilities (refreshed automatically when Substrate probes the harness image).
            </p>
            <div className="grid gap-2.5 sm:grid-cols-3">
              {CAPABILITY_ITEMS.map((item) => {
                const active = Boolean(draft.capabilities[item.key]);
                return (
                  <label
                    key={item.key}
                    className={`flex cursor-pointer items-center gap-2.5 rounded-md border px-3 py-2 text-sm transition-colors ${
                      active ? "border-primary/40 bg-primary/5 text-foreground" : "border-border text-muted-foreground"
                    }`}
                  >
                    <input
                      type="checkbox"
                      checked={active}
                      onChange={() => toggleCapability(item.key)}
                      className="size-4 accent-primary"
                    />
                    <span>{item.label}</span>
                  </label>
                );
              })}
            </div>
          </fieldset>
        </div>

        <div className="console-panel-footer rounded-lg border border-border bg-card">
          {existing && !existing.builtin && onDelete && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={saving}
              className="mr-auto text-destructive hover:text-destructive"
              onClick={onDelete}
            >
              <Trash2 className="size-3.5" /> Delete harness
            </Button>
          )}
          <Button type="button" variant="ghost" size="sm" disabled={saving} onClick={onBack}>
            Cancel
          </Button>
          <Button
            type="submit"
            size="sm"
            disabled={saving || !draft.slug.trim() || !isDigestPinnedImage(draft.image_ref)}
          >
            {saving && <Loader2 className="size-3.5 animate-spin" />}
            {existing ? "Save harness" : "Register harness"}
          </Button>
        </div>
      </form>
    </section>
  );
}
