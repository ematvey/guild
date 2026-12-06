import { useEffect, useState } from "react";
import { ChevronDown, ChevronRight, Plug, Plus } from "lucide-react";
import { DataTable } from "@guild/ui/components/data-table";
import type { ColumnDef } from "@tanstack/react-table";
import { PageHeader } from "../../desktop/src/components/page-header";
import { Button } from "@guild/ui/components/button";
import { getAssistantRegistry, getManagedAssistant, inspectAssistant, provisionAssistant, saveManagedAssistant, setAssistantAvailability, setAssistantDisplayName } from "../../desktop/src/lib/api/settings";
import { AssistantTools } from "./AssistantTools";
import UsageSection from "./settings/UsageSection";
import UsersSection from "./settings/UsersSection";
import TeamsSection from "./settings/TeamsSection";
import RegistrySection from "./settings/RegistrySection";
import type { ChatRoute } from "../../desktop/src/views/thread/route";
import type { PushRoute } from "../../desktop/src/views/thread/hooks/use-thread-route";

export function ControlSettings({ route, pushRoute }: { route: ChatRoute; pushRoute: PushRoute }) {
  const detail = route.settingsDetail;
  const onDetailChange = (settingsDetail: string | null) => pushRoute({ tab: "settings", settingsDetail,
    ...(route.settingsSection === "kagent-registry" ? { settingsSection: "guild-agents" } : {}),
  });
  return (
    <div className="min-h-0 min-w-0 flex-1 overflow-y-auto">
      <div className="console-content">
        <SettingsBody
          section={route.settingsSection}
          detail={detail}
          onDetailChange={onDetailChange}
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
  usage,
  onUsageChange,
}: {
  section: string | null;
  detail: string | null;
  onDetailChange: (detail: string | null) => void;
  usage: ChatRoute["usage"];
  onUsageChange: (usage: ChatRoute["usage"]) => void;
}) {
  switch (section) {
    case "usage":
      return (
        <UsageSection detail={detail} onDetailChange={onDetailChange} usage={usage} onUsageChange={onUsageChange} />
      );
    case "managed-assistant":
      return <ManagedAssistantSettings />;
    case "guild-agents":
    case "kagent-registry":
      return <AssistantRegistry detail={detail} onDetailChange={onDetailChange} />;
    case "users":
      return <UsersSection detail={detail} onDetailChange={onDetailChange} />;
    case "teams":
      return <TeamsSection detail={detail} onDetailChange={onDetailChange} />;
    case "registry":
      return <RegistrySection detail={detail} onDetailChange={onDetailChange} />;
    default:
      return null;
  }
}

function ManagedAssistantSettings() {
  const [settings, setSettings] = useState<Awaited<ReturnType<typeof getManagedAssistant>>>();
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [saving, setSaving] = useState(false);
  useEffect(() => {
    let mounted = true;
    void getManagedAssistant().then(
      (value) => { if (mounted) setSettings(value); },
      (cause: unknown) => { if (mounted) setError(String(cause)); },
    );
    return () => { mounted = false; };
  }, []);
  return (
    <section>
      <PageHeader title="Shared Guild prompt" description="Applies to all Guild-managed Agents and to Agents you provision later." />
      <div className="max-w-5xl">
        <section aria-label="Guild system prompt" className="console-panel">
          <h2 className="console-panel-heading">System prompt</h2>
          <div className="space-y-3 p-4 sm:p-5">
            {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
            {notice && <p role="status" className="text-sm">{notice}</p>}
            {!settings && !error && <p role="status">Loading Assistant settings…</p>}
            {settings?.enabled === false && <p>Managed provisioning is disabled for this installation.</p>}
            {settings?.enabled && (
              <form className="space-y-4" onSubmit={(event) => {
                event.preventDefault();
                if (saving) return;
                setSaving(true);
                setError("");
                setNotice("");
                void saveManagedAssistant(settings.prompt).then(
                  (value) => {
                    setSettings(value);
                    if (!value.enabled) return;
                    if (value.propagation?.failed.length) {
                      setError(`The prompt was saved. These Agents still need the update: ${value.propagation.failed.join(", ")}. Save again to retry.`);
                      return;
                    }
                    const rollout = value.rollout;
                    if (rollout?.state === "rejected") {
                      setError(rollout.message);
                    } else {
                      setNotice(rollout?.state === "ready"
                        ? `Shared prompt saved for ${value.propagation?.updated ?? 1} Agents. The primary revision is ready.`
                        : "Saved. kagent has not reported the new revision ready yet.");
                    }
                  },
                  (cause: unknown) => setError(cause instanceof Error ? cause.message : String(cause)),
                ).finally(() => setSaving(false));
              }}>
                <fieldset disabled={saving} className="space-y-4">
                  <label className="grid gap-1 text-sm">
                    <span className="sr-only">System prompt</span>
                    <textarea className="min-h-80 w-full resize-y rounded-md border border-input bg-background px-3 py-2 leading-relaxed" value={settings.prompt}
                      maxLength={32768} required
                      onChange={(event) => setSettings({ ...settings, prompt: event.currentTarget.value })} />
                  </label>
                  <div className="flex justify-end pt-3">
                    <Button type="submit">{saving ? "Saving…" : "Apply shared prompt"}</Button>
                  </div>
                </fieldset>
              </form>
            )}
          </div>
        </section>
      </div>
    </section>
  );
}

function AssistantRegistry({ detail, onDetailChange }: {
  detail: string | null;
  onDetailChange: (uid: string | null) => void;
}) {
  const [registry, setRegistry] = useState<Awaited<ReturnType<typeof getAssistantRegistry>>>();
  const [name, setName] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [provisionOpen, setProvisionOpen] = useState(false);
  const [harness, setHarness] = useState("");
  const [modelConfig, setModelConfig] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string>();
  useEffect(() => {
    let mounted = true;
    void getAssistantRegistry().then(
      (value) => { if (mounted) setRegistry(value); },
      (cause: unknown) => { if (mounted) setError(String(cause)); },
    );
    return () => { mounted = false; };
  }, []);

  const run = (work: () => Promise<void>) => {
    setPending(true);
    setError(undefined);
    void work().catch((cause: unknown) => setError(String(cause))).finally(() => setPending(false));
  };

  const section = "guild-agents";
  const title = "Agents";
  const agents = registry?.agents;
  const columns: ColumnDef<NonNullable<typeof agents>[number]>[] = [
    {
      id: "agent",
      accessorFn: (agent) => agent.displayName ?? agent.target,
      header: "Agent",
      cell: ({ row: { original: agent } }) => (
        <div>
          <a href={`/control/settings/${section}/${agent.uid}`} onClick={(event) => {
            if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
            event.preventDefault();
            onDetailChange(agent.uid);
          }} className="block font-medium text-primary [overflow-wrap:anywhere] hover:underline">{agent.displayName ?? agent.target}</a>
          {agent.displayName && <p className="mt-0.5 text-xs text-muted-foreground [overflow-wrap:anywhere]">{agent.target}</p>}
          <p className="mt-1 text-xs text-muted-foreground [overflow-wrap:anywhere] lg:hidden">
            {agent.harness} · {agent.ready ? "Ready" : "Not ready"}
          </p>
        </div>
      ),
    },
    { accessorKey: "harness", header: "Harness", cell: ({ row }) => <span className="break-all">{row.original.harness}</span> },
    {
      accessorKey: "ready",
      header: "Status",
      cell: ({ row }) => <span className="whitespace-nowrap">{row.original.ready ? "Ready" : "Not ready"}</span>,
    },
    {
      id: "availability",
      header: "Availability",
      enableSorting: false,
      cell: ({ row: { original: agent } }) => (
        <select aria-label={`Availability of ${agent.target}`} className="w-28 max-w-full rounded-md border border-input bg-background px-1.5 py-1 text-sm sm:w-auto sm:px-2.5"
          disabled={pending} value={agent.override === null ? "default" : String(agent.override)}
          onChange={(event) => {
            const choice = event.currentTarget.value;
            run(async () => {
              const updated = await setAssistantAvailability(agent.uid, choice === "default" ? null : choice === "true");
              setRegistry((current) => current && ({
                ...current,
                agents: current.agents.map((entry) => entry.uid === updated.uid ? updated : entry),
              }));
            });
          }}>
          <option value="default">Default · {agent.guildProvisioned || agent.displayName ? "on" : "off"}</option>
          <option value="true">Available</option>
          <option value="false">Hidden</option>
        </select>
      ),
    },
  ];

  if (detail) {
    const [uid, page, server] = detail.split("/");
    const toolRoute = page === "tools" ? { server: server ?? null } : null;
    return <AssistantDetails key={uid} uid={uid!} listTitle={title}
      toolRoute={toolRoute} onOpenTools={(server) => onDetailChange(server ? `${uid}/tools/${server}` : `${uid}/tools`)}
      onClose={() => onDetailChange(toolRoute ? uid! : null)}
      onRename={(displayName) => setRegistry((current) => current && ({
        ...current, agents: current.agents.map((agent) => agent.uid === uid ? { ...agent, displayName, available: agent.override ?? (agent.guildProvisioned || !!displayName) } : agent),
      }))} />;
  }

  return (
    <section>
      <PageHeader
        title={title}
        actions={registry ? <Button type="button" size="sm"
          aria-expanded={provisionOpen} aria-controls="guild-provision-agent"
          onClick={() => setProvisionOpen((open) => !open)}>
          {provisionOpen ? <ChevronDown /> : <Plus />} Provision Agent
        </Button> : undefined}
      />
      {error && <p role="alert" className="mb-3 text-sm text-destructive">{error}</p>}
      {registry && (
        <form id="guild-provision-agent" hidden={!provisionOpen} className="mb-4 space-y-3 rounded-md border border-border bg-card p-4 sm:p-5" onSubmit={(event) => {
          event.preventDefault();
          run(async () => {
            const created = await provisionAssistant(name, harness, modelConfig || undefined, displayName);
            const next = await getAssistantRegistry();
            setRegistry(next);
            const agent = next.agents.find(({ target }) => target === created.target);
            if (agent) onDetailChange(agent.uid);
            setName("");
            setDisplayName("");
            setProvisionOpen(false);
          });
        }}>
          <h3 className="text-sm font-semibold">New Guild Agent</h3>
          <fieldset className="grid min-w-0 gap-3 sm:grid-cols-2" disabled={pending}>
            <label className="grid gap-1 text-sm">
              Guild name
              <input className="rounded-md border border-input bg-background p-2" required maxLength={80}
                value={displayName} onChange={(event) => setDisplayName(event.currentTarget.value)} />
            </label>
            <label className="grid gap-1 text-sm">
              kagent slug
              <input className="rounded-md border border-input bg-background p-2" required pattern="[a-z0-9]+(-[a-z0-9]+)*"
                value={name} onChange={(event) => setName(event.currentTarget.value)} />
            </label>
            <label className="grid gap-1 text-sm">
              Harness
              <select className="rounded-md border border-input bg-background p-2" required value={harness}
                onChange={(event) => setHarness(event.currentTarget.value)}>
                <option value="">Select a Harness</option>
                {registry.harnesses.map((item) => <option key={item}>{item}</option>)}
              </select>
            </label>
            <label className="grid gap-1 text-sm">
              Model configuration
              <select className="rounded-md border border-input bg-background p-2" value={modelConfig}
                onChange={(event) => setModelConfig(event.currentTarget.value)}>
                <option value="">Default ({registry.defaultModelConfig})</option>
                {registry.modelConfigs.filter((item) => item !== registry.defaultModelConfig)
                  .map((item) => <option key={item}>{item}</option>)}
              </select>
            </label>
            <div className="sm:col-span-2"><Button type="submit">{pending ? "Provisioning…" : "Create Agent"}</Button></div>
          </fieldset>
        </form>
      )}
      <div className="space-y-6">
        {[{ managed: true, title: "Guild-managed Agents" }, { managed: false, title: "External Agents" }].map((group) => (
          <section key={group.title} className="space-y-2" aria-label={group.title}>
            <h2 className="text-base font-semibold">{group.title}</h2>
            <DataTable
              columns={columns}
              data={agents?.filter((agent) => agent.guildProvisioned === group.managed) ?? (error ? [] : null)}
              search={(agent) => `${agent.displayName ?? ""} ${agent.target} ${agent.harness}`}
              searchPlaceholder={group.managed ? "Search Guild-managed Agents" : "Search external Agents"}
              empty={<p className="p-5 text-sm text-muted-foreground">No Agents match your search.</p>}
              className="control-agent-table"
            />
          </section>
        ))}
      </div>
    </section>
  );
}

function AssistantDetails({ uid, listTitle, toolRoute, onOpenTools, onClose, onRename }: {
  toolRoute: { server: string | null } | null; onOpenTools: (server?: string) => void;
  uid: string; listTitle: string; onClose: () => void; onRename: (name: string | null) => void;
}) {
  const [agent, setAgent] = useState<Awaited<ReturnType<typeof inspectAssistant>>>();
  const [error, setError] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [renaming, setRenaming] = useState(false);
  useEffect(() => {
    let mounted = true;
    void inspectAssistant(uid).then(
      (value) => {
        if (!mounted) return;
        setAgent(value);
        setDisplayName(value.displayName ?? "");
      },
      (cause: unknown) => { if (mounted) setError(String(cause)); },
    );
    return () => { mounted = false; };
  }, [uid]);
  if (toolRoute && agent) {
    return <AssistantTools agent={agent} server={toolRoute.server} onOpenServer={onOpenTools} onBack={onClose} onSaved={setAgent} />;
  }

  return (
    <section>
      <PageHeader
        title={agent?.displayName ?? agent?.target ?? "Agent details"}
        description={agent && (agent.guildProvisioned ? "Guild-provisioned Agent" : "External Agent")}
        back={{ label: listTitle, onClick: onClose }}
      />
      {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
      {!agent && !error && <p role="status" className="text-sm text-muted-foreground">Loading Agent…</p>}
      {agent && <div className="grid gap-5 lg:grid-cols-[minmax(0,2fr)_minmax(0,3fr)]">
        <div className="console-panel self-start">
          <h2 className="console-panel-heading">Configuration</h2>
          <form className="flex flex-wrap items-end gap-2 px-4 pb-2" onSubmit={(event) => {
              event.preventDefault();
              setRenaming(true);
              setError("");
              void setAssistantDisplayName(uid, displayName.trim() || null).then((updated) => {
                setDisplayName(updated.displayName ?? "");
                const name = updated.displayName;
                setAgent((current) => current && { ...current, displayName: name });
                onRename(name);
              }).catch((cause: unknown) => setError(String(cause))).finally(() => setRenaming(false));
            }}>
              <label className="grid min-w-0 flex-1 gap-1 text-sm">
                Guild name
                <input className="w-full rounded-md border border-input bg-background px-2 py-1"
                  maxLength={80} value={displayName} disabled={renaming}
                  onChange={(event) => setDisplayName(event.currentTarget.value)} />
              </label>
              <Button type="submit" size="sm" disabled={renaming || displayName.trim() === (agent.displayName ?? "")}>
                {renaming ? "Saving…" : "Save name"}
              </Button>
          </form>
          <dl className="console-facts">
            {([
              ["kagent slug", agent.target], ["Harness", agent.harness], ["Agent template", agent.templateName ?? "Inline"],
              ["Model configuration", agent.modelConfig?.name ?? "Harness default"], ["Ready revision", agent.revision ?? "Pending"],
              ["Desired revision", agent.desiredRevision ?? "Pending"], ["Resource UID", agent.uid],
            ]).map(([label, value]) => (
              <div key={label} className="min-w-0">
                <dt className="text-muted-foreground">{label}</dt>
                <dd className="break-all">{value}</dd>
              </div>
            ))}
          </dl>
        </div>
        <section className="console-panel self-start">
          <div className="console-panel-heading flex flex-wrap items-center justify-between gap-2">
            <h2>Tools</h2>
            <Button size="sm" variant="outline" onClick={() => onOpenTools()}>
              {agent.guildProvisioned ? "Manage tools" : "View tools"} <ChevronRight />
            </Button>
          </div>
          {agent.tools.length ? (
            <ul className="divide-y divide-border">
              {agent.tools.map((binding, index) => (
                <li key={index} className="flex min-w-0 items-center gap-3 px-4 py-3 sm:px-5">
                  <span className="flex size-8 shrink-0 items-center justify-center rounded-md bg-muted text-muted-foreground"><Plug className="size-4" /></span>
                  <div className="min-w-0">
                    <p className="break-words text-sm font-medium">{binding.mcp?.server?.name ?? binding.subAgent?.name ?? "Tool binding"}</p>
                    {binding.mcp && <p className="text-xs text-muted-foreground">
                      {binding.mcp.tools?.length ? `${binding.mcp.tools.length} selected` : "All available tools"}
                      {binding.mcp.requireApproval ? " · Approval required" : ""}
                    </p>}
                  </div>
                </li>
              ))}
            </ul>
          ) : <p className="px-4 py-4 text-sm text-muted-foreground sm:px-5">No tools attached.</p>}
          <div className="space-y-2 border-t border-border px-4 py-3 text-sm sm:px-5">
            {agent.egressPolicies.length > 0 && <p className="break-words text-muted-foreground">Egress policies · {agent.egressPolicies.join(", ")}</p>}
            {agent.conditions.length > 0 && <details>
              <summary className="cursor-pointer font-medium">kagent conditions</summary>
              <ul className="mt-2 space-y-1 text-muted-foreground">
                {agent.conditions.map((condition) => <li key={condition.type}>{condition.type} · {condition.reason}{condition.message ? ` · ${condition.message}` : ""}</li>)}
              </ul>
            </details>}
          </div>
        </section>
        {agent.guildProvisioned && (
          <section className="console-panel lg:col-span-2">
            <div className="console-panel-heading">
              <h2>Prompt and instructions</h2>
              <p className="mt-1 text-sm font-normal text-muted-foreground">
                The AgentTemplate supplies the system prompt. Guild sends the thread message and the caller identity with each A2A request.
              </p>
            </div>
            <div className="space-y-5 p-4 sm:p-5">
              <div>
                <h3 className="text-sm font-semibold">
                  {agent.ready ? "System prompt" : "Configured system prompt"}
                </h3>
                {agent.systemPrompt !== null ? (
                  <pre className="mt-2 whitespace-pre-wrap rounded-md bg-muted/60 p-3 text-sm [overflow-wrap:anywhere]">{agent.systemPrompt}</pre>
                ) : <p className="mt-1 text-sm text-muted-foreground">The rendered system prompt is unavailable.</p>}
                {!agent.ready && <p className="mt-2 text-xs text-muted-foreground">The current configuration is waiting for a ready revision.</p>}
              </div>
              {agent.turnTemplate && (
                <>
                  <div>
                    <h3 className="text-sm font-semibold">A2A user message template</h3>
                    <p className="mt-1 text-xs text-muted-foreground">
                      Guild fills these placeholders for each turn, in the order shown below.
                      Images are sent as binary parts when attached.
                    </p>
                    <pre className="mt-2 whitespace-pre-wrap rounded-md bg-muted/60 p-3 text-sm [overflow-wrap:anywhere]">{agent.turnTemplate.parts}</pre>
                  </div>
                  <div>
                    <h3 className="text-sm font-semibold">Caller identity</h3>
                    <p className="mt-1 text-xs text-muted-foreground">Guild supplies identity to kagent through HTTP request headers.</p>
                    <pre className="mt-2 whitespace-pre-wrap rounded-md bg-muted/60 p-3 text-sm [overflow-wrap:anywhere]">{
                      agent.turnTemplate.memberHeader +
                      (agent.turnTemplate.delegatedAuthorization ? "\nAuthorization: Bearer {{delegatedMemberToken}}" : "")
                    }</pre>
                  </div>
                </>
              )}
            </div>
          </section>
        )}
      </div>}
    </section>
  );
}
