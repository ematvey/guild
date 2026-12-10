import { useCallback, useEffect, useState } from "react";
import { Cpu, KeyRound, Plus, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../client/src/components/page-header";
import { Field } from "../../../client/src/views/settings/components/field";
import {
  deleteLLMProvider,
  deleteLLMRoute,
  listLLMProviders,
  listLLMRoutes,
  upsertLLMProvider,
  upsertLLMRoute,
  type LLMModelRouteRow,
  type LLMProviderRow,
} from "./gateway-api";

export function LLMGatewaySection() {
  const [providers, setProviders] = useState<LLMProviderRow[] | null>(null);
  const [routes, setRoutes] = useState<LLMModelRouteRow[] | null>(null);
  const [loading, setLoading] = useState(true);

  const [pSlug, setPSlug] = useState("");
  const [pProtocol, setPProtocol] = useState<"openai" | "anthropic">("openai");
  const [pBaseUrl, setPBaseUrl] = useState("");
  const [pApiKey, setPApiKey] = useState("");

  const [rModel, setRModel] = useState("");
  const [rAlias, setRAlias] = useState("");
  const [rProvider, setRProvider] = useState("");
  const [rUpstream, setRUpstream] = useState("");
  const [rCtx, setRCtx] = useState("128000");
  const [rPriceIn, setRPriceIn] = useState("0");
  const [rPriceOut, setRPriceOut] = useState("0");
  const [rLimit, setRLimit] = useState("");

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const [pRes, rRes] = await Promise.all([listLLMProviders(), listLLMRoutes()]);
      setProviders(pRes.providers ?? []);
      setRoutes(rRes.routes ?? []);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const saveProvider = async () => {
    if (!pSlug.trim() || !pBaseUrl.trim()) {
      toast.error("Provider name and base URL are required");
      return;
    }
    try {
      await upsertLLMProvider(pSlug.trim(), {
        protocol: pProtocol,
        base_url: pBaseUrl.trim(),
        api_key: pApiKey.trim() || undefined,
      });
      setPSlug("");
      setPBaseUrl("");
      setPApiKey("");
      toast.success("Provider saved");
      await load();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    }
  };

  const saveRoute = async () => {
    if (!rModel.trim() || !rProvider.trim() || !rUpstream.trim()) {
      toast.error("Model ID, provider, and upstream model are required");
      return;
    }
    try {
      await upsertLLMRoute(rModel.trim(), {
        alias: rAlias.trim() || rModel.trim(),
        provider: rProvider.trim(),
        upstream_model: rUpstream.trim(),
        enabled: true,
        context_window: Number.parseInt(rCtx, 10) || 128000,
        price_per_mtok_in_usd: Number.parseFloat(rPriceIn) || 0,
        price_per_mtok_out_usd: Number.parseFloat(rPriceOut) || 0,
        monthly_spend_limit_usd: rLimit.trim() ? Number.parseFloat(rLimit) : null,
      });
      setRModel("");
      setRAlias("");
      setRUpstream("");
      setRLimit("");
      toast.success("Model route saved");
      await load();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    }
  };

  if (loading && providers === null) return <SkeletonRows rows={5} />;

  return (
    <div className="space-y-6">
      <PageHeader
        variant="section"
        title="Hosted LLM Gateway"
        description="Configure encrypted upstream LLM providers, model aliases, pricing, and monthly spend limits served on /v1/models, /v1/chat/completions, /v1/responses, and /v1/messages."
      />

      <section className="space-y-4 rounded-lg border border-border bg-card p-4">
        <div className="flex items-center gap-2 font-medium text-sm">
          <KeyRound className="size-4 text-muted-foreground" /> Upstream Providers
        </div>
        <div className="divide-y divide-border rounded border border-border">
          {(providers ?? []).map((p) => (
            <div key={p.id} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs">
              <div className="space-y-0.5">
                <div className="flex items-center gap-2">
                  <span className="font-mono font-medium text-foreground">{p.provider}</span>
                  <Badge variant="outline">{p.protocol}</Badge>
                  <Badge variant={p.has_key ? "secondary" : "outline"}>{p.has_key ? "Key stored" : "No key"}</Badge>
                </div>
                <div className="font-mono text-muted-foreground">{p.base_url}</div>
              </div>
              <Button
                variant="ghost"
                size="sm"
                className="text-destructive"
                onClick={async () => {
                  if (!window.confirm(`Delete provider "${p.provider}"?`)) return;
                  await deleteLLMProvider(p.provider);
                  await load();
                }}
              >
                <Trash2 className="size-3.5" />
              </Button>
            </div>
          ))}
          {(providers ?? []).length === 0 && (
            <div className="px-3 py-4 text-center text-xs text-muted-foreground">No providers configured yet.</div>
          )}
        </div>

        <div className="grid gap-3 pt-2 sm:grid-cols-4">
          <Field label="Provider slug">
            <Input value={pSlug} onChange={(e) => setPSlug(e.target.value)} placeholder="openai" />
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
          <Field label="API key (encrypted)">
            <Input type="password" value={pApiKey} onChange={(e) => setPApiKey(e.target.value)} placeholder="sk-…" />
          </Field>
        </div>
        <Button size="sm" onClick={() => void saveProvider()}>
          <Plus className="size-3.5" /> Save provider
        </Button>
      </section>

      <section className="space-y-4 rounded-lg border border-border bg-card p-4">
        <div className="flex items-center gap-2 font-medium text-sm">
          <Cpu className="size-4 text-muted-foreground" /> Model Routes &amp; Spend Caps
        </div>
        <div className="divide-y divide-border rounded border border-border">
          {(routes ?? []).map((r) => (
            <div key={r.model} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs">
              <div className="space-y-0.5">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="font-mono font-medium text-foreground">{r.alias || r.model}</span>
                  <span className="text-muted-foreground">
                    → {r.provider}/{r.upstream_model}
                  </span>
                  <Badge variant="outline">{r.context_window.toLocaleString()} ctx</Badge>
                  {r.monthly_spend_limit_usd != null && (
                    <Badge variant="secondary">Cap ${r.monthly_spend_limit_usd}/mo</Badge>
                  )}
                </div>
                <div className="text-muted-foreground">
                  ${r.price_per_mtok_in_usd}/1M in · ${r.price_per_mtok_out_usd}/1M out
                </div>
              </div>
              <Button
                variant="ghost"
                size="sm"
                className="text-destructive"
                onClick={async () => {
                  if (!window.confirm(`Delete model route "${r.model}"?`)) return;
                  await deleteLLMRoute(r.model);
                  await load();
                }}
              >
                <Trash2 className="size-3.5" />
              </Button>
            </div>
          ))}
          {(routes ?? []).length === 0 && (
            <div className="px-3 py-4 text-center text-xs text-muted-foreground">No model routes configured yet.</div>
          )}
        </div>

        <div className="grid gap-3 pt-2 sm:grid-cols-4">
          <Field label="Public model ID">
            <Input value={rModel} onChange={(e) => setRModel(e.target.value)} placeholder="org-default" />
          </Field>
          <Field label="Provider">
            <Input value={rProvider} onChange={(e) => setRProvider(e.target.value)} placeholder="openai" />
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
        </div>
        <Button size="sm" onClick={() => void saveRoute()}>
          <Plus className="size-3.5" /> Save model route
        </Button>
      </section>
    </div>
  );
}
