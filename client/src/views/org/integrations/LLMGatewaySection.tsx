import { useCallback, useEffect, useState } from "react";
import {
  Add01Icon,
  Cancel01Icon,
  Copy01Icon,
  CpuIcon,
  Delete02Icon,
  Key01Icon,
  PencilEdit01Icon,
  ShieldCheckIcon,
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
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../components/page-header";
import { relativeTime } from "../../../lib/relative-time";
import { Field } from "../../settings/components/field";
import {
  createOrgAPIKey,
  deleteLLMProvider,
  deleteLLMRoute,
  deleteOrgAPIKey,
  listOrgAPIKeys,
  upsertLLMProvider,
  upsertLLMRoute,
  type LLMModelRouteRow,
  type LLMProviderRow,
  type OrgAPIKeyRow,
  type UpsertLLMModelRouteBody,
} from "./gateway-api";
import { getAdminLLMConfig, useAdminLLMConfig } from "./llm-config-store";

const KNOWN_MODALITIES = ["image", "audio", "video", "embedding", "rerank"] as const;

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
      onClick={(e) => {
        e.stopPropagation();
        onChange(!checked);
      }}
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

function routeToUpsertBody(
  route: LLMModelRouteRow,
  overrides: Partial<UpsertLLMModelRouteBody> = {},
): UpsertLLMModelRouteBody {
  return {
    alias: route.alias || route.model,
    upstream_model: route.upstream_model || route.model,
    provider: route.provider,
    enabled: route.enabled,
    context_window: route.context_window ?? 0,
    price_per_mtok_in_usd: route.price_per_mtok_in_usd ?? 0,
    price_per_mtok_out_usd: route.price_per_mtok_out_usd ?? 0,
    monthly_spend_limit_usd: route.monthly_spend_limit_usd ?? null,
    reasoning: Boolean(route.reasoning),
    modalities: route.modalities ?? [],
    max_output_tokens: route.max_output_tokens ?? null,
    temperature: route.temperature ?? null,
    ...overrides,
  };
}

async function copyText(text: string, label = "Copied to clipboard") {
  try {
    await navigator.clipboard.writeText(text);
    toast.success(label);
  } catch {
    toast.error("Could not copy to clipboard");
  }
}

export function LLMGatewaySection() {
  const { providers: liveProviders, routes: liveRoutes, loaded: llmConfigLoaded } = useAdminLLMConfig();
  const providers: LLMProviderRow[] | null = llmConfigLoaded ? liveProviders : null;
  const routes: LLMModelRouteRow[] | null = llmConfigLoaded ? liveRoutes : null;
  const [orgKeys, setOrgKeys] = useState<OrgAPIKeyRow[] | null>(null);
  const [keysError, setKeysError] = useState<string | null>(null);

  const [editingProvider, setEditingProvider] = useState<string | null>(null);
  const [pSlug, setPSlug] = useState("");
  const [pProtocol, setPProtocol] = useState<"openai" | "anthropic">("openai");
  const [pBaseUrl, setPBaseUrl] = useState("");
  const [pApiKey, setPApiKey] = useState("");
  const [savingProvider, setSavingProvider] = useState(false);

  const [editingRouteModel, setEditingRouteModel] = useState<string | null>(null);
  const [rModel, setRModel] = useState("");
  const [rAlias, setRAlias] = useState("");
  const [rProvider, setRProvider] = useState("");
  const [rUpstream, setRUpstream] = useState("");
  const [rCtx, setRCtx] = useState("128000");
  const [rPriceIn, setRPriceIn] = useState("0");
  const [rPriceOut, setRPriceOut] = useState("0");
  const [rLimit, setRLimit] = useState("");
  const [rMaxOut, setRMaxOut] = useState("");
  const [rTemp, setRTemp] = useState("");
  const [rReasoning, setRReasoning] = useState(false);
  const [rModalities, setRModalities] = useState<string[]>([]);
  const [rEnabled, setREnabled] = useState(true);
  const [savingRoute, setSavingRoute] = useState(false);
  const [togglingRoute, setTogglingRoute] = useState<string | null>(null);

  const [creatingKey, setCreatingKey] = useState(false);
  const [keyName, setKeyName] = useState("");
  const [submittingKey, setSubmittingKey] = useState(false);
  const [issuedKey, setIssuedKey] = useState<string | null>(null);
  const [revokeTarget, setRevokeTarget] = useState<OrgAPIKeyRow | null>(null);
  const [revokingKey, setRevokingKey] = useState(false);
  const [deleteProviderTarget, setDeleteProviderTarget] = useState<LLMProviderRow | null>(null);
  const [deletingProvider, setDeletingProvider] = useState(false);
  const [deleteRouteTarget, setDeleteRouteTarget] = useState<LLMModelRouteRow | null>(null);
  const [deletingRoute, setDeletingRoute] = useState(false);

  const loadOrgKeys = useCallback(async () => {
    try {
      const kRes = await listOrgAPIKeys();
      setOrgKeys(kRes.keys ?? []);
      setKeysError(null);
    } catch (e) {
      setOrgKeys([]);
      setKeysError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    void loadOrgKeys();
  }, [loadOrgKeys]);

  const resetProviderForm = () => {
    setEditingProvider(null);
    setPSlug("");
    setPProtocol("openai");
    setPBaseUrl("");
    setPApiKey("");
  };

  const startEditProvider = (p: LLMProviderRow) => {
    setEditingProvider(p.provider);
    setPSlug(p.provider);
    setPProtocol(p.protocol);
    setPBaseUrl(p.base_url);
    setPApiKey("");
  };

  const resetRouteForm = () => {
    setEditingRouteModel(null);
    setRModel("");
    setRAlias("");
    setRProvider("");
    setRUpstream("");
    setRCtx("128000");
    setRPriceIn("0");
    setRPriceOut("0");
    setRLimit("");
    setRMaxOut("");
    setRTemp("");
    setRReasoning(false);
    setRModalities([]);
    setREnabled(true);
  };

  const startEditRoute = (r: LLMModelRouteRow) => {
    setEditingRouteModel(r.model);
    setRModel(r.model);
    setRAlias(r.alias ?? "");
    setRProvider(r.provider);
    setRUpstream(r.upstream_model ?? "");
    setRCtx(String(r.context_window ?? 128000));
    setRPriceIn(String(r.price_per_mtok_in_usd ?? 0));
    setRPriceOut(String(r.price_per_mtok_out_usd ?? 0));
    setRLimit(r.monthly_spend_limit_usd != null ? String(r.monthly_spend_limit_usd) : "");
    setRMaxOut(r.max_output_tokens != null ? String(r.max_output_tokens) : "");
    setRTemp(r.temperature != null ? String(r.temperature) : "");
    setRReasoning(Boolean(r.reasoning));
    setRModalities(r.modalities ?? []);
    setREnabled(Boolean(r.enabled));
  };

  const saveProvider = async () => {
    const slug = (editingProvider ?? pSlug).trim();
    if (!slug || !pBaseUrl.trim()) {
      toast.error("Provider name and base URL are required");
      return;
    }
    setSavingProvider(true);
    try {
      await upsertLLMProvider(slug, {
        protocol: pProtocol,
        base_url: pBaseUrl.trim(),
        api_key: pApiKey.trim() || undefined,
      });
      toast.success(editingProvider ? "Provider updated" : "Provider saved");
      resetProviderForm();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingProvider(false);
    }
  };

  const toggleModality = (mod: string) => {
    setRModalities((prev) => (prev.includes(mod) ? prev.filter((item) => item !== mod) : [...prev, mod]));
  };

  const saveRoute = async () => {
    const model = rModel.trim();
    const provider = rProvider.trim();
    const upstream = rUpstream.trim();
    if (!model || !provider || !upstream) {
      toast.error("Model ID, provider, and upstream model are required");
      return;
    }
    let maxOut: number | null = null;
    if (rMaxOut.trim()) {
      const parsed = Number.parseInt(rMaxOut.trim(), 10);
      if (!Number.isFinite(parsed) || parsed <= 0) {
        toast.error("Max output tokens must be a positive integer");
        return;
      }
      maxOut = parsed;
    }
    let temp: number | null = null;
    if (rTemp.trim()) {
      const parsed = Number.parseFloat(rTemp.trim());
      if (!Number.isFinite(parsed) || parsed < 0) {
        toast.error("Temperature must be 0 or greater");
        return;
      }
      temp = parsed;
    }
    let limit: number | null = null;
    if (rLimit.trim()) {
      const parsed = Number.parseFloat(rLimit.trim());
      if (!Number.isFinite(parsed) || parsed < 0) {
        toast.error("Monthly spend cap must be 0 or greater");
        return;
      }
      limit = parsed;
    }

    setSavingRoute(true);
    try {
      const body: UpsertLLMModelRouteBody = {
        alias: rAlias.trim() || model,
        provider,
        upstream_model: upstream,
        enabled: rEnabled,
        context_window: Number.parseInt(rCtx, 10) || 128000,
        price_per_mtok_in_usd: Number.parseFloat(rPriceIn) || 0,
        price_per_mtok_out_usd: Number.parseFloat(rPriceOut) || 0,
        monthly_spend_limit_usd: limit,
        reasoning: rReasoning,
        modalities: rModalities,
        max_output_tokens: maxOut,
        temperature: temp,
      };
      if (editingRouteModel && editingRouteModel !== model) {
        body.original_model = editingRouteModel;
      }
      await upsertLLMRoute(model, body);
      toast.success(editingRouteModel ? "Model route updated" : "Model route saved");
      resetRouteForm();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingRoute(false);
    }
  };

  const toggleRouteEnabled = async (route: LLMModelRouteRow) => {
    const latest = getAdminLLMConfig().routes.find((r) => r.model === route.model) ?? route;
    setTogglingRoute(latest.model);
    try {
      await upsertLLMRoute(latest.model, routeToUpsertBody(latest, { enabled: !latest.enabled }));
      if (editingRouteModel === latest.model) {
        setREnabled(!latest.enabled);
      }
      toast.success(`${latest.model} ${latest.enabled ? "disabled" : "enabled"}`);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setTogglingRoute(null);
    }
  };

  const mintOrgKey = async () => {
    if (submittingKey) return;
    setSubmittingKey(true);
    try {
      const res = await createOrgAPIKey(keyName.trim() || "org gateway key");
      setIssuedKey(res.plaintext);
      setCreatingKey(false);
      setKeyName("");
      toast.success("Organization API key minted");
      await loadOrgKeys();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSubmittingKey(false);
    }
  };

  const confirmRevokeKey = async () => {
    if (!revokeTarget || revokingKey) return;
    setRevokingKey(true);
    try {
      await deleteOrgAPIKey(revokeTarget.id);
      setRevokeTarget(null);
      toast.success("API key revoked");
      await loadOrgKeys();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setRevokingKey(false);
    }
  };

  const confirmDeleteProvider = async () => {
    if (!deleteProviderTarget || deletingProvider) return;
    setDeletingProvider(true);
    const target = deleteProviderTarget;
    try {
      await deleteLLMProvider(target.provider);
      if (editingProvider === target.provider) resetProviderForm();
      setDeleteProviderTarget(null);
      toast.success(`Deleted provider "${target.provider}"`);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setDeletingProvider(false);
    }
  };

  const confirmDeleteRoute = async () => {
    if (!deleteRouteTarget || deletingRoute) return;
    setDeletingRoute(true);
    const target = deleteRouteTarget;
    try {
      await deleteLLMRoute(target.model);
      if (editingRouteModel === target.model) resetRouteForm();
      setDeleteRouteTarget(null);
      toast.success(`Deleted model route "${target.model}"`);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setDeletingRoute(false);
    }
  };

  if (!llmConfigLoaded) return <SkeletonRows rows={5} />;

  const editingProviderRow = editingProvider ? (providers ?? []).find((p) => p.provider === editingProvider) : null;

  return (
    <div className="space-y-6">
      <PageHeader
        variant="section"
        title="Hosted LLM Gateway"
        description="Configure encrypted upstream LLM providers, model aliases, pricing, defaults, monthly spend caps, and organization API keys served on /v1/models, /v1/chat/completions, /v1/responses, /v1/messages, /v1/embeddings, and /v1/rerank."
      />

      <section className="space-y-4 rounded-lg border border-border bg-card p-4">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2 font-medium text-sm">
            <Icon icon={Key01Icon} className="size-4 text-muted-foreground" /> Upstream Providers
          </div>
          {editingProvider && (
            <Button type="button" variant="ghost" size="sm" onClick={resetProviderForm}>
              <Icon icon={Cancel01Icon} className="size-3.5" /> Cancel edit
            </Button>
          )}
        </div>
        <div className="divide-y divide-border rounded border border-border">
          {(providers ?? []).map((p) => {
            const selected = editingProvider === p.provider;
            return (
              <div
                key={p.id}
                onClick={() => startEditProvider(p)}
                className={`flex cursor-pointer flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm transition-colors hover:bg-muted/40 ${
                  selected ? "bg-muted/50 ring-1 ring-inset ring-primary/40" : ""
                }`}
              >
                <div className="space-y-0.5">
                  <div className="flex items-center gap-2 text-sm">
                    <span className="font-mono font-medium text-foreground">{p.provider}</span>
                    <span className="text-muted-foreground">· {p.protocol}</span>
                    <span className="text-muted-foreground">· {p.has_key ? "Key stored" : "No key"}</span>
                  </div>
                  <div className="font-mono text-muted-foreground">{p.base_url}</div>
                </div>
                <div className="flex items-center gap-1" onClick={(e) => e.stopPropagation()}>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    aria-label={`Edit provider ${p.provider}`}
                    onClick={() => startEditProvider(p)}
                  >
                    <Icon icon={PencilEdit01Icon} className="size-3.5" />
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    aria-label={`Delete provider ${p.provider}`}
                    className="text-destructive"
                    onClick={() => setDeleteProviderTarget(p)}
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" />
                  </Button>
                </div>
              </div>
            );
          })}
          {(providers ?? []).length === 0 && (
            <div className="px-3 py-4 text-center text-sm text-muted-foreground">No providers configured yet.</div>
          )}
        </div>

        <div className="grid gap-3 pt-2 sm:grid-cols-4">
          <Field label="Provider slug">
            <Input
              value={pSlug}
              disabled={editingProvider !== null}
              onChange={(e) => setPSlug(e.target.value)}
              placeholder="openai"
            />
          </Field>
          <Field label="Protocol">
            <Select value={pProtocol} onValueChange={(v) => setPProtocol(v as "openai" | "anthropic")}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="openai">OpenAI compatible</SelectItem>
                <SelectItem value="anthropic">Anthropic Messages</SelectItem>
              </SelectContent>
            </Select>
          </Field>
          <Field label="Base URL">
            <Input
              value={pBaseUrl}
              onChange={(e) => setPBaseUrl(e.target.value)}
              placeholder="https://api.openai.com/v1"
            />
          </Field>
          <Field label={editingProviderRow?.has_key ? "Rotate API key (optional)" : "API key (encrypted)"}>
            <Input
              type="password"
              value={pApiKey}
              onChange={(e) => setPApiKey(e.target.value)}
              placeholder={editingProviderRow?.has_key ? "Leave blank to keep stored key" : "sk-…"}
            />
          </Field>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Button type="button" size="sm" disabled={savingProvider} onClick={() => void saveProvider()}>
            {editingProvider ? (
              <Icon icon={PencilEdit01Icon} className="size-3.5" />
            ) : (
              <Icon icon={Add01Icon} className="size-3.5" />
            )}
            {editingProvider ? "Update provider" : "Save provider"}
          </Button>
          {editingProvider && (
            <Button type="button" variant="outline" size="sm" onClick={resetProviderForm}>
              Cancel
            </Button>
          )}
        </div>
      </section>

      <section className="space-y-4 rounded-lg border border-border bg-card p-4">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2 font-medium text-sm">
            <Icon icon={CpuIcon} className="size-4 text-muted-foreground" /> Model Routes &amp; Spend Caps
          </div>
          {editingRouteModel && (
            <Button type="button" variant="ghost" size="sm" onClick={resetRouteForm}>
              <Icon icon={Cancel01Icon} className="size-3.5" /> Cancel edit
            </Button>
          )}
        </div>
        <div className="divide-y divide-border rounded border border-border">
          {(routes ?? []).map((r) => {
            const selected = editingRouteModel === r.model;
            return (
              <div
                key={r.model}
                onClick={() => startEditRoute(r)}
                className={`flex cursor-pointer flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm transition-colors hover:bg-muted/40 ${
                  selected ? "bg-muted/50 ring-1 ring-inset ring-primary/40" : ""
                } ${!r.enabled ? "opacity-70" : ""}`}
              >
                <div className="space-y-0.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono font-medium text-foreground">{r.alias || r.model}</span>
                    {r.alias && r.alias !== r.model && (
                      <code className="font-mono text-[0.9em] text-foreground">
                        {r.model}
                      </code>
                    )}
                    <span className="text-muted-foreground">
                      → {r.provider}/{r.upstream_model}
                    </span>
                    {!r.enabled && (
                      <>
                        <span aria-hidden="true" className="text-muted-foreground">
                          ·
                        </span>
                        <span className="text-sm text-muted-foreground">Disabled</span>
                      </>
                    )}
                    <span aria-hidden="true" className="text-muted-foreground">
                      ·
                    </span>
                    <span className="text-sm text-muted-foreground">{r.context_window.toLocaleString()} ctx</span>
                    {r.reasoning && (
                      <>
                        <span aria-hidden="true" className="text-muted-foreground">
                          ·
                        </span>
                        <span className="text-sm text-muted-foreground">Reasoning</span>
                      </>
                    )}
                    {(r.modalities ?? []).length > 0 && (
                      <>
                        <span aria-hidden="true" className="text-muted-foreground">
                          ·
                        </span>
                        <span className="text-sm text-muted-foreground">{(r.modalities ?? []).join(", ")}</span>
                      </>
                    )}
                    {r.max_output_tokens != null && (
                      <>
                        <span aria-hidden="true" className="text-muted-foreground">
                          ·
                        </span>
                        <span className="text-sm text-muted-foreground">
                          Max {r.max_output_tokens.toLocaleString()} out
                        </span>
                      </>
                    )}
                    {r.temperature != null && (
                      <>
                        <span aria-hidden="true" className="text-muted-foreground">
                          ·
                        </span>
                        <span className="text-sm text-muted-foreground">Temp {r.temperature}</span>
                      </>
                    )}
                    {r.monthly_spend_limit_usd != null && (
                      <>
                        <span aria-hidden="true" className="text-muted-foreground">
                          ·
                        </span>
                        <span className="text-sm text-muted-foreground">Cap ${r.monthly_spend_limit_usd}/mo</span>
                      </>
                    )}
                  </div>
                  <div className="text-muted-foreground">
                    ${r.price_per_mtok_in_usd}/1M in · ${r.price_per_mtok_out_usd}/1M out
                  </div>
                </div>
                <div className="flex items-center gap-2" onClick={(e) => e.stopPropagation()}>
                  <SwitchControl
                    checked={r.enabled}
                    disabled={togglingRoute === r.model}
                    label={`${r.enabled ? "Disable" : "Enable"} route ${r.model}`}
                    onChange={() => void toggleRouteEnabled(r)}
                  />
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    aria-label={`Edit route ${r.model}`}
                    onClick={() => startEditRoute(r)}
                  >
                    <Icon icon={PencilEdit01Icon} className="size-3.5" />
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    aria-label={`Delete route ${r.model}`}
                    className="text-destructive"
                    onClick={() => setDeleteRouteTarget(r)}
                  >
                    <Icon icon={Delete02Icon} className="size-3.5" />
                  </Button>
                </div>
              </div>
            );
          })}
          {(routes ?? []).length === 0 && (
            <div className="px-3 py-4 text-center text-sm text-muted-foreground">No model routes configured yet.</div>
          )}
        </div>

        <datalist id="llm-provider-slugs">
          {(providers ?? []).map((p) => (
            <option key={p.id} value={p.provider} />
          ))}
        </datalist>

        <div className="grid gap-3 pt-2 sm:grid-cols-4">
          <Field label="Public model ID">
            <Input value={rModel} onChange={(e) => setRModel(e.target.value)} placeholder="org-default" />
          </Field>
          <Field label="Provider">
            <Input
              list="llm-provider-slugs"
              value={rProvider}
              onChange={(e) => setRProvider(e.target.value)}
              placeholder="openai"
            />
          </Field>
          <Field label="Upstream model">
            <Input value={rUpstream} onChange={(e) => setRUpstream(e.target.value)} placeholder="gpt-4.1" />
          </Field>
          <Field label="Display alias">
            <Input value={rAlias} onChange={(e) => setRAlias(e.target.value)} placeholder="Org Default" />
          </Field>
          <Field label="Context window">
            <Input value={rCtx} onChange={(e) => setRCtx(e.target.value)} />
          </Field>
          <Field label="$/1M input tokens">
            <Input value={rPriceIn} onChange={(e) => setRPriceIn(e.target.value)} />
          </Field>
          <Field label="$/1M output tokens">
            <Input value={rPriceOut} onChange={(e) => setRPriceOut(e.target.value)} />
          </Field>
          <Field label="Monthly cap (USD, optional)">
            <Input value={rLimit} onChange={(e) => setRLimit(e.target.value)} placeholder="unlimited" />
          </Field>
          <Field label="Max output tokens (optional)">
            <Input value={rMaxOut} onChange={(e) => setRMaxOut(e.target.value)} placeholder="provider default" />
          </Field>
          <Field label="Default temperature (optional)">
            <Input value={rTemp} onChange={(e) => setRTemp(e.target.value)} placeholder="provider default" />
          </Field>
          <Field label="Input modalities">
            <div className="flex min-h-9 flex-wrap items-center gap-1.5">
              {KNOWN_MODALITIES.map((mod) => {
                const active = rModalities.includes(mod);
                return (
                  <Button
                    key={mod}
                    type="button"
                    size="sm"
                    variant={active ? "default" : "outline"}
                    className="h-7 px-2.5 text-sm capitalize"
                    onClick={() => toggleModality(mod)}
                  >
                    {mod}
                  </Button>
                );
              })}
            </div>
          </Field>
          <Field label="Flags">
            <div className="flex min-h-9 flex-wrap items-center gap-4 text-sm">
              <label className="flex cursor-pointer items-center gap-2">
                <SwitchControl checked={rReasoning} label="Reasoning model" onChange={setRReasoning} />
                <span>Reasoning</span>
              </label>
              <label className="flex cursor-pointer items-center gap-2">
                <SwitchControl checked={rEnabled} label="Route enabled" onChange={setREnabled} />
                <span>Enabled</span>
              </label>
            </div>
          </Field>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Button type="button" size="sm" disabled={savingRoute} onClick={() => void saveRoute()}>
            {editingRouteModel ? (
              <Icon icon={PencilEdit01Icon} className="size-3.5" />
            ) : (
              <Icon icon={Add01Icon} className="size-3.5" />
            )}
            {editingRouteModel ? "Update model route" : "Save model route"}
          </Button>
          {editingRouteModel && (
            <Button type="button" variant="outline" size="sm" onClick={resetRouteForm}>
              Cancel
            </Button>
          )}
        </div>
      </section>

      <section className="space-y-4 rounded-lg border border-border bg-card p-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <div className="flex items-center gap-2 font-medium text-sm">
              <Icon icon={ShieldCheckIcon} className="size-4 text-muted-foreground" /> Organization API keys
            </div>
            <p className="mt-1 text-sm text-muted-foreground">
              Mint org-wide <code className="font-mono text-[0.9em] text-foreground">gk_…</code> keys for shared
              workloads, CI, and external clients, or revoke existing workspace keys.
            </p>
          </div>
          <Button type="button" variant="outline" size="sm" onClick={() => setCreatingKey(true)}>
            <Icon icon={Add01Icon} className="size-3.5" /> Mint API key
          </Button>
        </div>

        {keysError ? (
          <p role="alert" className="text-sm text-destructive">
            {keysError}
          </p>
        ) : (
          <div className="divide-y divide-border rounded border border-border">
            {(orgKeys ?? []).map((k) => (
              <div key={k.id} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm">
                <div className="min-w-0 space-y-0.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-medium text-foreground">{k.name}</span>
                    <span className="text-sm text-muted-foreground">· {k.user_id ? "Member" : "Org-wide"}</span>
                    <code className="font-mono text-[0.9em] text-foreground">
                      {k.prefix}…
                    </code>
                  </div>
                  <div className="text-muted-foreground">
                    created {relativeTime(k.created_at) || k.created_at}
                    {k.revoked_at ? ` · revoked ${relativeTime(k.revoked_at) || k.revoked_at}` : ""}
                  </div>
                </div>
                {k.revoked_at ? (
                  <span className="text-sm text-muted-foreground">Revoked</span>
                ) : (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="text-destructive"
                    onClick={() => setRevokeTarget(k)}
                  >
                    Revoke
                  </Button>
                )}
              </div>
            ))}
            {(orgKeys ?? []).length === 0 && (
              <div className="px-3 py-4 text-center text-sm text-muted-foreground">No API keys minted yet.</div>
            )}
          </div>
        )}
      </section>

      <Dialog open={creatingKey} onOpenChange={setCreatingKey}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Mint organization API key</DialogTitle>
            <DialogDescription>
              Org-wide <code className="font-mono text-[0.9em] text-foreground">gk_…</code> keys authenticate against{" "}
              <code className="font-mono text-[0.9em] text-foreground">/v1/*</code> and{" "}
              <code className="font-mono text-[0.9em] text-foreground">/mcp</code> at the workspace level.
            </DialogDescription>
          </DialogHeader>
          <Input
            autoFocus
            placeholder="ci-pipeline or shared-bot"
            value={keyName}
            onChange={(e) => setKeyName(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && void mintOrgKey()}
          />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => setCreatingKey(false)}>
              Cancel
            </Button>
            <Button type="button" disabled={submittingKey} onClick={() => void mintOrgKey()}>
              {submittingKey ? "Minting…" : "Mint key"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={issuedKey !== null} onOpenChange={() => setIssuedKey(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Copy organization API key</DialogTitle>
            <DialogDescription>
              This is the only time the full plaintext key is shown — copy and store it now.
            </DialogDescription>
          </DialogHeader>
          <code className="block select-all break-all rounded-lg border border-border bg-muted p-3 text-sm">
            {issuedKey}
          </code>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => setIssuedKey(null)}>
              Done
            </Button>
            <Button type="button" onClick={() => void copyText(issuedKey ?? "")}>
              <Icon icon={Copy01Icon} className="size-3.5" /> Copy
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog
        open={revokeTarget !== null}
        onOpenChange={(open) => {
          if (!open && !revokingKey) setRevokeTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Revoke “{revokeTarget?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              Any client or script using this key will immediately lose LLM Gateway and MCP access. This cannot be
              undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={revokingKey}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={revokingKey}
              onClick={(e) => {
                e.preventDefault();
                void confirmRevokeKey();
              }}
            >
              {revokingKey ? "Revoking…" : "Revoke"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog
        open={deleteProviderTarget !== null}
        onOpenChange={(open) => {
          if (!open && !deletingProvider) setDeleteProviderTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete provider “{deleteProviderTarget?.provider}”?</AlertDialogTitle>
            <AlertDialogDescription>
              Routes targeting this upstream provider will stop working until reassigned. This cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingProvider}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={deletingProvider}
              onClick={(e) => {
                e.preventDefault();
                void confirmDeleteProvider();
              }}
            >
              {deletingProvider ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog
        open={deleteRouteTarget !== null}
        onOpenChange={(open) => {
          if (!open && !deletingRoute) setDeleteRouteTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete model route “{deleteRouteTarget?.model}”?</AlertDialogTitle>
            <AlertDialogDescription>
              Clients and profiles requesting this model ID will no longer resolve through the LLM Gateway. This cannot
              be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deletingRoute}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={deletingRoute}
              onClick={(e) => {
                e.preventDefault();
                void confirmDeleteRoute();
              }}
            >
              {deletingRoute ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
