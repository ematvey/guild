import { useEffect, useState } from "react";
import { Bot, ChevronRight, Plus, Search } from "lucide-react";
import { Badge } from "@guild/ui/components/badge";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../desktop/src/components/page-header";
import { Button } from "@guild/ui/components/button";
import { getAssistantRegistry, getManagedAssistant, type RegisteredAssistant, inspectAssistant, provisionAssistant, saveManagedAssistant, setAssistantAvailability, setAssistantDisplayName, setAssistantHooks } from "../../desktop/src/lib/api/settings";
import { AssistantTabs, AssistantTools } from "./AssistantTools";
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
      <div className="grid items-start gap-4 xl:grid-cols-[minmax(0,1fr)_minmax(13rem,17rem)]">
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
                    <textarea className="min-h-96 w-full resize-y rounded-md border border-input bg-background px-4 py-3 font-mono text-sm leading-relaxed outline-none focus-visible:ring-1 focus-visible:ring-ring/40" value={settings.prompt}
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
        <aside className="console-panel">
          <h2 className="console-panel-heading">Prompt scope</h2>
          <div className="space-y-3 px-4 py-4 text-sm sm:px-5">
            <Badge variant="secondary">Guild-managed Agents</Badge>
            <p className="text-muted-foreground">Open an Agent’s Overview to inspect the compiled system prompt and the per-turn context Guild adds.</p>
          </div>
        </aside>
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
  const [search, setSearch] = useState("");
  const provisionOpen = detail === "new";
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

  const title = "Agents";
  const agents = registry?.agents ?? [];
  const query = search.trim().toLowerCase();
  const matches = agents.filter((agent) =>
    `${agent.displayName ?? ""} ${agent.target} ${agent.harness}`.toLowerCase().includes(query));

  const selectAvailability = (uid: string, choice: string) => run(async () => {
    const updated = await setAssistantAvailability(uid, choice === "default" ? null : choice === "true");
    setRegistry((current) => current && ({
      ...current,
      agents: current.agents.map((entry) => entry.uid === uid ? updated : entry),
    }));
  });
  const directory = <div className="console-panel">
    <div className="relative m-3">
      <Search className="pointer-events-none absolute left-3 top-2.5 size-4 text-muted-foreground" />
      <Input type="search" aria-label="Search Agents" placeholder="Search Agents…" className="pl-9"
        value={search} onChange={(event) => setSearch(event.currentTarget.value)} />
    </div>
    {[{ managed: true, title: "Guild-managed Agents" }, { managed: false, title: "External Agents" }].map((group) => {
      const rows = matches.filter((agent) => agent.guildProvisioned === group.managed);
      return <section key={group.title} aria-label={group.title} className="border-t border-border p-2">
        <h2 className="px-2 py-1 text-xs font-semibold text-muted-foreground">{group.title}</h2>
        {rows.length ? <ul>
          {rows.map((agent) => <li key={agent.uid}>
            <a href={`/control/settings/guild-agents/${agent.uid}`} onClick={(event) => {
              if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
              event.preventDefault();
              onDetailChange(agent.uid);
            }} className="group flex min-w-0 items-center gap-2.5 rounded-md p-2 outline-none hover:bg-muted/50 focus-visible:ring-1 focus-visible:ring-inset focus-visible:ring-ring/50">
              <span className="flex size-8 shrink-0 items-center justify-center rounded-md bg-muted text-muted-foreground"><Bot className="size-4" /></span>
              <span className="min-w-0 flex-1">
                <span className="block truncate text-sm font-medium" title={agent.target}>{agent.displayName ?? agent.target}</span>
                <span className="mt-0.5 flex items-center gap-1.5 truncate text-xs text-muted-foreground">
                  <span className={`size-1.5 shrink-0 rounded-full ${agent.ready ? "bg-emerald-500" : "bg-amber-500"}`} />
                  <span className="truncate">{agent.ready ? "Ready" : "Not ready"} · {agent.harness}</span>
                </span>
              </span>
              <ChevronRight className="size-4 shrink-0 text-muted-foreground group-hover:text-foreground" />
            </a>
          </li>)}
        </ul> : <p className="px-2 py-3 text-xs text-muted-foreground">{query ? "No matching Agents." : "No Agents in this group."}</p>}
      </section>;
    })}
  </div>;

  if (detail && !provisionOpen) {
    const [uid, page, server] = detail.split("/");
    const view = page === "overview" || page === "hooks" ? page : "tools";
    return <div className="min-w-0">
      {error && <p role="alert" className="mb-3 text-sm text-destructive">{error}</p>}
      <AssistantDetails key={uid} uid={uid!}
      availability={registry?.agents.find((agent) => agent.uid === uid)} pendingAvailability={pending}
      onAvailability={(value) => selectAvailability(uid!, value)}
      view={view} server={server ?? null}
      onOpenTools={(server) => onDetailChange(server ? `${uid}/tools/${server}` : `${uid}/tools`)}
      onSectionChange={(section) => onDetailChange(`${uid}/${section}`)}
      onClose={() => onDetailChange(null)}
      onRename={(displayName) => setRegistry((current) => current && ({
        ...current, agents: current.agents.map((agent) => agent.uid === uid ? { ...agent, displayName, available: agent.override ?? (agent.guildProvisioned || !!displayName) } : agent),
      }))} />
    </div>;
  }

  return (
    <section>
      <PageHeader
        title={title}
        description={!provisionOpen ? "Manage Guild Agents and choose which Agents appear in Work." : undefined}
        back={provisionOpen ? { label: "Agents", onClick: () => onDetailChange(null) } : undefined}
        actions={registry && !provisionOpen ? <Button type="button" size="sm"
          onClick={() => onDetailChange("new")}><Plus /> Provision Agent</Button> : undefined}
      />
      {error && <p role="alert" className="mb-3 text-sm text-destructive">{error}</p>}
      {registry && provisionOpen && (
        <form className="console-panel max-w-3xl space-y-4 p-4 sm:p-5" onSubmit={(event) => {
          event.preventDefault();
          run(async () => {
            const created = await provisionAssistant(name, harness, modelConfig || undefined, displayName);
            const next = await getAssistantRegistry();
            setRegistry(next);
            const agent = next.agents.find(({ target }) => target === created.target);
            onDetailChange(agent?.uid ?? null);
            setName("");
            setDisplayName("");
          });
        }}>
          <div><h2 className="text-base font-semibold">New Guild Agent</h2>
            <p className="mt-1 text-sm text-muted-foreground">Choose an installed harness and model configuration.</p></div>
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
      {!registry && !error && <SkeletonRows rows={4} />}
      {registry && !provisionOpen && directory}
    </section>
  );
}

function AssistantDetails({ uid, view, server, onOpenTools, onSectionChange, availability, pendingAvailability, onAvailability, onClose, onRename }: {
  availability?: RegisteredAssistant; pendingAvailability: boolean; onAvailability: (value: string) => void;
  view: "tools" | "overview" | "hooks"; server: string | null;
  onOpenTools: (server?: string) => void; onSectionChange: (view: "tools" | "overview" | "hooks") => void;
  uid: string; onClose: () => void; onRename: (name: string | null) => void;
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
  if (view === "tools" && agent) {
    return <AssistantTools agent={agent} server={server} onOpenServer={onOpenTools} onBack={onClose} onSectionChange={onSectionChange} onSaved={setAgent} />;
  }

  return (
    <section className="min-w-0">
      <PageHeader
        title={agent?.displayName ?? agent?.target ?? "Agent details"}
        description={agent && (agent.guildProvisioned ? "Guild-provisioned Agent" : "External Agent")}
        back={{ label: "Agents", onClick: onClose }}
      />
      <AssistantTabs view={view} onChange={onSectionChange} />
      {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
      {!agent && !error && <p role="status" className="text-sm text-muted-foreground">Loading Agent…</p>}
      {agent && view === "hooks" && (agent.hooks
        ? <AgentHookSettings agent={agent} hooks={agent.hooks} onSaved={setAgent} />
        : <p className="text-sm text-muted-foreground">{agent.guildProvisioned
          ? "This harness does not expose configurable hooks."
          : "This Agent’s hooks are managed in kagent."}</p>)}
      {agent && view === "overview" && <div className="grid gap-5 lg:grid-cols-[minmax(0,2fr)_minmax(0,3fr)]">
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
          {availability && <label className="flex flex-wrap items-center justify-between gap-2 border-t border-border px-4 py-3 text-sm sm:px-5">
            <span>Work availability</span>
            <select aria-label="Work availability" className="rounded-md border border-input bg-background px-2 py-1 text-sm"
              disabled={pendingAvailability} value={availability.override === null ? "default" : String(availability.override)}
              onChange={(event) => onAvailability(event.currentTarget.value)}>
              <option value="default">Default · {availability.guildProvisioned || availability.displayName ? "on" : "off"}</option>
              <option value="true">Available</option>
              <option value="false">Hidden</option>
            </select>
          </label>}
          <dl className="console-facts">
            {([
              ["kagent slug", agent.target], ["Harness", agent.harness], ["Agent template", agent.templateName ?? "Inline"],
              ["Model configuration", agent.modelConfig?.name ?? "Harness default"],
            ]).map(([label, value]) => (
              <div key={label} className="min-w-0">
                <dt className="text-muted-foreground">{label}</dt>
                <dd className="break-all">{value}</dd>
              </div>
            ))}
          </dl>
        </div>
        <section className="console-panel self-start">
          <h2 className="console-panel-heading">Runtime</h2>
          <div className="space-y-4 p-4 sm:p-5">
            <Badge variant="secondary">{agent.ready ? "Ready" : "Not ready"}</Badge>
            <dl className="grid gap-3 text-sm sm:grid-cols-2">
              {[
                ["Active revision", agent.revision ?? "Pending"],
                ["Desired revision", agent.desiredRevision ?? "Pending"],
                ["Egress policies", agent.egressPolicies.join(", ") || "None"],
                ["Resource UID", agent.uid],
              ].map(([label, value]) => <div key={label} className="min-w-0">
                <dt className="text-xs text-muted-foreground">{label}</dt>
                <dd className="mt-1 break-words">{value}</dd>
              </div>)}
            </dl>
            {agent.conditions.length > 0 && <details className="border-t border-border pt-3">
              <summary className="cursor-pointer text-sm font-medium">kagent conditions</summary>
              <ul className="mt-2 space-y-1 text-sm text-muted-foreground">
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

function AgentHookSettings({ agent, hooks, onSaved }: {
  agent: Awaited<ReturnType<typeof inspectAssistant>>;
  hooks: NonNullable<Awaited<ReturnType<typeof inspectAssistant>>["hooks"]>;
  onSaved: (agent: Awaited<ReturnType<typeof inspectAssistant>>) => void;
}) {
  const [draft, setDraft] = useState(hooks);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const changed = draft.firstPrompt !== hooks.firstPrompt || draft.successfulTurn !== hooks.successfulTurn;
  return <form className="console-panel" onSubmit={(event) => {
    event.preventDefault();
    setSaving(true);
    setError("");
    void setAssistantHooks(agent.uid, draft).then(onSaved).catch((cause: unknown) => setError(String(cause))).finally(() => setSaving(false));
  }}>
    <h2 className="console-panel-heading">Lifecycle hooks</h2>
    <fieldset disabled={saving} className="divide-y divide-border px-4 sm:px-5">
      {([
        ["firstPrompt", "First prompt", "Run when a session receives its first prompt."],
        ["successfulTurn", "Successful turn", "Run after a turn completes successfully."],
      ] as const).map(([id, label, description]) => <label key={id} className="flex items-start gap-3 py-3 text-sm">
        <input type="checkbox" className="mt-1 size-4 shrink-0 accent-primary" checked={draft[id]}
          onChange={(event) => {
            const checked = event.currentTarget.checked;
            setDraft((previous) => ({ ...previous, [id]: checked }));
          }} />
        <span><span className="block font-medium">{label}</span>
          <span className="block text-xs text-muted-foreground">{description}</span></span>
      </label>)}
    </fieldset>
    <div className="console-panel-footer">
      {error && <p role="alert" className="mr-auto text-sm text-destructive">{error}</p>}
      <Button type="submit" size="sm" disabled={!changed || saving}>{saving ? "Saving…" : "Save hooks"}</Button>
    </div>
  </form>;
}
