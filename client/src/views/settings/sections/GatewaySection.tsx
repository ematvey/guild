//! GatewaySection — member-facing Work Settings for Guild's LLM Gateway.
//! Manage personal `gk_...` API keys, inspect enabled model routes, view personal
//! monthly usage, and copy ready-to-run OpenAI, Anthropic, Claude Code, and Codex setup snippets.

import { useState } from "react";
import { toast } from "sonner";
import { Add01Icon, Copy01Icon, Key01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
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
import { PageHeader } from "../../../components/page-header";
import {
  createMyApiKey,
  revokeMyApiKey,
  SETTINGS_PATHS,
  type ApiKeyInfo,
  type AvailableModelRoute,
  type AvailableModelsResponse,
  type PersonalUsageSummary,
} from "../../../lib/api/settings";
import { relativeTime } from "../../../lib/relative-time";
import { serverUrl } from "../../../lib/session";
import { cacheEpochChanged, currentCacheEpoch, updateCached, useCachedGet } from "../use-cached-api";

type GuideSurface = "OpenAI" | "Anthropic" | "Claude Code" | "Codex";
const GUIDE_SURFACES: readonly GuideSurface[] = ["OpenAI", "Anthropic", "Claude Code", "Codex"];

async function copyText(text: string, label = "Copied") {
  try {
    await navigator.clipboard.writeText(text);
    toast.success(label);
  } catch {
    toast.error("Could not copy to clipboard");
  }
}

function Snippet({ label, code }: { label: string; code: string }) {
  return (
    <div className="space-y-1.5">
      <div className="flex items-center justify-between gap-2">
        <p className="text-sm font-medium text-muted-foreground">{label}</p>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="h-6 px-2 text-sm"
          onClick={() => void copyText(code)}
        >
          <Icon icon={Copy01Icon} className="size-3" /> Copy
        </Button>
      </div>
      <pre className="overflow-x-auto rounded-lg border border-border bg-muted p-3 text-sm leading-relaxed">
        <code>{code}</code>
      </pre>
    </div>
  );
}

function normalizeRoutes(data: AvailableModelsResponse | null): AvailableModelRoute[] {
  if (!data) return [];
  if (Array.isArray(data.routes) && data.routes.length > 0) {
    return data.routes;
  }
  const aliases = data.aliases ?? {};
  return (data.models ?? []).map((model) => ({
    model,
    alias: aliases[model] ?? "",
    context_window: 0,
    monthly_spend_limit_usd: null,
  }));
}

function formatCost(cost: number | null | undefined): string {
  if (cost === null || cost === undefined) return "—";
  if (cost > 0 && cost < 0.01) return `$${cost.toFixed(4)}`;
  return `$${cost.toFixed(2)}`;
}

function formatContextWindow(tokens: number): string {
  if (!tokens || tokens <= 0) return "";
  if (tokens >= 1_000_000) return `${(tokens / 1_000_000).toFixed(tokens % 1_000_000 === 0 ? 0 : 1)}M ctx`;
  if (tokens >= 1_000) return `${Math.round(tokens / 1_000)}k ctx`;
  return `${tokens} ctx`;
}

export function GatewaySection() {
  const keysRes = useCachedGet<{ keys: ApiKeyInfo[] }>(SETTINGS_PATHS.apiKeys);
  const modelsRes = useCachedGet<AvailableModelsResponse>(SETTINGS_PATHS.models);
  const usageRes = useCachedGet<PersonalUsageSummary>(SETTINGS_PATHS.myUsage);

  const keys = keysRes.data?.keys ?? null;
  const routes = normalizeRoutes(modelsRes.data);
  const usage = usageRes.data;

  const [creating, setCreating] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [name, setName] = useState("");
  const [issued, setIssued] = useState<string | null>(null);
  const [revokeTarget, setRevokeTarget] = useState<ApiKeyInfo | null>(null);
  const [revoking, setRevoking] = useState(false);
  const [surface, setSurface] = useState<GuideSurface>("OpenAI");

  const origin = serverUrl().replace(/\/$/, "");
  const gatewayBase = `${origin}/v1`;
  const anthropicBase = origin;
  const exampleKey = "gk_your-key-here";
  const exampleModel = routes[0]?.model ?? "<model-id>";

  const snippets: Record<GuideSurface, { label: string; code: string }[]> = {
    OpenAI: [
      {
        label: "curl",
        code: `curl ${gatewayBase}/chat/completions \\
  -H "Authorization: Bearer ${exampleKey}" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "${exampleModel}",
    "messages": [{"role": "user", "content": "Hello"}]
  }'`,
      },
      {
        label: "Python (openai SDK)",
        code: `from openai import OpenAI

client = OpenAI(base_url="${gatewayBase}", api_key="${exampleKey}")
resp = client.chat.completions.create(
    model="${exampleModel}",
    messages=[{"role": "user", "content": "Hello"}],
)
print(resp.choices[0].message.content)`,
      },
      {
        label: "TypeScript (openai SDK)",
        code: `import OpenAI from "openai";

const client = new OpenAI({
  baseURL: "${gatewayBase}",
  apiKey: "${exampleKey}",
});
const resp = await client.chat.completions.create({
  model: "${exampleModel}",
  messages: [{ role: "user", content: "Hello" }],
});
console.log(resp.choices[0].message.content);`,
      },
      {
        label: "List available models",
        code: `curl ${gatewayBase}/models -H "Authorization: Bearer ${exampleKey}"`,
      },
    ],
    Anthropic: [
      {
        label: "curl",
        code: `curl ${anthropicBase}/v1/messages \\
  -H "x-api-key: ${exampleKey}" \\
  -H "anthropic-version: 2023-06-01" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "${exampleModel}",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Hello"}]
  }'`,
      },
      {
        label: "Python (anthropic SDK)",
        code: `from anthropic import Anthropic

client = Anthropic(base_url="${anthropicBase}", api_key="${exampleKey}")
msg = client.messages.create(
    model="${exampleModel}",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Hello"}],
)
print(msg.content[0].text)`,
      },
      {
        label: "TypeScript (@anthropic-ai/sdk)",
        code: `import Anthropic from "@anthropic-ai/sdk";

const client = new Anthropic({
  baseURL: "${anthropicBase}",
  apiKey: "${exampleKey}",
});
const msg = await client.messages.create({
  model: "${exampleModel}",
  max_tokens: 1024,
  messages: [{ role: "user", content: "Hello" }],
});
console.log(msg.content[0].text);`,
      },
    ],
    "Claude Code": [
      {
        label: "Shell environment",
        code: `export ANTHROPIC_BASE_URL="${anthropicBase}"
export ANTHROPIC_API_KEY="${exampleKey}"
claude --model "${exampleModel}"`,
      },
    ],
    Codex: [
      {
        label: "Shell environment",
        code: `export OPENAI_BASE_URL="${gatewayBase}"
export OPENAI_API_KEY="${exampleKey}"
codex --model "${exampleModel}"`,
      },
    ],
  };

  async function createKey() {
    if (submitting) return;
    setSubmitting(true);
    const epoch = currentCacheEpoch();
    try {
      const res = await createMyApiKey(name.trim() || "api key");
      if (cacheEpochChanged(epoch)) return;
      updateCached<{ keys: ApiKeyInfo[] }>(SETTINGS_PATHS.apiKeys, (prev) => ({
        keys: [...prev.keys, res.key],
      }));
      setIssued(res.plaintext);
      setCreating(false);
      setName("");
      toast.success("API key created");
    } catch (e) {
      toast.error("Could not create API key", {
        description: e instanceof Error ? e.message : String(e),
      });
    } finally {
      setSubmitting(false);
    }
  }

  async function revokeKey() {
    if (!revokeTarget || revoking) return;
    setRevoking(true);
    const target = revokeTarget;
    const epoch = currentCacheEpoch();
    try {
      await revokeMyApiKey(target.id);
      if (cacheEpochChanged(epoch)) return;
      const nowIso = new Date().toISOString();
      updateCached<{ keys: ApiKeyInfo[] }>(SETTINGS_PATHS.apiKeys, (prev) => ({
        keys: prev.keys.map((k) => (k.id === target.id ? { ...k, revoked_at: nowIso } : k)),
      }));
      setRevokeTarget(null);
      toast.success("API key revoked");
    } catch (e) {
      toast.error("Could not revoke API key", {
        description: e instanceof Error ? e.message : String(e),
      });
    } finally {
      setRevoking(false);
    }
  }

  return (
    <div className="space-y-6">
      <PageHeader
        inlineActions
        title="LLM Gateway"
        description="Call your workspace's routed models from scripts, SDKs, Claude Code, and Codex with a personal API key."
        actions={
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-8"
            aria-label="New API key"
            title="New API key"
            onClick={() => setCreating(true)}
          >
            <Icon icon={Add01Icon} />
          </Button>
        }
      />

      <section className="space-y-3">
        <div className="flex items-center justify-between gap-2">
          <h2 className="font-semibold">Personal API keys</h2>
          <Button type="button" variant="outline" size="sm" onClick={() => setCreating(true)}>
            <Icon icon={Add01Icon} className="size-3.5" /> New API key
          </Button>
        </div>

        {keysRes.error && keys === null ? (
          <p role="alert" className="text-sm text-destructive">
            Could not load API keys.
          </p>
        ) : keys === null ? (
          <SkeletonRows rows={2} />
        ) : keys.length === 0 ? (
          <p className="rounded-lg border border-border bg-card p-3 text-sm text-muted-foreground">
            No API keys yet. Create one to grant an external client LLM Gateway access under your account.
          </p>
        ) : (
          <div className="divide-y divide-border border-y border-border">
            {keys.map((k) => (
              <div key={k.id} className="flex items-center justify-between gap-2 py-2.5 text-sm">
                <div className="flex min-w-0 items-center gap-2">
                  <Icon icon={Key01Icon} className="size-3.5 shrink-0 text-muted-foreground" />
                  <div className="min-w-0">
                    <p className="break-words">{k.name}</p>
                    <p className="text-sm text-muted-foreground">
                      <code>{k.prefix}…</code> · created {relativeTime(k.created_at)}
                      {k.revoked_at && ` · revoked ${relativeTime(k.revoked_at)}`}
                    </p>
                  </div>
                </div>
                {k.revoked_at ? (
                  <span className="shrink-0 text-sm text-muted-foreground">Revoked</span>
                ) : (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="shrink-0 text-destructive"
                    onClick={() => setRevokeTarget(k)}
                  >
                    Revoke
                  </Button>
                )}
              </div>
            ))}
          </div>
        )}
      </section>

      <section className="space-y-3 rounded-lg border border-border bg-card p-4">
        <h2 className="font-semibold">Endpoint &amp; usage</h2>
        <dl className="divide-y divide-border text-sm">
          <div className="flex flex-wrap items-center justify-between gap-2 py-2">
            <dt className="text-muted-foreground">OpenAI-compatible Base URL</dt>
            <dd className="flex items-center gap-2">
              <code className="rounded bg-muted px-2 py-0.5 text-sm">{gatewayBase}</code>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="h-6 px-2 text-sm"
                aria-label="Copy gateway Base URL"
                onClick={() => void copyText(gatewayBase, "Base URL copied")}
              >
                <Icon icon={Copy01Icon} className="size-3" /> Copy
              </Button>
            </dd>
          </div>
          <div className="flex flex-wrap items-center justify-between gap-2 py-2">
            <dt className="text-muted-foreground">Anthropic / Claude Code Base URL</dt>
            <dd className="flex items-center gap-2">
              <code className="rounded bg-muted px-2 py-0.5 text-sm">{anthropicBase}</code>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="h-6 px-2 text-sm"
                aria-label="Copy Anthropic Base URL"
                onClick={() => void copyText(anthropicBase, "Anthropic Base URL copied")}
              >
                <Icon icon={Copy01Icon} className="size-3" /> Copy
              </Button>
            </dd>
          </div>
          {usage && (
            <div className="flex flex-wrap items-center justify-between gap-2 py-2">
              <dt className="text-muted-foreground">Your personal usage (this month)</dt>
              <dd className="tabular-nums text-foreground">
                {usage.month_requests.toLocaleString()} req · {usage.month_tokens.toLocaleString()} tokens ·{" "}
                {formatCost(usage.month_cost_usd)}
              </dd>
            </div>
          )}
        </dl>
      </section>

      <section className="space-y-3 rounded-lg border border-border bg-card p-4">
        <div className="flex items-center justify-between gap-2">
          <h2 className="font-semibold">Available models</h2>
          <span className="text-sm text-muted-foreground">Click a model ID to copy</span>
        </div>
        {modelsRes.error && modelsRes.data === null ? (
          <p role="alert" className="text-sm text-destructive">
            Could not load available models.
          </p>
        ) : modelsRes.data === null ? (
          <SkeletonRows rows={2} />
        ) : routes.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            No enabled models configured yet. Ask a workspace admin to enable model routes in Organization settings.
          </p>
        ) : (
          <div className="divide-y divide-border border-y border-border">
            {routes.map((rt) => {
              const ctxLabel = formatContextWindow(rt.context_window);
              const showAlias = rt.alias && rt.alias !== rt.model;
              return (
                <div key={rt.model} className="flex flex-wrap items-center justify-between gap-2 py-2 text-sm">
                  <div className="flex min-w-0 flex-wrap items-center gap-2">
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="h-7 gap-1.5 px-2 font-mono text-sm"
                      onClick={() => void copyText(rt.model, `Copied ${rt.model}`)}
                    >
                      <span>{rt.model}</span>
                      <Icon icon={Copy01Icon} className="size-3 text-muted-foreground" />
                    </Button>
                    {showAlias && <span className="text-sm text-muted-foreground">{rt.alias}</span>}
                  </div>
                  <div className="flex items-center gap-1.5 text-sm text-muted-foreground">
                    {ctxLabel && <span>{ctxLabel}</span>}
                    {ctxLabel && rt.monthly_spend_limit_usd != null && <span aria-hidden="true">·</span>}
                    {rt.monthly_spend_limit_usd != null && <span>Cap ${rt.monthly_spend_limit_usd}/mo</span>}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </section>

      <section className="space-y-3 rounded-lg border border-border bg-card p-4">
        <div className="space-y-1">
          <h2 className="font-semibold">How to connect</h2>
          <p className="text-sm text-muted-foreground">
            OpenAI-compatible clients use <code>/v1</code>; Anthropic clients use your workspace root URL (the SDK
            appends <code>/v1/messages</code>).
          </p>
        </div>
        <div className="flex flex-wrap gap-1.5" role="tablist" aria-label="Gateway client examples">
          {GUIDE_SURFACES.map((item) => (
            <Button
              key={item}
              type="button"
              size="sm"
              role="tab"
              aria-selected={surface === item}
              variant={surface === item ? "default" : "outline"}
              onClick={() => setSurface(item)}
            >
              {item}
            </Button>
          ))}
        </div>
        <div className="space-y-4">
          {snippets[surface].map((ex) => (
            <Snippet key={ex.label} label={ex.label} code={ex.code} />
          ))}
        </div>
      </section>

      <Dialog open={creating} onOpenChange={setCreating}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>New API key</DialogTitle>
            <DialogDescription>Give the key a name you will recognize later (e.g. what uses it).</DialogDescription>
          </DialogHeader>
          <Input
            autoFocus
            placeholder="my scripts"
            value={name}
            onChange={(e) => setName(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && void createKey()}
          />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => setCreating(false)}>
              Cancel
            </Button>
            <Button type="button" disabled={submitting} onClick={() => void createKey()}>
              {submitting ? "Creating…" : "Create"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={issued !== null} onOpenChange={() => setIssued(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Copy your API key</DialogTitle>
            <DialogDescription>This is the only time the full key is shown — store it now.</DialogDescription>
          </DialogHeader>
          <code className="block break-all rounded-lg border border-border bg-muted p-3 text-sm select-all">
            {issued}
          </code>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => setIssued(null)}>
              Done
            </Button>
            <Button type="button" onClick={() => void copyText(issued ?? "", "Copied to clipboard")}>
              Copy
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog open={revokeTarget !== null} onOpenChange={() => setRevokeTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Revoke “{revokeTarget?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              Clients using this key immediately lose gateway access. This cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={revoking}
              onClick={() => void revokeKey()}
            >
              {revoking ? "Revoking…" : "Revoke"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
