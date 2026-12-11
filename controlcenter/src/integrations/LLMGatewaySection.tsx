import { useCallback, useEffect, useState } from "react";
import { Copy, Cpu, KeyRound, Pencil, Plus, ShieldCheck, Trash2, X } from "lucide-react";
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
import { Badge } from "@guild/ui/components/badge";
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
import { PageHeader } from "../../../client/src/components/page-header";
import { relativeTime } from "../../../client/src/lib/relative-time";
import { Field } from "../../../client/src/views/settings/components/field";
import {
  createOrgAPIKey,
  deleteLLMProvider,
  deleteLLMRoute,
  deleteOrgAPIKey,
  listLLMProviders,
  listLLMRoutes,
  listOrgAPIKeys,
  upsertLLMProvider,
  upsertLLMRoute,
  type LLMModelRouteRow,
  type LLMProviderRow,
  type OrgAPIKeyRow,
  type UpsertLLMModelRouteBody,
} from "./gateway-api";

const KNOWN_MODALITIES = ["image", "audio", "video"] as const;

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
  const [providers, setProviders] = useState<LLMProviderRow[] | null>(null);
  const [routes, setRoutes] = useState<LLMModelRouteRow[] | null>(null);
  const [orgKeys, setOrgKeys] = useState<OrgAPIKeyRow[] | null>(null);
  const [keysError, setKeysError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);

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

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const [pRes, rRes, kRes] = await Promise.allSettled([listLLMProviders(), listLLMRoutes(), listOrgAPIKeys()]);
      if (pRes.status === "fulfilled") setProviders(pRes.value.providers ?? []);
      else toast.error(pRes.reason instanceof Error ? pRes.reason.message : String(pRes.reason));

      if (rRes.status === "fulfilled") setRoutes(rRes.value.routes ?? []);
      else toast.error(rRes.reason instanceof Error ? rRes.reason.message : String(rRes.reason));

      if (kRes.status === "fulfilled") {
        setOrgKeys(kRes.value.keys ?? []);
        setKeysError(null);
      } else {
        setOrgKeys([]);
        setKeysError(kRes.reason instanceof Error ? kRes.reason.message : String(kRes.reason));
      }
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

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
      await load();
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
      await load();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingRoute(false);
    }
  };

  const toggleRouteEnabled = async (route: LLMModelRouteRow) => {
    setTogglingRoute(route.model);
    try {
      await upsertLLMRoute(route.model, routeToUpsertBody(route, { enabled: !route.enabled }));
      if (editingRouteModel === route.model) {
        setREnabled(!route.enabled);
      }
      toast.success(`${route.model} ${route.enabled ? "disabled" : "enabled"}`);
      await load();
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
      await load();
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
      await load();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setRevokingKey(false);
    }
  };

  if (loading && providers === null) return <SkeletonRows rows={5} />;

  const editingProviderRow = editingProvider ? (providers ?? []).find((p) => p.provider === editingProvider) : null;

  return (
    <div className="space-y-6">
      <PageHeader
        variant="section"
        title="Hosted LLM Gateway"
        description="Configure encrypted upstream LLM providers, model aliases, pricing, defaults, monthly spend caps, and organization API keys served on /v1/models, /v1/chat/completions, /v1/responses, and /v1/messages."
      />

      <section className="space-y-4 rounded-lg border border-border bg-card p-4">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2 font-medium text-sm">
            <KeyRound className="size-4 text-muted-foreground" /> Upstream Providers
          </div>
          {editingProvider && (
            <Button type="button" variant="ghost" size="sm" onClick={resetProviderForm}>
              <X className="size-3.5" /> Cancel edit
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
                className={`flex cursor-pointer flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs transition-colors hover:bg-muted/40 ${
                  selected ? "bg-muted/50 ring-1 ring-inset ring-primary/40" : ""
                }`}
              >
                <div className="space-y-0.5">
                  <div className="flex items-center gap-2">
                    <span className="font-mono font-medium text-foreground">{p.provider}</span>
                    <Badge variant="outline">{p.protocol}</Badge>
                    <Badge variant={p.has_key ? "secondary" : "outline"}>{p.has_key ? "Key stored" : "No key"}</Badge>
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
                    <Pencil className="size-3.5" />
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    aria-label={`Delete provider ${p.provider}`}
                    className="text-destructive"
                    onClick={async () => {
                      if (!window.confirm(`Delete provider "${p.provider}"?`)) return;
                      await deleteLLMProvider(p.provider);
                      if (editingProvider === p.provider) resetProviderForm();
                      await load();
                    }}
                  >
                    <Trash2 className="size-3.5" />
                  </Button>
                </div>
              </div>
            );
          })}
          {(providers ?? []).length === 0 && (
            <div className="px-3 py-4 text-center text-xs text-muted-foreground">No providers configured yet.</div>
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
            {editingProvider ? <Pencil className="size-3.5" /> : <Plus className="size-3.5" />}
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
            <Cpu className="size-4 text-muted-foreground" /> Model Routes &amp; Spend Caps
          </div>
          {editingRouteModel && (
            <Button type="button" variant="ghost" size="sm" onClick={resetRouteForm}>
              <X className="size-3.5" /> Cancel edit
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
                className={`flex cursor-pointer flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs transition-colors hover:bg-muted/40 ${
                  selected ? "bg-muted/50 ring-1 ring-inset ring-primary/40" : ""
                } ${!r.enabled ? "opacity-70" : ""}`}
              >
                <div className="space-y-0.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono font-medium text-foreground">{r.alias || r.model}</span>
                    {r.alias && r.alias !== r.model && (
                      <code className="rounded bg-muted px-1 py-0.5 font-mono text-[11px] text-muted-foreground">
                        {r.model}
                      </code>
                    )}
                    <span className="text-muted-foreground">
                      → {r.provider}/{r.upstream_model}
                    </span>
                    {!r.enabled && (
                      <Badge variant="outline" className="text-muted-foreground">
                        Disabled
                      </Badge>
                    )}
                    <Badge variant="outline">{r.context_window.toLocaleString()} ctx</Badge>
                    {r.reasoning && <Badge variant="secondary">Reasoning</Badge>}
                    {(r.modalities ?? []).map((m) => (
                      <Badge key={m} variant="outline">
                        {m}
                      </Badge>
                    ))}
                    {r.max_output_tokens != null && (
                      <Badge variant="outline">Max {r.max_output_tokens.toLocaleString()} out</Badge>
                    )}
                    {r.temperature != null && <Badge variant="outline">Temp {r.temperature}</Badge>}
                    {r.monthly_spend_limit_usd != null && (
                      <Badge variant="secondary">Cap ${r.monthly_spend_limit_usd}/mo</Badge>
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
                    <Pencil className="size-3.5" />
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    aria-label={`Delete route ${r.model}`}
                    className="text-destructive"
                    onClick={async () => {
                      if (!window.confirm(`Delete model route "${r.model}"?`)) return;
                      await deleteLLMRoute(r.model);
                      if (editingRouteModel === r.model) resetRouteForm();
                      await load();
                    }}
                  >
                    <Trash2 className="size-3.5" />
                  </Button>
                </div>
              </div>
            );
          })}
          {(routes ?? []).length === 0 && (
            <div className="px-3 py-4 text-center text-xs text-muted-foreground">No model routes configured yet.</div>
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
                    className="h-7 px-2.5 text-xs capitalize"
                    onClick={() => toggleModality(mod)}
                  >
                    {mod}
                  </Button>
                );
              })}
            </div>
          </Field>
          <Field label="Flags">
            <div className="flex min-h-9 flex-wrap items-center gap-4 text-xs">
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
            {editingRouteModel ? <Pencil className="size-3.5" /> : <Plus className="size-3.5" />}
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
              <ShieldCheck className="size-4 text-muted-foreground" /> Organization API keys
            </div>
            <p className="mt-1 text-xs text-muted-foreground">
              Mint org-wide <code className="rounded bg-muted px-1 py-0.5 text-[11px]">gk_…</code> keys for shared
              workloads, CI, and external clients, or revoke existing workspace keys.
            </p>
          </div>
          <Button type="button" variant="outline" size="sm" onClick={() => setCreatingKey(true)}>
            <Plus className="size-3.5" /> Mint API key
          </Button>
        </div>

        {keysError ? (
          <p role="alert" className="text-xs text-destructive">
            {keysError}
          </p>
        ) : (
          <div className="divide-y divide-border rounded border border-border">
            {(orgKeys ?? []).map((k) => (
              <div key={k.id} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs">
                <div className="min-w-0 space-y-0.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-medium text-foreground">{k.name}</span>
                    <Badge variant={k.user_id ? "outline" : "secondary"}>{k.user_id ? "Member" : "Org-wide"}</Badge>
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                      {k.prefix}…
                    </code>
                  </div>
                  <div className="text-muted-foreground">
                    created {relativeTime(k.created_at) || k.created_at}
                    {k.revoked_at ? ` · revoked ${relativeTime(k.revoked_at) || k.revoked_at}` : ""}
                  </div>
                </div>
                {k.revoked_at ? (
                  <Badge variant="outline" className="text-muted-foreground">
                    Revoked
                  </Badge>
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
              <div className="px-3 py-4 text-center text-xs text-muted-foreground">No API keys minted yet.</div>
            )}
          </div>
        )}
      </section>

      <Dialog open={creatingKey} onOpenChange={setCreatingKey}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Mint organization API key</DialogTitle>
            <DialogDescription>
              Org-wide <code className="rounded bg-muted px-1 py-0.5 text-xs">gk_…</code> keys authenticate against{" "}
              <code className="rounded bg-muted px-1 py-0.5 text-xs">/v1/*</code> and{" "}
              <code className="rounded bg-muted px-1 py-0.5 text-xs">/mcp</code> at the workspace level.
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
              <Copy className="size-3.5" /> Copy
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog open={revokeTarget !== null} onOpenChange={() => setRevokeTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Revoke “{revokeTarget?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              Any client or script using this key will immediately lose LLM Gateway and MCP access. This cannot be
              undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={revokingKey}
              onClick={() => void confirmRevokeKey()}
            >
              {revokingKey ? "Revoking…" : "Revoke"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
