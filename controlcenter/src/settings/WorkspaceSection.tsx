//! WorkspaceSection — Org Admin settings for workspace branding (name & logo),
//! default kagent Agents for new Threads and Routines, and remote-image policy.
//! Telemetry is always enabled and has no toggle.

import { useEffect, useRef, useState } from "react";
import { AlertCircle, Building2, ImagePlus, Loader2, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonForm } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../client/src/components/page-header";
import { Field } from "../../../client/src/views/settings/components/field";
import {
  deleteOrgLogo,
  getAssistantRegistry,
  getOrgSettings,
  putOrgName,
  putOrgSettings,
  uploadOrgLogo,
  type OrgSettings,
  type RegisteredAssistant,
} from "../../../client/src/lib/api/settings";
import { apiUrl } from "../../../client/src/lib/session";

const LOGO_ACCEPT = "image/png,image/jpeg,image/webp,image/gif,image/svg+xml";
const LOGO_MAX_BYTES = 2 * 1024 * 1024;
const CUSTOM_AGENT_VALUE = "__custom__";

function AgentTargetField({
  id,
  label,
  hint,
  value,
  options,
  onChange,
}: {
  id: string;
  label: string;
  hint: string;
  value: string;
  options: RegisteredAssistant[];
  onChange: (value: string) => void;
}) {
  const knownTargets = new Set(options.map((a) => a.target));
  const selectValue = value !== "" && knownTargets.has(value) ? value : CUSTOM_AGENT_VALUE;

  return (
    <Field label={label} hint={hint}>
      <div className="space-y-2">
        {options.length > 0 && (
          <Select
            value={selectValue}
            onValueChange={(next) => {
              if (next !== CUSTOM_AGENT_VALUE) onChange(next);
            }}
          >
            <SelectTrigger id={`${id}-select`} className="w-full max-w-md">
              <SelectValue placeholder="Choose a kagent Agent…" />
            </SelectTrigger>
            <SelectContent>
              {options.map((agent) => (
                <SelectItem key={agent.uid || agent.target} value={agent.target}>
                  {agent.displayName ? `${agent.displayName} (${agent.target})` : agent.target}
                </SelectItem>
              ))}
              <SelectItem value={CUSTOM_AGENT_VALUE}>Custom agent target…</SelectItem>
            </SelectContent>
          </Select>
        )}
        <Input
          id={id}
          value={value}
          placeholder="namespace/agent-name"
          className="max-w-md font-mono text-sm"
          onChange={(e) => onChange(e.target.value)}
        />
      </div>
    </Field>
  );
}

export default function WorkspaceSection() {
  const [settings, setSettings] = useState<OrgSettings | null>(null);
  const [assistants, setAssistants] = useState<RegisteredAssistant[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);

  const [workspaceName, setWorkspaceName] = useState("");
  const [logoUrl, setLogoUrl] = useState<string | null>(null);
  const [logoCacheBust, setLogoCacheBust] = useState(0);
  const [threadAgent, setThreadAgent] = useState("");
  const [routineAgent, setRoutineAgent] = useState("");
  const [remoteImages, setRemoteImages] = useState<"auto" | "click" | "never">("auto");

  const [savingBrand, setSavingBrand] = useState(false);
  const [uploadingLogo, setUploadingLogo] = useState(false);
  const [removingLogo, setRemovingLogo] = useState(false);
  const [savingAgents, setSavingAgents] = useState(false);
  const [brandError, setBrandError] = useState<string | null>(null);
  const [agentsError, setAgentsError] = useState<string | null>(null);
  const logoInputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    let live = true;
    setLoading(true);
    setLoadError(null);
    Promise.all([getOrgSettings(), getAssistantRegistry().catch(() => ({ agents: [] as RegisteredAssistant[] }))])
      .then(([org, reg]) => {
        if (!live) return;
        setSettings(org);
        setWorkspaceName(org.workspace_name ?? "");
        setLogoUrl(org.logo_url ?? null);
        setThreadAgent(org.thread_kagent_agent ?? "");
        setRoutineAgent(org.routine_kagent_agent ?? "");
        setRemoteImages(org.remote_images ?? "auto");
        setAssistants(reg.agents ?? []);
      })
      .catch((cause: unknown) => {
        if (!live) return;
        setLoadError(cause instanceof Error ? cause.message : String(cause));
      })
      .finally(() => {
        if (live) setLoading(false);
      });
    return () => {
      live = false;
    };
  }, []);

  const saveBranding = async (event: React.FormEvent) => {
    event.preventDefault();
    const trimmed = workspaceName.trim();
    if (!trimmed || savingBrand) return;
    setSavingBrand(true);
    setBrandError(null);
    try {
      await putOrgName(trimmed);
      setSettings((prev) => (prev ? { ...prev, workspace_name: trimmed } : prev));
      toast.success("Workspace name saved");
    } catch (cause) {
      const msg = cause instanceof Error ? cause.message : String(cause);
      setBrandError(msg);
      toast.error("Could not save workspace name", { description: msg });
    } finally {
      setSavingBrand(false);
    }
  };

  const handleLogoSelected = async (file: File | undefined) => {
    if (!file) return;
    if (file.size > LOGO_MAX_BYTES) {
      toast.error("Logo is too large", { description: "Choose an image up to 2 MiB." });
      return;
    }
    setUploadingLogo(true);
    setBrandError(null);
    try {
      const uploaded = await uploadOrgLogo(file);
      setLogoUrl(uploaded.logo_url);
      setLogoCacheBust((n) => n + 1);
      toast.success("Workspace logo updated");
    } catch (cause) {
      const msg = cause instanceof Error ? cause.message : String(cause);
      setBrandError(msg);
      toast.error("Logo upload failed", { description: msg });
    } finally {
      setUploadingLogo(false);
    }
  };

  const handleDeleteLogo = async () => {
    setRemovingLogo(true);
    setBrandError(null);
    try {
      await deleteOrgLogo();
      setLogoUrl(null);
      toast.success("Workspace logo removed");
    } catch (cause) {
      const msg = cause instanceof Error ? cause.message : String(cause);
      setBrandError(msg);
      toast.error("Could not remove logo", { description: msg });
    } finally {
      setRemovingLogo(false);
    }
  };

  const saveAgentSettings = async (event: React.FormEvent) => {
    event.preventDefault();
    if (savingAgents) return;
    setSavingAgents(true);
    setAgentsError(null);
    try {
      const updated = await putOrgSettings({
        thread_kagent_agent: threadAgent.trim(),
        routine_kagent_agent: routineAgent.trim(),
        remote_images: remoteImages,
      });
      setSettings((prev) =>
        prev
          ? {
              ...prev,
              thread_kagent_agent: updated.thread_kagent_agent ?? (threadAgent.trim() || null),
              routine_kagent_agent: updated.routine_kagent_agent ?? (routineAgent.trim() || null),
              remote_images: updated.remote_images ?? remoteImages,
            }
          : prev,
      );
      toast.success("Workspace agent settings saved");
    } catch (cause) {
      const msg = cause instanceof Error ? cause.message : String(cause);
      setAgentsError(msg);
      toast.error("Could not save settings", { description: msg });
    } finally {
      setSavingAgents(false);
    }
  };

  if (loading) {
    return (
      <section>
        <PageHeader
          title="Workspace"
          description="Organization branding and default kagent Agents for Threads and Routines."
        />
        <div className="console-panel max-w-3xl p-5">
          <SkeletonForm />
        </div>
      </section>
    );
  }

  if (loadError && !settings) {
    return (
      <section>
        <PageHeader
          title="Workspace"
          description="Organization branding and default kagent Agents for Threads and Routines."
        />
        <div
          role="alert"
          className="flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
        >
          <AlertCircle className="mt-0.5 size-4 shrink-0" />
          <span>{loadError}</span>
        </div>
      </section>
    );
  }

  const brandDirty = workspaceName.trim() !== (settings?.workspace_name ?? "").trim();
  const agentsDirty =
    threadAgent.trim() !== (settings?.thread_kagent_agent ?? "") ||
    routineAgent.trim() !== (settings?.routine_kagent_agent ?? "") ||
    remoteImages !== (settings?.remote_images ?? "auto");

  const resolvedLogoSrc = logoUrl ? `${apiUrl(logoUrl)}${logoCacheBust > 0 ? `?v=${logoCacheBust}` : ""}` : null;

  return (
    <section className="space-y-6">
      <PageHeader
        title="Workspace"
        description="Organization branding and default kagent Agents for Threads and Routines."
      />

      <div className="max-w-3xl space-y-6">
        <form onSubmit={(e) => void saveBranding(e)} className="console-panel space-y-5 p-5">
          <div>
            <h2 className="text-base font-semibold">Workspace identity</h2>
            <p className="mt-1 text-xs text-muted-foreground">
              Shown in Work and Control Center headers across the organization.
            </p>
          </div>

          <Field label="Workspace name" hint="Organization display name shown to members.">
            <Input
              value={workspaceName}
              maxLength={120}
              placeholder="Acme Corp"
              className="max-w-md"
              onChange={(e) => setWorkspaceName(e.target.value)}
            />
          </Field>

          <Field label="Workspace logo" hint="PNG, JPEG, WebP, GIF, or SVG up to 2 MiB.">
            <div className="flex flex-wrap items-center gap-4">
              <div className="grid size-14 place-items-center overflow-hidden rounded-lg border border-border bg-muted">
                {resolvedLogoSrc ? (
                  <img src={resolvedLogoSrc} alt="Workspace logo" className="size-full object-contain p-1" />
                ) : (
                  <Building2 className="size-6 text-muted-foreground" />
                )}
              </div>
              <input
                ref={logoInputRef}
                type="file"
                accept={LOGO_ACCEPT}
                className="hidden"
                onChange={(e) => {
                  const file = e.target.files?.[0];
                  e.target.value = "";
                  void handleLogoSelected(file);
                }}
              />
              <div className="flex flex-wrap items-center gap-2">
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={uploadingLogo}
                  onClick={() => logoInputRef.current?.click()}
                >
                  {uploadingLogo ? <Loader2 className="animate-spin" /> : <ImagePlus className="size-4" />}
                  {logoUrl ? "Replace logo" : "Upload logo"}
                </Button>
                {logoUrl && (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    disabled={removingLogo}
                    className="text-destructive hover:text-destructive"
                    onClick={() => void handleDeleteLogo()}
                  >
                    {removingLogo ? <Loader2 className="animate-spin" /> : <Trash2 className="size-4" />}
                    Remove logo
                  </Button>
                )}
              </div>
            </div>
          </Field>

          {brandError && (
            <p role="alert" className="text-sm text-destructive">
              {brandError}
            </p>
          )}

          <div className="flex justify-end">
            <Button type="submit" size="sm" disabled={savingBrand || !brandDirty || !workspaceName.trim()}>
              {savingBrand && <Loader2 className="animate-spin" />}
              Save identity
            </Button>
          </div>
        </form>

        <form onSubmit={(e) => void saveAgentSettings(e)} className="console-panel space-y-5 p-5">
          <div>
            <h2 className="text-base font-semibold">Default kagent Agents</h2>
            <p className="mt-1 text-xs text-muted-foreground">
              Choose which kagent Agents execute new Threads and recurring Routines. Members start Threads directly
              without an Agent picker.
            </p>
          </div>

          <AgentTargetField
            id="thread-kagent-agent"
            label="Default kagent Agent for new Threads"
            hint="Used when a member starts a new Thread in Work. Existing Sessions keep their bound Agent."
            value={threadAgent}
            options={assistants}
            onChange={setThreadAgent}
          />

          <AgentTargetField
            id="routine-kagent-agent"
            label="kagent Agent for Routines"
            hint="Used to execute Member-owned recurring Routines on schedule and via Run now."
            value={routineAgent}
            options={assistants}
            onChange={setRoutineAgent}
          />

          <Field
            label="Remote images in messages"
            hint="Controls how Work loads external image URLs embedded in Agent replies."
          >
            <Select
              value={remoteImages}
              onValueChange={(value) => setRemoteImages(value === "click" || value === "never" ? value : "auto")}
            >
              <SelectTrigger id="remote-images-policy" className="w-full max-w-xs">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="auto">Auto (load automatically)</SelectItem>
                <SelectItem value="click">Click to load</SelectItem>
                <SelectItem value="never">Never load</SelectItem>
              </SelectContent>
            </Select>
          </Field>

          {agentsError && (
            <p role="alert" className="text-sm text-destructive">
              {agentsError}
            </p>
          )}

          <div className="flex justify-end">
            <Button type="submit" size="sm" disabled={savingAgents || !agentsDirty}>
              {savingAgents && <Loader2 className="animate-spin" />}
              Save settings
            </Button>
          </div>
        </form>
      </div>
    </section>
  );
}
