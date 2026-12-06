import { useEffect, useState } from "react";
import { ChevronDown, Plus, Search } from "lucide-react";
import { Input } from "@guild/ui/components/input";
import { PageHeader } from "../../desktop/src/components/page-header";
import { Button } from "@guild/ui/components/button";
import { getAssistantRegistry, getManagedAssistant, provisionAssistant, saveManagedAssistant, setAssistantAvailability } from "../../desktop/src/lib/api/settings";
import UsageSection from "./settings/UsageSection";
import UsersSection from "./settings/UsersSection";
import TeamsSection from "./settings/TeamsSection";
import RegistrySection from "./settings/RegistrySection";
import type { ChatRoute } from "../../desktop/src/views/thread/route";
import type { PushRoute } from "../../desktop/src/views/thread/hooks/use-thread-route";

export function ControlSettings({ route, pushRoute }: { route: ChatRoute; pushRoute: PushRoute }) {
  const detail = route.settingsDetail;
  const onDetailChange = (settingsDetail: string | null) => pushRoute({ tab: "settings", settingsDetail });
  return (
    <div className="min-h-0 min-w-0 flex-1 overflow-y-auto">
      <div className="mx-auto w-full max-w-7xl px-4 py-4 sm:px-8 sm:py-6 lg:px-10">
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
      <PageHeader title="Assistant" description="Configure the default Guild Agent and choose which Agents members can use." />
      <div className="grid min-w-0 gap-6 xl:grid-cols-[minmax(0,2fr)_minmax(0,3fr)]">
        <section aria-label="Default Agent" className="min-w-0 space-y-4 self-start rounded-xl border border-border bg-card p-4 sm:p-5">
          <h2 className="text-lg font-semibold tracking-tight">Default Agent</h2>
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
              void saveManagedAssistant(settings.prompt, settings.harness).then(
                (value) => {
                  setSettings(value);
                  if (!value.enabled) return;
                  const rollout = value.rollout;
                  if (rollout?.state === "rejected") {
                    setError(rollout.message);
                  } else {
                    setNotice(rollout?.state === "ready"
                      ? `Saved. kagent revision ${rollout.revision.slice(0, 12)} is ready.`
                      : "Saved. kagent has not reported the new revision ready yet.");
                  }
                },
                (cause: unknown) => setError(cause instanceof Error ? cause.message : String(cause)),
              ).finally(() => setSaving(false));
            }}>
              <fieldset disabled={saving} className="space-y-4">
                <label className="grid gap-1 text-sm">
                  Harness
                  <select className="rounded-md border border-input bg-background p-2" value={settings.harness}
                    onChange={(event) => setSettings({ ...settings, harness: event.currentTarget.value })}>
                    {settings.harnesses.map((name) => <option key={name}>{name}</option>)}
                  </select>
                </label>
                <label className="grid gap-1 text-sm">
                  System prompt
                  <textarea className="min-h-56 w-full resize-y rounded-md border border-input bg-background px-3 py-2 leading-relaxed focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring" value={settings.prompt}
                    maxLength={32768} required
                    onChange={(event) => setSettings({ ...settings, prompt: event.currentTarget.value })} />
                </label>
                <Button type="submit">{saving ? "Saving…" : "Save Assistant"}</Button>
              </fieldset>
            </form>
          )}
        </section>
        {settings?.enabled && <AssistantRegistry />}
      </div>
    </section>
  );
}

function AssistantRegistry() {
  const [registry, setRegistry] = useState<Awaited<ReturnType<typeof getAssistantRegistry>>>();
  const [name, setName] = useState("");
  const [query, setQuery] = useState("");
  const [provisionOpen, setProvisionOpen] = useState(false);
  const [harness, setHarness] = useState("");
  const [prompt, setPrompt] = useState("");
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

  const filter = query.trim().toLowerCase();
  const agents = registry?.agents.filter((agent) =>
    `${agent.target} ${agent.harness} ${agent.guildProvisioned ? "Guild-provisioned" : "External"}`.toLowerCase().includes(filter),
  );

  return (
    <section className="min-w-0 self-start overflow-hidden rounded-xl border border-border bg-card">
      <div className="flex flex-wrap items-center justify-between gap-3 px-4 pt-4 sm:px-5 sm:pt-5">
        <h2 className="text-lg font-semibold tracking-tight">Agent registry</h2>
        {registry && <Button type="button" size="sm" variant="outline" aria-expanded={provisionOpen} aria-controls="guild-provision-agent"
          onClick={() => setProvisionOpen((open) => !open)}>
          {provisionOpen ? <ChevronDown /> : <Plus />} Provision Agent
        </Button>}
      </div>
      {error && <p role="alert" className="px-4 py-3 text-sm text-destructive sm:px-5">{error}</p>}
      {!registry && !error && <p role="status" className="p-4 text-sm text-muted-foreground">Loading Agents…</p>}
      {registry && (
        <>
          <form id="guild-provision-agent" hidden={!provisionOpen} className="space-y-3 border-t border-border bg-background p-4 sm:p-5" onSubmit={(event) => {
            event.preventDefault();
            run(async () => {
              await provisionAssistant(name, harness, prompt.trim() ? prompt : undefined);
              setRegistry(await getAssistantRegistry());
              setName("");
              setPrompt("");
              setProvisionOpen(false);
            });
          }}>
            <h3 className="text-sm font-semibold">New Guild Agent</h3>
            <fieldset className="grid min-w-0 gap-3 sm:grid-cols-2" disabled={pending}>
              <label className="grid gap-1 text-sm">
                Agent name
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
              <label className="grid min-w-0 gap-1 text-sm sm:col-span-2">
                System prompt
                <textarea className="min-h-24 rounded-md border border-input bg-background p-2" value={prompt}
                  placeholder="Use the default Guild prompt" maxLength={32768}
                  onChange={(event) => setPrompt(event.currentTarget.value)} />
              </label>
              <div className="sm:col-span-2"><Button type="submit">{pending ? "Provisioning…" : "Create Agent"}</Button></div>
            </fieldset>
          </form>
          <div className="relative m-4 sm:mx-5">
            <Search aria-hidden="true" className="absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
            <Input type="search" aria-label="Search Agent registry" placeholder="Search Agents"
              className="pl-9" value={query} onChange={(event) => setQuery(event.currentTarget.value)} />
          </div>
          {agents?.length === 0 && <p className="border-t border-border p-5 text-sm text-muted-foreground">No Agents match your search.</p>}
          <ul className="max-h-[34rem] divide-y divide-border overflow-y-auto border-t border-border">
            {agents?.map((agent) => (
              <li key={agent.uid} className="grid gap-2 px-4 py-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center sm:px-5">
                <div className="min-w-0">
                  <div className="break-words text-sm font-medium">{agent.target}</div>
                  <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground">
                    <span className="rounded border border-border px-1.5 py-0.5">{agent.guildProvisioned ? "Guild-provisioned" : "External"}</span>
                    <span className="break-all">{agent.harness}</span>
                  </div>
                </div>
                <select aria-label={`Availability of ${agent.target}`} className="rounded-md border border-input bg-background p-2 text-sm"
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
                  <option value="default">Default ({agent.guildProvisioned ? "available" : "hidden"})</option>
                  <option value="true">Available</option>
                  <option value="false">Hidden</option>
                </select>
              </li>
            ))}
          </ul>
        </>
      )}
    </section>
  );
}
