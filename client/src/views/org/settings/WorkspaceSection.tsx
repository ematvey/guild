//! WorkspaceSection — Org Admin settings for workspace branding (name & logo),
//! default v0.9 execution profiles summary (linking to Profiles), and remote-image policy.
//! Telemetry is always enabled and has no toggle.

import { useEffect, useRef, useState } from "react";
import {
  Album02Icon,
  AlertCircleIcon,
  ArrowUpRight01Icon,
  Building03Icon,
  Delete02Icon,
  Robot01Icon,
  ShieldCheckIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonForm } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../components/page-header";
import { Field } from "../../settings/components/field";
import { CompactMarkdownEditor } from "../../spaces/editor/CompactMarkdownEditor";
import { request } from "../../../lib/api/request";
import {
  deleteOrgLogo,
  getOrgSettings,
  putOrgName,
  putOrgSettings,
  uploadOrgLogo,
  type OrgSettings,
} from "../../../lib/api/settings";
import { apiUrl } from "../../../lib/session";
import { useAdminProfiles } from "../runtime/profiles-store";
import type { ProfileRow } from "../runtime/runtime-api";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";

const LOGO_ACCEPT = "image/png,image/jpeg,image/webp,image/gif,image/svg+xml";
const LOGO_MAX_BYTES = 2 * 1024 * 1024;

function DefaultProfileRow({
  label,
  hint,
  profile,
  onManage,
}: {
  label: string;
  hint: string;
  profile: ProfileRow | undefined;
  onManage?: (profileId: string | null) => void;
}) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-3 rounded-md border border-border bg-muted/20 px-3.5 py-3">
      <div className="min-w-0 space-y-0.5">
        <p className="text-sm font-medium text-muted-foreground">{label}</p>
        {profile ? (
          <div className="flex flex-wrap items-center gap-2">
            <FadeText className="text-sm font-semibold text-foreground">{profile.label || profile.slug}</FadeText>
            <code className="font-mono text-[0.9em] text-foreground">
              {profile.slug}
            </code>
            {profile.model_route && (
              <span className="font-mono text-sm text-muted-foreground">· {profile.model_route}</span>
            )}
          </div>
        ) : (
          <p className="text-sm text-muted-foreground">No default profile selected</p>
        )}
        <p className="text-sm text-muted-foreground">{hint}</p>
      </div>
      {onManage && (
        <Button type="button" variant="outline" size="sm" onClick={() => onManage(profile?.id ?? null)}>
          {profile ? "Edit profile" : "Configure"} <Icon icon={ArrowUpRight01Icon} className="size-3.5" />
        </Button>
      )}
    </div>
  );
}

export default function WorkspaceSection({ onOpenProfiles }: { onOpenProfiles?: (profileId?: string | null) => void }) {
  const [settings, setSettings] = useState<OrgSettings | null>(null);
  const { profiles } = useAdminProfiles();
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);

  const [workspaceName, setWorkspaceName] = useState("");
  const [logoUrl, setLogoUrl] = useState<string | null>(null);
  const [logoCacheBust, setLogoCacheBust] = useState(0);
  const [remoteImages, setRemoteImages] = useState<"auto" | "click" | "never">("auto");

  const [savingBrand, setSavingBrand] = useState(false);
  const [uploadingLogo, setUploadingLogo] = useState(false);
  const [removingLogo, setRemovingLogo] = useState(false);
  const [savingPolicy, setSavingPolicy] = useState(false);
  const [brandError, setBrandError] = useState<string | null>(null);
  const [policyError, setPolicyError] = useState<string | null>(null);
  const [approvalPrompt, setApprovalPrompt] = useState("");
  const [savedApprovalPrompt, setSavedApprovalPrompt] = useState("");
  const [savingApproval, setSavingApproval] = useState(false);
  const [approvalError, setApprovalError] = useState<string | null>(null);
  const logoInputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    let live = true;
    setLoading(true);
    setLoadError(null);
    Promise.all([
      getOrgSettings(),
      request<{ prompt: string }>("GET", "/api/v1/admin/approval-policy-prompt").catch(() => ({ prompt: "" })),
    ])
      .then(([org, approvalRes]) => {
        if (!live) return;
        setSettings(org);
        setWorkspaceName(org.workspace_name ?? "");
        setLogoUrl(org.logo_url ?? null);
        setRemoteImages(org.remote_images ?? "auto");
        const prompt = approvalRes.prompt ?? "";
        setApprovalPrompt(prompt);
        setSavedApprovalPrompt(prompt);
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

  const savePolicy = async (event: React.FormEvent) => {
    event.preventDefault();
    if (savingPolicy) return;
    setSavingPolicy(true);
    setPolicyError(null);
    try {
      const updated = await putOrgSettings({ remote_images: remoteImages });
      setSettings((prev) =>
        prev
          ? {
              ...prev,
              remote_images: updated.remote_images ?? remoteImages,
            }
          : prev,
      );
      toast.success("Workspace settings saved");
    } catch (cause) {
      const msg = cause instanceof Error ? cause.message : String(cause);
      setPolicyError(msg);
      toast.error("Could not save settings", { description: msg });
    } finally {
      setSavingPolicy(false);
    }
  };

  const saveApprovalPrompt = async (nextPrompt: string) => {
    if (savingApproval) return;
    setSavingApproval(true);
    setApprovalError(null);
    try {
      const trimmed = nextPrompt.trim();
      const updated = await request<{ ok: boolean; prompt: string }>("PUT", "/api/v1/admin/approval-policy-prompt", {
        prompt: trimmed,
      });
      const resolved = updated.prompt ?? trimmed;
      setApprovalPrompt(resolved);
      setSavedApprovalPrompt(resolved);
      toast.success(resolved ? "Auto-approval policy saved" : "Auto-approval policy reset to default");
    } catch (cause) {
      const msg = cause instanceof Error ? cause.message : String(cause);
      setApprovalError(msg);
      toast.error("Could not save auto-approval policy", { description: msg });
    } finally {
      setSavingApproval(false);
    }
  };

  if (loading) {
    return (
      <section>
        <PageHeader
          title="Workspace"
          description="Organization branding, default execution profiles, and Work message display policy."
        />
        <div className="min-w-0 max-w-3xl rounded-xl border border-border bg-card p-5">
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
          description="Organization branding, default execution profiles, and Work message display policy."
        />
        <div
          role="alert"
          className="flex items-start gap-2.5 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
        >
          <Icon icon={AlertCircleIcon} className="mt-0.5 size-4 shrink-0" />
          <span>{loadError}</span>
        </div>
      </section>
    );
  }

  const brandDirty = workspaceName.trim() !== (settings?.workspace_name ?? "").trim();
  const policyDirty = remoteImages !== (settings?.remote_images ?? "auto");
  const approvalDirty = approvalPrompt.trim() !== savedApprovalPrompt.trim();
  const defaultThreadProfile = profiles.find((p) => p.is_default_thread) ?? profiles[0];
  const defaultRoutineProfile = profiles.find((p) => p.is_default_routine) ?? defaultThreadProfile;
  const resolvedLogoSrc = logoUrl ? `${apiUrl(logoUrl)}${logoCacheBust > 0 ? `?v=${logoCacheBust}` : ""}` : null;

  return (
    <section className="space-y-6">
      <PageHeader
        title="Workspace"
        description="Organization branding, default execution profiles, and Work message display policy."
      />

      <div className="max-w-3xl space-y-6">
        <form
          onSubmit={(e) => void saveBranding(e)}
          className="min-w-0 space-y-5 rounded-xl border border-border bg-card p-5"
        >
          <div>
            <h2 className="text-sm font-semibold">Workspace identity</h2>
            <p className="mt-1 text-sm text-muted-foreground">
              Shown across the organization in app headers and menus.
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
                  <Icon icon={Building03Icon} className="size-6 text-muted-foreground" />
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
                  {uploadingLogo ? <Spinner className="" /> : <Icon icon={Album02Icon} className="size-4" />}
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
                    {removingLogo ? <Spinner className="" /> : <Icon icon={Delete02Icon} className="size-4" />}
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

          <div className="flex justify-end gap-2">
            {brandDirty && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={savingBrand}
                onClick={() => {
                  setWorkspaceName(settings?.workspace_name ?? "");
                  setBrandError(null);
                }}
              >
                Revert
              </Button>
            )}
            <Button type="submit" size="sm" disabled={savingBrand || !brandDirty || !workspaceName.trim()}>
              {savingBrand && <Spinner className="" />}
              Save identity
            </Button>
          </div>
        </form>

        <div className="min-w-0 space-y-4 rounded-xl border border-border bg-card p-5">
          <div className="flex flex-wrap items-start justify-between gap-2">
            <div>
              <h2 className="flex items-center gap-2 text-sm font-semibold">
                <Icon icon={Robot01Icon} className="size-4 text-muted-foreground" /> Default execution profiles
              </h2>
              <p className="mt-1 text-sm text-muted-foreground">
                Threads and Routines inherit their model route, prompt, tool policy, and MCP hooks from the profiles
                marked as default.
              </p>
            </div>
            {onOpenProfiles && (
              <Button type="button" variant="outline" size="sm" onClick={() => onOpenProfiles(null)}>
                Manage profiles <Icon icon={ArrowUpRight01Icon} className="size-3.5" />
              </Button>
            )}
          </div>

          <div className="space-y-3">
            <DefaultProfileRow
              label="Default Thread profile"
              hint="Applied automatically when members start a new Thread in Work."
              profile={defaultThreadProfile}
              onManage={onOpenProfiles}
            />
            <DefaultProfileRow
              label="Default Routine profile"
              hint="Applied to scheduled member routines and manual Run now invocations."
              profile={defaultRoutineProfile}
              onManage={onOpenProfiles}
            />
          </div>
        </div>

        <form
          onSubmit={(e) => void savePolicy(e)}
          className="min-w-0 space-y-5 rounded-xl border border-border bg-card p-5"
        >
          <div>
            <h2 className="text-sm font-semibold">Work content policy</h2>
            <p className="mt-1 text-sm text-muted-foreground">
              Controls how external media renders inside member Threads.
            </p>
          </div>

          <Field
            label="Remote images in messages"
            hint="Controls how Work loads external image URLs embedded in replies."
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

          {policyError && (
            <p role="alert" className="text-sm text-destructive">
              {policyError}
            </p>
          )}

          <div className="flex justify-end gap-2">
            {policyDirty && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={savingPolicy}
                onClick={() => {
                  setRemoteImages(settings?.remote_images ?? "auto");
                  setPolicyError(null);
                }}
              >
                Revert
              </Button>
            )}
            <Button type="submit" size="sm" disabled={savingPolicy || !policyDirty}>
              {savingPolicy && <Spinner className="" />}
              Save policy
            </Button>
          </div>
        </form>

        <form
          onSubmit={(e) => {
            e.preventDefault();
            void saveApprovalPrompt(approvalPrompt);
          }}
          className="min-w-0 space-y-5 rounded-xl border border-border bg-card p-5"
        >
          <div>
            <h2 className="flex items-center gap-2 text-sm font-semibold">
              <Icon icon={ShieldCheckIcon} className="size-4 text-muted-foreground" /> Auto-approval policy
            </h2>
            <p className="mt-1 text-sm text-muted-foreground">
              Natural-language rules evaluated when members select &ldquo;Approve for me&rdquo; for tool calls. Leave
              blank to use Guild&rsquo;s built-in default safety policy.
            </p>
          </div>

          <Field
            label="Policy prompt"
            hint="Applied by the approval judge alongside tool name and arguments before auto-approving a call."
          >
            <div
              data-scrollable
              className="max-h-72 overflow-y-auto overscroll-none rounded-md border border-input bg-background px-3 py-2"
            >
              <CompactMarkdownEditor
                docKey="workspace:approval-policy-prompt"
                value={approvalPrompt}
                editable={!savingApproval}
                onChange={setApprovalPrompt}
                onSaveImmediate={(md) => {
                  setApprovalPrompt(md);
                  if (md.trim() !== savedApprovalPrompt.trim()) {
                    void saveApprovalPrompt(md);
                  }
                }}
                placeholder="Approve routine read-only lookups and workspace edits; ask the member about external communications, financial actions, destructive operations, or privilege changes."
                ariaLabel="Policy prompt"
                minHeightClassName="min-h-24"
              />
            </div>
          </Field>

          {approvalError && (
            <p role="alert" className="text-sm text-destructive">
              {approvalError}
            </p>
          )}

          <div className="flex flex-wrap items-center justify-end gap-2">
            {(savedApprovalPrompt !== "" || approvalPrompt.trim() !== "") && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={savingApproval}
                onClick={() => void saveApprovalPrompt("")}
              >
                Reset to default
              </Button>
            )}
            {approvalDirty && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={savingApproval}
                onClick={() => {
                  setApprovalPrompt(savedApprovalPrompt);
                  setApprovalError(null);
                }}
              >
                Revert
              </Button>
            )}
            <Button type="submit" size="sm" disabled={savingApproval || !approvalDirty}>
              {savingApproval && <Spinner className="" />}
              Save policy
            </Button>
          </div>
        </form>
      </div>
    </section>
  );
}
