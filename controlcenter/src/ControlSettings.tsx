import { useEffect, useMemo, useState } from "react";
import type { ColumnDef } from "@tanstack/react-table";
import {
  AlertCircle,
  ArrowUpRight,
  Bot,
  Check,
  ChevronDown,
  ChevronRight,
  Copy,
  Ellipsis,
  Eye,
  EyeOff,
  Plus,
  ScrollText,
  SlidersHorizontal,
  Webhook,
  Wrench,
} from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { DataTable } from "@guild/ui/components/data-table";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { Skeleton, SkeletonForm } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../client/src/components/page-header";
import { Field } from "../../client/src/views/settings/components/field";
import {
  getAssistantRegistry,
  getManagedAssistant,
  inspectAssistant,
  provisionAssistant,
  saveManagedAssistant,
  setAssistantAvailability,
  setAssistantDisplayName,
  setAssistantHooks,
  type RegisteredAssistant,
} from "../../client/src/lib/api/settings";
import { AssistantTabs, AssistantTools, countAttachedTools, type AgentSection } from "./AssistantTools";
import UsageSection from "./settings/UsageSection";
import UsersSection from "./settings/UsersSection";
import TeamsSection from "./settings/TeamsSection";
import WorkspaceSection from "./settings/WorkspaceSection";
import { IntegrationsSection } from "./integrations/IntegrationsSection";
import { LLMGatewaySection } from "./integrations/LLMGatewaySection";
import type { ChatRoute } from "../../client/src/views/thread/route";
import type { PushRoute } from "../../client/src/views/thread/hooks/use-thread-route";

const DEFAULT_MODEL_VALUE = "__default__";

export function ControlSettings({
  route,
  pushRoute,
  onAgentTitle,
}: {
  route: ChatRoute;
  pushRoute: PushRoute;
  onAgentTitle?: (value: { uid: string; label: string } | null) => void;
}) {
  const detail = route.settingsDetail;
  const onDetailChange = (settingsDetail: string | null) =>
    pushRoute({
      tab: "settings",
      settingsDetail,
      ...(route.settingsSection === "kagent-registry" ? { settingsSection: "guild-agents" } : {}),
    });
  const onOpenSection = (settingsSection: string, settingsDetail: string | null = null) =>
    pushRoute({ tab: "settings", settingsSection, settingsDetail });
  return (
    <div className="min-h-0 min-w-0 flex-1 overflow-y-auto">
      <div className="console-content">
        <SettingsBody
          section={route.settingsSection}
          detail={detail}
          onDetailChange={onDetailChange}
          onOpenSection={onOpenSection}
          onAgentTitle={onAgentTitle}
          usage={route.usage}
          onUsageChange={(usage) => pushRoute({ usage })}
        />
      </div>
    </div>
  );
}

function SettingsBody({
  section,
  detail,
  onDetailChange,
  onOpenSection,
  onAgentTitle,
  usage,
  onUsageChange,
}: {
  section: string | null;
  detail: string | null;
  onDetailChange: (detail: string | null) => void;
  onOpenSection: (section: string, detail?: string | null) => void;
  onAgentTitle?: (value: { uid: string; label: string } | null) => void;
  usage: ChatRoute["usage"];
  onUsageChange: (usage: ChatRoute["usage"]) => void;
}) {
  switch (section) {
    case "workspace":
      return <WorkspaceSection />;
    case "usage":
      return (
        <UsageSection detail={detail} onDetailChange={onDetailChange} usage={usage} onUsageChange={onUsageChange} />
      );
    case "managed-assistant":
      return <ManagedAssistantSettings onOpenAgents={() => onOpenSection("guild-agents")} />;
    case "guild-agents":
    case "kagent-registry":
      return (
        <AssistantRegistry
          detail={detail}
          onDetailChange={onDetailChange}
          onOpenSharedPrompt={() => onOpenSection("managed-assistant")}
          onAgentTitle={onAgentTitle}
        />
      );
    case "users":
      return <UsersSection detail={detail} onDetailChange={onDetailChange} />;
    case "teams":
      return <TeamsSection detail={detail} onDetailChange={onDetailChange} />;
    case "integrations":
      return <IntegrationsSection detail={detail} onDetailChange={onDetailChange} />;
    case "llm-gateway":
      return <LLMGatewaySection />;
    default:
      return null;
  }
}

/* ---------- Shared B2B presentation primitives ---------- */

function ReadyBadge({ ready }: { ready: boolean }) {
  return (
    <span
      className={`inline-flex shrink-0 items-center gap-1.5 rounded-full border px-2 py-0.5 text-xs font-medium ${
        ready
          ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400"
          : "border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-400"
      }`}
    >
      <span className={`size-1.5 rounded-full ${ready ? "bg-emerald-500" : "bg-amber-500"}`} aria-hidden="true" />
      {ready ? "Ready" : "Not ready"}
    </span>
  );
}

function OriginBadge({ managed }: { managed: boolean }) {
  return (
    <Badge
      variant="outline"
      className={
        managed ? "border-transparent bg-primary/10 text-primary" : "border-transparent bg-muted text-muted-foreground"
      }
    >
      {managed ? "Guild-managed" : "External"}
    </Badge>
  );
}

function AvailabilityBadge({ agent }: { agent: Pick<RegisteredAssistant, "available" | "override"> }) {
  return (
    <span className="inline-flex items-center gap-1.5 text-xs">
      <span
        className={`size-1.5 shrink-0 rounded-full ${agent.available ? "bg-emerald-500" : "bg-muted-foreground/45"}`}
        aria-hidden="true"
      />
      <span className={agent.available ? "font-medium text-foreground" : "text-muted-foreground"}>
        {agent.available ? "Visible" : "Hidden"}
      </span>
      {agent.override !== null && (
        <span className="rounded bg-muted px-1 py-0.5 text-2xs text-muted-foreground">Custom</span>
      )}
    </span>
  );
}

function CopyCode({ value, label }: { value: string; label?: string }) {
  const [copied, setCopied] = useState(false);
  const copy = () => {
    void navigator.clipboard?.writeText(value).then(() => {
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    });
  };
  return (
    <span className="inline-flex max-w-full items-center gap-1.5">
      <code className="break-all font-mono text-xs text-foreground">{value}</code>
      <button
        type="button"
        onClick={copy}
        aria-label={label ? `Copy ${label}` : "Copy value"}
        title="Copy"
        className="inline-flex size-6 shrink-0 items-center justify-center rounded text-muted-foreground outline-none transition-colors hover:bg-muted hover:text-foreground focus-visible:ring-1 focus-visible:ring-ring"
      >
        {copied ? <Check className="size-3.5 text-emerald-600 dark:text-emerald-400" /> : <Copy className="size-3.5" />}
      </button>
    </span>
  );
}

function ToggleSwitch({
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

function slugifyName(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 48);
}

/* ---------- Shared Prompt Page ---------- */

function ManagedAssistantSettings({ onOpenAgents }: { onOpenAgents: () => void }) {
  const [settings, setSettings] = useState<Awaited<ReturnType<typeof getManagedAssistant>>>();
  const [savedPrompt, setSavedPrompt] = useState("");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState<{ tone: "success" | "pending"; text: string } | null>(null);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    let mounted = true;
    void getManagedAssistant().then(
      (value) => {
        if (!mounted) return;
        setSettings(value);
        if (value.enabled) setSavedPrompt(value.prompt);
      },
      (cause: unknown) => {
        if (mounted) setError(cause instanceof Error ? cause.message : String(cause));
      },
    );
    return () => {
      mounted = false;
    };
  }, []);

  const dirty = settings?.enabled === true && settings.prompt !== savedPrompt;
  const charCount = settings?.enabled === true ? settings.prompt.length : 0;

  return (
    <section>
      <PageHeader
        title="Shared prompt"
        description="Base system prompt applied to all Guild-managed Agents and to Agents provisioned later."
        actions={
          <Button type="button" variant="outline" size="sm" onClick={onOpenAgents}>
            View agents <ArrowUpRight className="size-3.5" />
          </Button>
        }
      />

      {!settings && !error && (
        <div className="console-panel max-w-3xl p-5">
          <SkeletonForm />
        </div>
      )}

      {!settings && error && (
        <div
          role="alert"
          className="flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
        >
          <AlertCircle className="mt-0.5 size-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {settings?.enabled === false && (
        <EmptyState
          icon={ScrollText}
          title="Managed provisioning disabled"
          hint="Enable managedAgent in the installation configuration to manage a shared Guild prompt across provisioned Agents."
          className="max-w-2xl"
        />
      )}

      {settings?.enabled && (
        <div className="grid items-start gap-5 xl:grid-cols-[minmax(0,1fr)_20rem]">
          <form
            aria-label="Guild system prompt"
            className="console-panel"
            onSubmit={(event) => {
              event.preventDefault();
              if (saving || !dirty) return;
              setSaving(true);
              setError("");
              setNotice(null);
              void saveManagedAssistant(settings.prompt)
                .then(
                  (value) => {
                    setSettings(value);
                    if (!value.enabled) return;
                    setSavedPrompt(value.prompt);
                    if (value.propagation?.failed.length) {
                      const msg = `The prompt was saved, but these Agents still need the update: ${value.propagation.failed.join(", ")}. Save again to retry.`;
                      setError(msg);
                      toast.error("Partial propagation", { description: msg });
                      return;
                    }
                    const rollout = value.rollout;
                    if (rollout?.state === "rejected") {
                      setError(rollout.message);
                      toast.error("Rollout rejected", { description: rollout.message });
                    } else if (rollout?.state === "ready") {
                      const text = `Shared prompt saved for ${value.propagation?.updated ?? 1} ${
                        (value.propagation?.updated ?? 1) === 1 ? "Agent" : "Agents"
                      }. Primary revision is ready.`;
                      setNotice({ tone: "success", text });
                      toast.success("Shared prompt applied", { description: text });
                    } else {
                      const text = "Saved. kagent has not reported the new revision ready yet.";
                      setNotice({ tone: "pending", text });
                      toast.success("Shared prompt saved", { description: text });
                    }
                  },
                  (cause: unknown) => {
                    const message = cause instanceof Error ? cause.message : String(cause);
                    setError(message);
                    toast.error("Save failed", { description: message });
                  },
                )
                .finally(() => setSaving(false));
            }}
          >
            <div className="console-panel-heading flex flex-wrap items-center justify-between gap-2">
              <h2>System prompt</h2>
              <span className="text-xs font-normal tabular-nums text-muted-foreground">
                {charCount.toLocaleString()} / 32,768 characters
              </span>
            </div>
            <div className="space-y-4 p-4 sm:p-5">
              {error && (
                <div
                  role="alert"
                  className="flex items-start gap-2.5 rounded-md border border-destructive/30 bg-destructive/5 px-3.5 py-2.5 text-sm text-destructive"
                >
                  <AlertCircle className="mt-0.5 size-4 shrink-0" />
                  <span>{error}</span>
                </div>
              )}
              {notice && (
                <div
                  role="status"
                  className={`flex items-start gap-2.5 rounded-md border px-3.5 py-2.5 text-sm ${
                    notice.tone === "success"
                      ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400"
                      : "border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-400"
                  }`}
                >
                  <Check className="mt-0.5 size-4 shrink-0" />
                  <span>{notice.text}</span>
                </div>
              )}
              <fieldset disabled={saving} className="space-y-2">
                <label className="block">
                  <span className="sr-only">System prompt</span>
                  <textarea
                    className="min-h-[26rem] w-full resize-y rounded-md border border-input bg-background px-4 py-3 font-mono text-sm leading-relaxed outline-none transition-colors focus-visible:ring-1 focus-visible:ring-ring/50 disabled:opacity-50"
                    value={settings.prompt}
                    maxLength={32768}
                    required
                    onChange={(event) => {
                      setNotice(null);
                      setSettings({ ...settings, prompt: event.currentTarget.value });
                    }}
                  />
                </label>
              </fieldset>
            </div>
            <div className="console-panel-footer">
              {dirty && (
                <span className="mr-auto flex items-center gap-2 text-xs text-muted-foreground">
                  <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
                  Unsaved changes
                </span>
              )}
              {dirty && (
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  disabled={saving}
                  onClick={() => {
                    setSettings({ ...settings, prompt: savedPrompt });
                    setError("");
                    setNotice(null);
                  }}
                >
                  Reset
                </Button>
              )}
              <Button type="submit" size="sm" disabled={saving || !dirty || !settings.prompt.trim()}>
                {saving ? "Applying…" : "Apply shared prompt"}
              </Button>
            </div>
          </form>

          <aside className="console-panel">
            <h2 className="console-panel-heading">Scope and propagation</h2>
            <dl className="divide-y divide-border px-4 text-sm sm:px-5">
              <div className="py-3.5">
                <dt className="text-xs text-muted-foreground">Applies to</dt>
                <dd className="mt-1.5">
                  <OriginBadge managed />
                </dd>
              </div>
              <div className="py-3.5">
                <dt className="text-xs text-muted-foreground">Rollout behavior</dt>
                <dd className="mt-1 text-xs leading-relaxed text-muted-foreground">
                  Saving reconciles every Guild-owned AgentTemplate and triggers a new kagent revision. External Agents
                  keep their own templates.
                </dd>
              </div>
              <div className="py-3.5">
                <dt className="text-xs text-muted-foreground">Inspection</dt>
                <dd className="mt-1 text-xs leading-relaxed text-muted-foreground">
                  Open any Guild-managed Agent&apos;s Overview tab to inspect the compiled system prompt, per-turn A2A
                  template, and caller identity headers.
                </dd>
              </div>
            </dl>
          </aside>
        </div>
      )}
    </section>
  );
}

/* ---------- Agents Directory, Provision Form & Detail Shell ---------- */

function AssistantRegistry({
  detail,
  onDetailChange,
  onOpenSharedPrompt,
  onAgentTitle,
}: {
  detail: string | null;
  onDetailChange: (uid: string | null) => void;
  onOpenSharedPrompt: () => void;
  onAgentTitle?: (value: { uid: string; label: string } | null) => void;
}) {
  const [registry, setRegistry] = useState<Awaited<ReturnType<typeof getAssistantRegistry>>>();
  const [originFilter, setOriginFilter] = useState<"all" | "managed" | "external">("all");
  const [name, setName] = useState("");
  const [slugTouched, setSlugTouched] = useState(false);
  const [displayName, setDisplayName] = useState("");
  const [harness, setHarness] = useState("");
  const [modelConfig, setModelConfig] = useState(DEFAULT_MODEL_VALUE);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string>();

  const provisionOpen = detail === "new";
  const detailParts = detail && !provisionOpen ? detail.split("/") : null;
  const detailUid = detailParts?.[0] ?? null;

  useEffect(() => {
    let mounted = true;
    void getAssistantRegistry().then(
      (value) => {
        if (mounted) setRegistry(value);
      },
      (cause: unknown) => {
        if (mounted) setError(cause instanceof Error ? cause.message : String(cause));
      },
    );
    return () => {
      mounted = false;
    };
  }, []);

  useEffect(() => {
    if (!detailUid) {
      onAgentTitle?.(null);
      return;
    }
    const found = registry?.agents.find((agent) => agent.uid === detailUid);
    if (found) onAgentTitle?.({ uid: detailUid, label: found.displayName ?? found.target });
  }, [detailUid, registry, onAgentTitle]);

  const run = (work: () => Promise<void>) => {
    setPending(true);
    setError(undefined);
    void work()
      .catch((cause: unknown) => {
        const message = cause instanceof Error ? cause.message : String(cause);
        setError(message);
        toast.error("Action failed", { description: message });
      })
      .finally(() => setPending(false));
  };

  const selectAvailability = (uid: string, choice: string) =>
    run(async () => {
      const updated = await setAssistantAvailability(uid, choice === "default" ? null : choice === "true");
      setRegistry((current) =>
        current
          ? {
              ...current,
              agents: current.agents.map((entry) => (entry.uid === uid ? updated : entry)),
            }
          : current,
      );
      toast.success("Work availability updated", {
        description: `${updated.displayName ?? updated.target}: ${updated.available ? "Visible in Work" : "Hidden from Work"}`,
      });
    });

  const agents = registry?.agents ?? null;
  const managedCount = agents ? agents.filter((agent) => agent.guildProvisioned).length : 0;
  const externalCount = agents ? agents.length - managedCount : 0;

  const filteredAgents = useMemo(() => {
    if (!agents) return null;
    if (originFilter === "managed") return agents.filter((agent) => agent.guildProvisioned);
    if (originFilter === "external") return agents.filter((agent) => !agent.guildProvisioned);
    return [...agents].sort((a, b) => Number(b.guildProvisioned) - Number(a.guildProvisioned));
  }, [agents, originFilter]);

  const columns = useMemo<ColumnDef<RegisteredAssistant, unknown>[]>(
    () => [
      {
        id: "name",
        accessorFn: (row) => row.displayName ?? row.target,
        header: "Agent",
        cell: ({ row }) => {
          const agent = row.original;
          const label = agent.displayName ?? agent.target;
          return (
            <div className="flex min-w-0 items-center gap-3">
              <span
                className={`flex size-8 shrink-0 items-center justify-center rounded-md ${
                  agent.guildProvisioned ? "bg-primary/10 text-primary" : "bg-muted text-muted-foreground"
                }`}
              >
                <Bot className="size-4" />
              </span>
              <div className="min-w-0">
                <p className="truncate font-medium text-foreground">{label}</p>
                {agent.displayName && (
                  <p className="truncate font-mono text-xs text-muted-foreground">{agent.target}</p>
                )}
              </div>
            </div>
          );
        },
      },
      {
        id: "origin",
        accessorFn: (row) => (row.guildProvisioned ? "Guild-managed" : "External"),
        header: "Origin",
        cell: ({ row }) => <OriginBadge managed={row.original.guildProvisioned} />,
      },
      {
        accessorKey: "harness",
        header: "Harness",
        cell: ({ row }) => <span className="font-mono text-xs text-muted-foreground">{row.original.harness}</span>,
      },
      {
        id: "ready",
        accessorFn: (row) => (row.ready ? "Ready" : "Not ready"),
        header: "Status",
        cell: ({ row }) => <ReadyBadge ready={row.original.ready} />,
      },
      {
        id: "available",
        accessorFn: (row) => (row.available ? "Visible" : "Hidden"),
        header: "Work",
        cell: ({ row }) => <AvailabilityBadge agent={row.original} />,
      },
      {
        id: "actions",
        header: "",
        enableSorting: false,
        cell: ({ row }) => {
          const agent = row.original;
          const defaultVisible = agent.guildProvisioned || Boolean(agent.displayName);
          return (
            <div className="flex justify-end">
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    aria-label={`Actions for ${agent.displayName ?? agent.target}`}
                    className="size-8 text-muted-foreground pointer-coarse:size-10"
                    onClick={(event) => event.stopPropagation()}
                  >
                    <Ellipsis className="size-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="w-48" onClick={(event) => event.stopPropagation()}>
                  <DropdownMenuItem onSelect={() => onDetailChange(`${agent.uid}/overview`)}>
                    <SlidersHorizontal className="size-4" /> Overview
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => onDetailChange(`${agent.uid}/tools`)}>
                    <Wrench className="size-4" /> Configure tools
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => onDetailChange(`${agent.uid}/hooks`)}>
                    <Webhook className="size-4" /> Lifecycle hooks
                  </DropdownMenuItem>
                  {agent.guildProvisioned && (
                    <>
                      <DropdownMenuSeparator />
                      <DropdownMenuItem disabled={pending} onSelect={() => selectAvailability(agent.uid, "true")}>
                        <Eye className="size-4" /> Show in Work
                      </DropdownMenuItem>
                      <DropdownMenuItem disabled={pending} onSelect={() => selectAvailability(agent.uid, "false")}>
                        <EyeOff className="size-4" /> Hide from Work
                      </DropdownMenuItem>
                      {agent.override !== null && (
                        <DropdownMenuItem disabled={pending} onSelect={() => selectAvailability(agent.uid, "default")}>
                          Reset to default ({defaultVisible ? "visible" : "hidden"})
                        </DropdownMenuItem>
                      )}
                    </>
                  )}
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          );
        },
      },
    ],
    [onDetailChange, pending],
  );

  if (detail && !provisionOpen) {
    const [uid, page, server] = detail.split("/");
    const view: AgentSection = page === "tools" || page === "hooks" ? page : "overview";
    return (
      <div className="min-w-0">
        {error && (
          <div
            role="alert"
            className="mb-4 flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
          >
            <AlertCircle className="mt-0.5 size-4 shrink-0" />
            <span>{error}</span>
          </div>
        )}
        <AssistantDetails
          key={uid}
          uid={uid!}
          availability={registry?.agents.find((agent) => agent.uid === uid)}
          pendingAvailability={pending}
          onAvailability={(value) => selectAvailability(uid!, value)}
          view={view}
          server={server ?? null}
          onOpenTools={(nextServer) => onDetailChange(nextServer ? `${uid}/tools/${nextServer}` : `${uid}/tools`)}
          onSectionChange={(section) => onDetailChange(`${uid}/${section}`)}
          onOpenSharedPrompt={onOpenSharedPrompt}
          onAgentLabel={(label) => onAgentTitle?.({ uid: uid!, label })}
          onRename={(nextDisplayName) =>
            setRegistry((current) =>
              current
                ? {
                    ...current,
                    agents: current.agents.map((agent) =>
                      agent.uid === uid
                        ? {
                            ...agent,
                            displayName: nextDisplayName,
                            available: agent.override ?? (agent.guildProvisioned || Boolean(nextDisplayName)),
                          }
                        : agent,
                    ),
                  }
                : current,
            )
          }
        />
      </div>
    );
  }

  if (provisionOpen) {
    return (
      <section>
        <PageHeader
          title="Provision agent"
          description="Create a Guild-managed AgentTemplate and kagent Agent using an installed harness and model configuration."
        />
        {!registry && !error && (
          <div className="console-panel max-w-2xl p-5">
            <SkeletonForm />
          </div>
        )}
        {registry && (
          <form
            className="console-panel max-w-2xl"
            onSubmit={(event) => {
              event.preventDefault();
              run(async () => {
                const chosenModel = modelConfig === DEFAULT_MODEL_VALUE ? undefined : modelConfig;
                const created = await provisionAssistant(name.trim(), harness, chosenModel, displayName.trim());
                const next = await getAssistantRegistry();
                setRegistry(next);
                const agent = next.agents.find(({ target }) => target === created.target);
                toast.success("Agent provisioned", { description: displayName.trim() || created.target });
                setName("");
                setDisplayName("");
                setSlugTouched(false);
                setHarness("");
                setModelConfig(DEFAULT_MODEL_VALUE);
                onDetailChange(agent?.uid ?? null);
              });
            }}
          >
            <h2 className="console-panel-heading">Agent configuration</h2>
            <fieldset disabled={pending} className="space-y-5 p-4 sm:p-5">
              <div className="grid gap-4 sm:grid-cols-2">
                <Field label="Display name" hint="Shown to members in Work and Control Center.">
                  <Input
                    required
                    maxLength={80}
                    placeholder="e.g. Support Analyst"
                    value={displayName}
                    onChange={(event) => {
                      const nextDisplay = event.currentTarget.value;
                      setDisplayName(nextDisplay);
                      if (!slugTouched) setName(slugifyName(nextDisplay));
                    }}
                  />
                </Field>
                <Field label="kagent slug" hint="Lowercase letters, numbers, and hyphens only.">
                  <Input
                    required
                    pattern="[a-z0-9]+(-[a-z0-9]+)*"
                    placeholder="e.g. support-analyst"
                    className="font-mono"
                    value={name}
                    onChange={(event) => {
                      setSlugTouched(true);
                      setName(event.currentTarget.value);
                    }}
                  />
                </Field>
              </div>
              <div className="grid gap-4 border-t border-border pt-5 sm:grid-cols-2">
                <Field label="Harness" hint="Installed runtime harness in the kagent namespace.">
                  <Select value={harness} onValueChange={setHarness} required>
                    <SelectTrigger>
                      <SelectValue placeholder="Select a harness" />
                    </SelectTrigger>
                    <SelectContent>
                      {registry.harnesses.map((item) => (
                        <SelectItem key={item} value={item}>
                          {item}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </Field>
                <Field label="Model configuration" hint="Model routing profile for this Agent.">
                  <Select value={modelConfig} onValueChange={setModelConfig}>
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={DEFAULT_MODEL_VALUE}>
                        Default{registry.defaultModelConfig ? ` (${registry.defaultModelConfig})` : ""}
                      </SelectItem>
                      {registry.modelConfigs
                        .filter((item) => item !== registry.defaultModelConfig)
                        .map((item) => (
                          <SelectItem key={item} value={item}>
                            {item}
                          </SelectItem>
                        ))}
                    </SelectContent>
                  </Select>
                </Field>
              </div>
              {error && (
                <div
                  role="alert"
                  className="flex items-start gap-2.5 rounded-md border border-destructive/30 bg-destructive/5 px-3.5 py-2.5 text-sm text-destructive"
                >
                  <AlertCircle className="mt-0.5 size-4 shrink-0" />
                  <span>{error}</span>
                </div>
              )}
            </fieldset>
            <div className="console-panel-footer">
              <Button type="button" variant="ghost" disabled={pending} onClick={() => onDetailChange(null)}>
                Cancel
              </Button>
              <Button type="submit" disabled={pending || !displayName.trim() || !name.trim() || !harness}>
                {pending ? "Provisioning…" : "Provision agent"}
              </Button>
            </div>
          </form>
        )}
      </section>
    );
  }

  return (
    <section>
      <PageHeader
        title="Agents"
        description="Manage hosted Agents, provision new Guild-managed Agents, and control which Agents appear in Work."
        actions={
          registry ? (
            <Button type="button" size="sm" onClick={() => onDetailChange("new")}>
              <Plus className="size-3.5" /> Provision agent
            </Button>
          ) : undefined
        }
      />
      {error && (
        <div
          role="alert"
          className="mb-4 flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
        >
          <AlertCircle className="mt-0.5 size-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}
      <DataTable
        columns={columns}
        className="console-agents-table"
        data={filteredAgents}
        search={(agent) =>
          `${agent.displayName ?? ""} ${agent.target} ${agent.harness} ${agent.guildProvisioned ? "guild-managed" : "external"} ${agent.ready ? "ready" : "not ready"} ${agent.available ? "visible" : "hidden"}`
        }
        searchPlaceholder="Search by name, slug, or harness…"
        onRowClick={(agent) => onDetailChange(agent.uid)}
        toolbarActions={
          agents !== null && (
            <div
              role="group"
              aria-label="Filter agents by origin"
              className="inline-flex items-center rounded-md border border-border bg-background p-0.5"
            >
              {(
                [
                  ["all", `All (${agents.length})`],
                  ["managed", `Guild-managed (${managedCount})`],
                  ["external", `External (${externalCount})`],
                ] as const
              ).map(([value, label]) => (
                <button
                  key={value}
                  type="button"
                  aria-pressed={originFilter === value}
                  onClick={() => setOriginFilter(value)}
                  className={`rounded-sm px-2.5 py-1 text-xs font-medium tabular-nums transition-colors ${
                    originFilter === value
                      ? "bg-primary text-primary-foreground"
                      : "text-muted-foreground hover:text-foreground"
                  }`}
                >
                  {label}
                </button>
              ))}
            </div>
          )
        }
        empty={
          originFilter !== "all" && (agents?.length ?? 0) > 0 ? (
            <EmptyState
              icon={Bot}
              title={`No ${originFilter === "managed" ? "Guild-managed" : "external"} agents`}
              hint="Switch to All to see every registered agent."
              action={
                <Button type="button" size="sm" variant="outline" onClick={() => setOriginFilter("all")}>
                  Show all agents
                </Button>
              }
            />
          ) : (
            <EmptyState
              icon={Bot}
              title="No agents registered"
              hint="Provision a Guild-managed agent or register agents in the configured kagent namespace."
              action={
                registry ? (
                  <Button type="button" size="sm" onClick={() => onDetailChange("new")}>
                    <Plus className="size-3.5" /> Provision agent
                  </Button>
                ) : undefined
              }
            />
          )
        }
      />
    </section>
  );
}

/* ---------- Agent Detail Page (Unified Shell + Overview + Hooks) ---------- */

function AssistantDetails({
  uid,
  view,
  server,
  onOpenTools,
  onSectionChange,
  onOpenSharedPrompt,
  onAgentLabel,
  availability,
  pendingAvailability,
  onAvailability,
  onRename,
}: {
  availability?: RegisteredAssistant;
  pendingAvailability: boolean;
  onAvailability: (value: string) => void;
  view: AgentSection;
  server: string | null;
  onOpenTools: (server?: string) => void;
  onSectionChange: (view: AgentSection) => void;
  onOpenSharedPrompt: () => void;
  onAgentLabel: (label: string) => void;
  uid: string;
  onRename: (name: string | null) => void;
}) {
  const [agent, setAgent] = useState<Awaited<ReturnType<typeof inspectAssistant>>>();
  const [error, setError] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [renaming, setRenaming] = useState(false);
  const [conditionsOpen, setConditionsOpen] = useState(false);
  const [promptTab, setPromptTab] = useState<"system" | "turn" | "identity">("system");
  const [promptCopied, setPromptCopied] = useState(false);

  useEffect(() => {
    let mounted = true;
    void inspectAssistant(uid).then(
      (value) => {
        if (!mounted) return;
        setAgent(value);
        setDisplayName(value.displayName ?? "");
        onAgentLabel(value.displayName ?? value.target);
      },
      (cause: unknown) => {
        if (mounted) setError(cause instanceof Error ? cause.message : String(cause));
      },
    );
    return () => {
      mounted = false;
    };
  }, [uid]);

  const headerName =
    agent?.displayName ?? agent?.target ?? availability?.displayName ?? availability?.target ?? "Agent";
  const headerReady = agent?.ready ?? availability?.ready;
  const headerManaged = agent?.guildProvisioned ?? availability?.guildProvisioned;
  const headerTarget = agent?.target ?? availability?.target;
  const headerHarness = agent?.harness ?? availability?.harness;
  const headerAvailable = availability?.available ?? agent?.available;

  const toolSummary = agent ? countAttachedTools(agent) : undefined;
  const hooksCount = agent?.hooks
    ? {
        enabled: Number(agent.hooks.firstPrompt) + Number(agent.hooks.successfulTurn),
        total: 2,
      }
    : null;

  const activePromptContent = useMemo(() => {
    if (!agent) return null;
    if (promptTab === "system") return agent.systemPrompt;
    if (promptTab === "turn") return agent.turnTemplate?.parts ?? null;
    if (promptTab === "identity" && agent.turnTemplate) {
      return (
        agent.turnTemplate.memberHeader +
        (agent.turnTemplate.delegatedAuthorization ? "\nAuthorization: Bearer {{delegatedMemberToken}}" : "")
      );
    }
    return null;
  }, [agent, promptTab]);

  const copyActivePrompt = () => {
    if (!activePromptContent) return;
    void navigator.clipboard?.writeText(activePromptContent).then(() => {
      setPromptCopied(true);
      window.setTimeout(() => setPromptCopied(false), 1500);
    });
  };

  const revisionMismatch = agent?.revision && agent?.desiredRevision && agent.revision !== agent.desiredRevision;

  return (
    <section className="min-w-0">
      <PageHeader
        title={
          <span className="flex flex-wrap items-center gap-2">
            <span className="truncate">{headerName}</span>
            {headerReady !== undefined && <ReadyBadge ready={headerReady} />}
            {headerManaged !== undefined && <OriginBadge managed={headerManaged} />}
          </span>
        }
        description={
          headerTarget ? (
            <span className="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground">
              <code className="font-mono">{headerTarget}</code>
              {headerHarness && (
                <>
                  <span aria-hidden="true">·</span>
                  <span className="font-mono">{headerHarness}</span>
                </>
              )}
              {headerAvailable !== undefined && (
                <>
                  <span aria-hidden="true">·</span>
                  <span>{headerAvailable ? "Visible in Work" : "Hidden from Work"}</span>
                </>
              )}
            </span>
          ) : undefined
        }
        tabs={
          <AssistantTabs view={view} onChange={onSectionChange} toolSummary={toolSummary} hooksCount={hooksCount} />
        }
      />

      {error && (
        <div
          role="alert"
          className="mb-4 flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
        >
          <AlertCircle className="mt-0.5 size-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {!agent && !error && (
        <div className="grid gap-5 xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
          <div className="console-panel space-y-4 p-5">
            <Skeleton className="h-4 w-32" />
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-full" />
            <div className="grid grid-cols-2 gap-4 pt-2">
              <Skeleton className="h-10 w-full" />
              <Skeleton className="h-10 w-full" />
            </div>
          </div>
          <div className="console-panel space-y-4 p-5">
            <Skeleton className="h-4 w-24" />
            <div className="grid grid-cols-2 gap-4">
              <Skeleton className="h-10 w-full" />
              <Skeleton className="h-10 w-full" />
              <Skeleton className="h-10 w-full" />
              <Skeleton className="h-10 w-full" />
            </div>
          </div>
        </div>
      )}

      {agent && view === "tools" && (
        <AssistantTools agent={agent} server={server} onOpenServer={onOpenTools} onSaved={setAgent} />
      )}

      {agent &&
        view === "hooks" &&
        (agent.hooks ? (
          <AgentHookSettings agent={agent} hooks={agent.hooks} onSaved={setAgent} />
        ) : (
          <EmptyState
            icon={Webhook}
            title="Lifecycle hooks unavailable"
            hint={
              agent.guildProvisioned
                ? "This harness does not expose configurable lifecycle hooks."
                : "Lifecycle hooks for external agents are managed in kagent."
            }
            className="max-w-2xl"
          />
        ))}

      {agent && view === "overview" && (
        <div className="space-y-5">
          <div className="grid items-start gap-5 xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
            {/* Configuration panel */}
            <section className="console-panel">
              <h2 className="console-panel-heading">Configuration</h2>

              {agent.guildProvisioned ? (
                <form
                  className="p-4 sm:p-5"
                  onSubmit={(event) => {
                    event.preventDefault();
                    setRenaming(true);
                    setError("");
                    void setAssistantDisplayName(uid, displayName.trim() || null)
                      .then((updated) => {
                        const nextName = updated.displayName;
                        setDisplayName(nextName ?? "");
                        setAgent((current) => (current ? { ...current, displayName: nextName } : current));
                        onRename(nextName);
                        onAgentLabel(nextName ?? agent.target);
                        toast.success("Display name saved", { description: nextName ?? agent.target });
                      })
                      .catch((cause: unknown) => {
                        const message = cause instanceof Error ? cause.message : String(cause);
                        setError(message);
                        toast.error("Could not save display name", { description: message });
                      })
                      .finally(() => setRenaming(false));
                  }}
                >
                  <Field
                    label="Display name"
                    hint="Shown to members in Work and Control Center. Leave blank to fall back to the kagent slug."
                  >
                    <div className="flex flex-wrap items-center gap-2">
                      <Input
                        className="min-w-0 flex-1"
                        maxLength={80}
                        placeholder={agent.target}
                        value={displayName}
                        disabled={renaming}
                        onChange={(event) => setDisplayName(event.currentTarget.value)}
                      />
                      <Button
                        type="submit"
                        size="sm"
                        className="h-9 px-3.5"
                        disabled={renaming || displayName.trim() === (agent.displayName ?? "")}
                      >
                        {renaming ? "Saving…" : "Save"}
                      </Button>
                    </div>
                  </Field>
                </form>
              ) : (
                <div className="space-y-1 p-4 sm:p-5">
                  <p className="text-sm font-medium">External registry Agent</p>
                  <p className="text-xs text-muted-foreground">
                    Display metadata, visibility, tools, and hooks for external Agents are managed in kagent.
                  </p>
                </div>
              )}

              {availability && agent.guildProvisioned && (
                <div className="flex flex-wrap items-center justify-between gap-4 border-t border-border p-4 sm:p-5">
                  <div className="min-w-0 flex-1">
                    <p className="text-sm font-medium">Work availability</p>
                    <p className="mt-0.5 text-xs text-muted-foreground">
                      Controls whether organization members can pick this agent in Work.
                    </p>
                  </div>
                  <Select
                    disabled={pendingAvailability}
                    value={availability.override === null ? "default" : String(availability.override)}
                    onValueChange={onAvailability}
                  >
                    <SelectTrigger aria-label="Work availability" className="w-48">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="default">Default (Visible)</SelectItem>
                      <SelectItem value="true">Visible in Work</SelectItem>
                      <SelectItem value="false">Hidden from Work</SelectItem>
                    </SelectContent>
                  </Select>
                </div>
              )}

              <dl className="console-facts border-t border-border">
                <div className="min-w-0">
                  <dt className="text-xs">kagent slug</dt>
                  <dd>
                    <CopyCode value={agent.target} label="kagent slug" />
                  </dd>
                </div>
                <div className="min-w-0">
                  <dt className="text-xs">Harness</dt>
                  <dd className="font-mono text-xs">{agent.harness}</dd>
                </div>
                <div className="min-w-0">
                  <dt className="text-xs">Agent template</dt>
                  <dd className={agent.templateName ? "font-mono text-xs" : "text-sm"}>
                    {agent.templateName ?? "Inline"}
                  </dd>
                </div>
                <div className="min-w-0">
                  <dt className="text-xs">Model configuration</dt>
                  <dd className={agent.modelConfig?.name ? "font-mono text-xs" : "text-sm"}>
                    {agent.modelConfig?.name ?? "Harness default"}
                  </dd>
                </div>
              </dl>
            </section>

            {/* Runtime panel */}
            <section className="console-panel">
              <div className="console-panel-heading flex items-center justify-between gap-2">
                <h2>Runtime</h2>
                <ReadyBadge ready={agent.ready} />
              </div>
              <dl className="console-facts">
                <div className="min-w-0">
                  <dt className="text-xs">Active revision</dt>
                  <dd className="font-mono text-xs">{agent.revision ?? "Pending"}</dd>
                </div>
                <div className="min-w-0">
                  <dt className="text-xs">Desired revision</dt>
                  <dd className="flex flex-wrap items-center gap-1.5 font-mono text-xs">
                    <span>{agent.desiredRevision ?? "Pending"}</span>
                    {revisionMismatch && (
                      <Badge
                        variant="outline"
                        className="border-amber-500/30 bg-amber-500/10 font-sans text-2xs text-amber-700 dark:text-amber-400"
                      >
                        Rolling out
                      </Badge>
                    )}
                  </dd>
                </div>
                <div className="min-w-0 sm:col-span-2">
                  <dt className="text-xs">Egress policies</dt>
                  <dd className="mt-1.5">
                    {agent.egressPolicies.length > 0 ? (
                      <div className="flex flex-wrap gap-1.5">
                        {agent.egressPolicies.map((policy) => (
                          <Badge key={policy} variant="secondary" className="font-mono text-2xs font-normal">
                            {policy}
                          </Badge>
                        ))}
                      </div>
                    ) : (
                      <span className="text-sm font-normal text-muted-foreground">None</span>
                    )}
                  </dd>
                </div>
                <div className="min-w-0 sm:col-span-2">
                  <dt className="text-xs">Resource UID</dt>
                  <dd>
                    <CopyCode value={agent.uid} label="resource UID" />
                  </dd>
                </div>
              </dl>

              {agent.conditions.length > 0 && (
                <div className="border-t border-border">
                  <button
                    type="button"
                    aria-expanded={conditionsOpen}
                    onClick={() => setConditionsOpen((open) => !open)}
                    className="flex w-full items-center justify-between gap-2 px-4 py-3 text-left text-sm font-medium outline-none transition-colors hover:bg-muted/40 focus-visible:ring-1 focus-visible:ring-inset focus-visible:ring-ring sm:px-5"
                  >
                    <span className="flex items-center gap-2">
                      <span>kagent conditions</span>
                      <span className="rounded-full bg-muted px-1.5 py-0.5 text-2xs tabular-nums text-muted-foreground">
                        {agent.conditions.length}
                      </span>
                    </span>
                    {conditionsOpen ? (
                      <ChevronDown className="size-4 text-muted-foreground" />
                    ) : (
                      <ChevronRight className="size-4 text-muted-foreground" />
                    )}
                  </button>
                  {conditionsOpen && (
                    <ul className="divide-y divide-border/60 border-t border-border">
                      {agent.conditions.map((condition) => {
                        const healthy = condition.status === "True";
                        return (
                          <li key={condition.type} className="space-y-1 px-4 py-3 text-xs sm:px-5">
                            <div className="flex flex-wrap items-center justify-between gap-2">
                              <span className="font-mono font-medium text-foreground">{condition.type}</span>
                              <span
                                className={`rounded-full px-1.5 py-0.5 text-2xs font-medium ${
                                  healthy
                                    ? "bg-emerald-500/10 text-emerald-700 dark:text-emerald-400"
                                    : "bg-amber-500/10 text-amber-700 dark:text-amber-400"
                                }`}
                              >
                                {condition.status}
                              </span>
                            </div>
                            <p className="text-muted-foreground">
                              {condition.reason}
                              {condition.message ? `: ${condition.message}` : ""}
                            </p>
                          </li>
                        );
                      })}
                    </ul>
                  )}
                </div>
              )}
            </section>
          </div>

          {/* Prompt and request context */}
          {agent.guildProvisioned && (
            <section className="console-panel">
              <div className="console-panel-heading flex flex-wrap items-start justify-between gap-3">
                <div className="min-w-0">
                  <h2>Prompt and request context</h2>
                  <p className="mt-0.5 max-w-2xl text-xs font-normal text-muted-foreground">
                    Compiled from the shared Guild prompt on the AgentTemplate. Guild adds thread context and caller
                    identity headers to each A2A turn.
                  </p>
                </div>
                <Button type="button" size="sm" variant="outline" onClick={onOpenSharedPrompt}>
                  Edit shared prompt <ArrowUpRight className="size-3.5" />
                </Button>
              </div>

              <div className="console-toolbar justify-between bg-muted/20">
                <div
                  role="tablist"
                  aria-label="Prompt and request artifacts"
                  className="inline-flex flex-wrap items-center rounded-md border border-border bg-background p-0.5"
                >
                  {(
                    [
                      ["system", agent.ready ? "System prompt" : "Configured prompt"],
                      ...(agent.turnTemplate
                        ? ([
                            ["turn", "A2A turn template"],
                            ["identity", "Caller identity"],
                          ] as const)
                        : []),
                    ] as const
                  ).map(([id, label]) => (
                    <button
                      key={id}
                      type="button"
                      role="tab"
                      aria-selected={promptTab === id}
                      onClick={() => setPromptTab(id)}
                      className={`rounded-sm px-2.5 py-1 text-xs font-medium transition-colors ${
                        promptTab === id
                          ? "bg-primary text-primary-foreground"
                          : "text-muted-foreground hover:text-foreground"
                      }`}
                    >
                      {label}
                    </button>
                  ))}
                </div>
                {activePromptContent && (
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    className="h-8 gap-1.5 text-xs"
                    onClick={copyActivePrompt}
                  >
                    {promptCopied ? (
                      <>
                        <Check className="size-3.5 text-emerald-600 dark:text-emerald-400" /> Copied
                      </>
                    ) : (
                      <>
                        <Copy className="size-3.5" /> Copy
                      </>
                    )}
                  </Button>
                )}
              </div>

              <div className="space-y-3 p-4 sm:p-5">
                {promptTab === "system" && !agent.ready && (
                  <p className="rounded-md border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-400">
                    Waiting for kagent to report a ready revision. Showing the configured system prompt.
                  </p>
                )}
                {promptTab === "turn" && (
                  <p className="text-xs text-muted-foreground">
                    Guild fills these placeholders for each turn in the order shown below. Attached images are sent as
                    binary parts.
                  </p>
                )}
                {promptTab === "identity" && (
                  <p className="text-xs text-muted-foreground">
                    Guild authenticates requests at the shared Agent Gateway with the member&apos;s signed OIDC ID
                    token.
                  </p>
                )}
                {activePromptContent !== null ? (
                  <pre className="max-h-[26rem] overflow-y-auto whitespace-pre-wrap rounded-md border border-border bg-muted/40 p-4 font-mono text-xs leading-relaxed text-foreground [overflow-wrap:anywhere]">
                    {activePromptContent}
                  </pre>
                ) : (
                  <p className="text-sm text-muted-foreground">The rendered system prompt is unavailable.</p>
                )}
              </div>
            </section>
          )}
        </div>
      )}
    </section>
  );
}

/* ---------- Lifecycle Hooks Tab ---------- */

function AgentHookSettings({
  agent,
  hooks,
  onSaved,
}: {
  agent: Awaited<ReturnType<typeof inspectAssistant>>;
  hooks: NonNullable<Awaited<ReturnType<typeof inspectAssistant>>["hooks"]>;
  onSaved: (agent: Awaited<ReturnType<typeof inspectAssistant>>) => void;
}) {
  const [draft, setDraft] = useState(hooks);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    setDraft(hooks);
  }, [hooks.firstPrompt, hooks.successfulTurn]);

  const changed = draft.firstPrompt !== hooks.firstPrompt || draft.successfulTurn !== hooks.successfulTurn;

  const items = [
    {
      id: "firstPrompt" as const,
      event: "first_prompt",
      label: "First prompt",
      description: "Runs when a new session receives its first member prompt.",
    },
    {
      id: "successfulTurn" as const,
      event: "successful_turn",
      label: "Successful turn",
      description: "Runs after a turn completes successfully.",
    },
  ];

  return (
    <form
      className="console-panel max-w-3xl"
      onSubmit={(event) => {
        event.preventDefault();
        if (!changed || saving) return;
        setSaving(true);
        setError("");
        void setAssistantHooks(agent.uid, draft)
          .then((updated) => {
            onSaved(updated);
            toast.success("Lifecycle hooks saved", { description: agent.displayName ?? agent.target });
          })
          .catch((cause: unknown) => {
            const message = cause instanceof Error ? cause.message : String(cause);
            setError(message);
            toast.error("Could not save hooks", { description: message });
          })
          .finally(() => setSaving(false));
      }}
    >
      <div className="console-panel-heading">
        <h2>Lifecycle hooks</h2>
        <p className="mt-0.5 text-xs font-normal text-muted-foreground">
          Choose which session lifecycle events invoke lifecycle hooks for this agent.
        </p>
      </div>
      <fieldset disabled={saving} className="divide-y divide-border">
        {items.map(({ id, event, label, description }) => (
          <div key={id} className="flex items-start justify-between gap-4 px-4 py-4 sm:px-5">
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-sm font-medium text-foreground">{label}</span>
                <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-2xs text-muted-foreground">{event}</code>
              </div>
              <p className="mt-1 max-w-xl text-xs text-muted-foreground">{description}</p>
            </div>
            <ToggleSwitch
              checked={draft[id]}
              disabled={saving}
              label={label}
              onChange={(checked) => setDraft((previous) => ({ ...previous, [id]: checked }))}
            />
          </div>
        ))}
      </fieldset>
      <div className="console-panel-footer">
        {error ? (
          <p role="alert" className="mr-auto text-sm text-destructive">
            {error}
          </p>
        ) : changed ? (
          <span className="mr-auto flex items-center gap-2 text-xs text-muted-foreground">
            <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />
            Unsaved changes
          </span>
        ) : null}
        {changed && (
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={saving}
            onClick={() => {
              setDraft(hooks);
              setError("");
            }}
          >
            Reset
          </Button>
        )}
        <Button type="submit" size="sm" disabled={!changed || saving}>
          {saving ? "Saving…" : "Save hooks"}
        </Button>
      </div>
    </form>
  );
}
