import { useEffect, useState } from "react";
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
    <div className="min-h-0 flex-1 overflow-y-auto">
      <div className="mx-auto max-w-4xl px-4 pb-6 sm:px-8 sm:pb-8">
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
    <section className="space-y-4">
      <h1 className="text-xl font-semibold">Assistant</h1>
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
              <select className="rounded-md border bg-background p-2" value={settings.harness}
                onChange={(event) => setSettings({ ...settings, harness: event.currentTarget.value })}>
                {settings.harnesses.map((name) => <option key={name}>{name}</option>)}
              </select>
            </label>
            <label className="grid gap-1 text-sm">
              System prompt
              <textarea className="min-h-48 rounded-md border bg-background p-2" value={settings.prompt}
                maxLength={32768} required
                onChange={(event) => setSettings({ ...settings, prompt: event.currentTarget.value })} />
            </label>
            <Button type="submit">Save Assistant</Button>
          </fieldset>
        </form>
      )}
      {settings?.enabled && <AssistantRegistry />}
    </section>
  );
}

function AssistantRegistry() {
  const [registry, setRegistry] = useState<Awaited<ReturnType<typeof getAssistantRegistry>>>();
  const [name, setName] = useState("");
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

  return (
    <div className="space-y-4 border-t pt-4">
      <h2 className="text-lg font-semibold">Agent registry</h2>
      {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
      {registry && (
        <>
          <ul className="divide-y">
            {registry.agents.map((agent) => (
              <li key={agent.uid} className="flex flex-wrap items-center justify-between gap-2 py-2">
                <div className="min-w-0">
                  <div className="break-all text-sm">{agent.target}</div>
                  <div className="text-xs text-muted-foreground">
                    {agent.guildProvisioned ? "Guild-provisioned" : "External"} · {agent.harness}
                  </div>
                </div>
                <select aria-label={`Availability of ${agent.target}`} className="rounded-md border bg-background p-2 text-sm"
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
          <form className="space-y-2" onSubmit={(event) => {
            event.preventDefault();
            run(async () => {
              await provisionAssistant(name, harness, prompt.trim() ? prompt : undefined);
              setRegistry(await getAssistantRegistry());
              setName("");
              setPrompt("");
            });
          }}>
            <h3 className="text-sm font-semibold">Provision a Guild Agent</h3>
            <fieldset className="space-y-2" disabled={pending}>
              <label className="grid gap-1 text-sm">
                Agent name
                <input className="rounded-md border bg-background p-2" required pattern="[a-z0-9]+(-[a-z0-9]+)*"
                  value={name} onChange={(event) => setName(event.currentTarget.value)} />
              </label>
              <label className="grid gap-1 text-sm">
                Harness
                <select className="rounded-md border bg-background p-2" required value={harness}
                  onChange={(event) => setHarness(event.currentTarget.value)}>
                  <option value="">Select a Harness</option>
                  {registry.harnesses.map((item) => <option key={item}>{item}</option>)}
                </select>
              </label>
              <label className="grid gap-1 text-sm">
                System prompt
                <textarea className="rounded-md border bg-background p-2" value={prompt}
                  placeholder="Use the default Guild prompt" maxLength={32768}
                  onChange={(event) => setPrompt(event.currentTarget.value)} />
              </label>
              <Button type="submit">Provision Agent</Button>
            </fieldset>
          </form>
        </>
      )}
    </div>
  );
}
