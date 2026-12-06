import { useEffect, useState } from "react";
import { Button } from "@guild/ui/components/button";
import { getManagedAssistant, saveManagedAssistant } from "../../desktop/src/lib/api/settings";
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
    </section>
  );
}
