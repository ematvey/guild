import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AlertCircle,
  CheckCircle2,
  KeyRound,
  Plus,
  RefreshCw,
  Search,
  ShieldCheck,
  Trash2,
  Users,
  Wrench,
} from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../client/src/components/page-header";
import { Field } from "../../../client/src/views/settings/components/field";
import {
  deleteIntegration,
  getAccessMatrix,
  listAudit,
  listCatalog,
  listIntegrations,
  listOrgTeams,
  probeIntegration,
  upsertIntegration,
  type AccessMatrixEntry,
  type AuditEventRow,
  type CatalogEntry,
  type IntegrationRow,
  type OrgTeamRow,
  type TeamGrant,
  type ToolCuration,
} from "./gateway-api";

type TabId = "installed" | "catalog" | "access" | "audit";

export function IntegrationsSection({
  detail,
  onDetailChange,
}: {
  detail: string | null;
  onDetailChange: (detail: string | null) => void;
}) {
  const [integrations, setIntegrations] = useState<IntegrationRow[] | null>(null);
  const [teams, setTeams] = useState<OrgTeamRow[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [draftFromCatalog, setDraftFromCatalog] = useState<CatalogEntry | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [intRes, teamRes] = await Promise.all([
        listIntegrations(),
        listOrgTeams().catch(() => ({ teams: [] as OrgTeamRow[] })),
      ]);
      setIntegrations(intRes.integrations ?? []);
      setTeams(teamRes.teams ?? []);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const activeTab: TabId = detail === "catalog" || detail === "access" || detail === "audit" ? detail : "installed";

  const editingSlug =
    detail !== null && detail !== "catalog" && detail !== "access" && detail !== "audit" ? detail : null;

  const editingRow = useMemo(
    () => (editingSlug && integrations ? (integrations.find((i) => i.name === editingSlug) ?? null) : null),
    [editingSlug, integrations],
  );

  if (editingSlug !== null) {
    return (
      <IntegrationEditor
        slug={editingSlug === "new" ? "" : editingSlug}
        existing={editingRow}
        catalogSeed={editingSlug === "new" ? draftFromCatalog : null}
        teams={teams}
        onBack={() => {
          setDraftFromCatalog(null);
          onDetailChange(null);
        }}
        onSaved={async (savedSlug) => {
          setDraftFromCatalog(null);
          await load();
          onDetailChange(savedSlug);
        }}
        onDeleted={async () => {
          await load();
          onDetailChange(null);
        }}
      />
    );
  }

  return (
    <div className="space-y-6">
      <PageHeader
        variant="section"
        title="Integrations"
        description="Configure MCP servers, curate tools, set Keycloak Team access & required personal connections, and inspect who can reach which tool."
        actions={
          <div className="flex items-center gap-2">
            <Button variant="outline" size="sm" onClick={() => onDetailChange("catalog")}>
              Browse catalog
            </Button>
            <Button
              size="sm"
              onClick={() => {
                setDraftFromCatalog(null);
                onDetailChange("new");
              }}
            >
              <Plus className="size-4" /> Custom MCP
            </Button>
          </div>
        }
        tabs={
          <div role="tablist" aria-label="Integrations sections" className="-mb-1.5 mt-3 flex flex-wrap gap-1">
            {(
              [
                { id: "installed", label: `Installed (${integrations?.length ?? 0})` },
                { id: "catalog", label: "Catalog" },
                { id: "access", label: "Member access matrix" },
                { id: "audit", label: "Audit log" },
              ] as const
            ).map((t) => {
              const selected = activeTab === t.id;
              return (
                <button
                  key={t.id}
                  type="button"
                  role="tab"
                  aria-selected={selected}
                  onClick={() => onDetailChange(t.id === "installed" ? null : t.id)}
                  className={`border-b-2 px-2.5 py-1.5 text-sm font-medium transition-colors ${
                    selected
                      ? "border-foreground text-foreground"
                      : "border-transparent text-muted-foreground hover:text-foreground"
                  }`}
                >
                  {t.label}
                </button>
              );
            })}
          </div>
        }
      />

      {error && (
        <div
          role="alert"
          className="flex items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-sm text-destructive"
        >
          <AlertCircle className="size-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {activeTab === "installed" && (
        <InstalledTab
          integrations={integrations}
          loading={loading}
          onOpen={(slug) => onDetailChange(slug)}
          onBrowseCatalog={() => onDetailChange("catalog")}
        />
      )}
      {activeTab === "catalog" && (
        <CatalogTab
          installedSlugs={new Set((integrations ?? []).map((i) => i.name))}
          onInstall={(entry) => {
            setDraftFromCatalog(entry);
            onDetailChange("new");
          }}
        />
      )}
      {activeTab === "access" && <AccessMatrixTab />}
      {activeTab === "audit" && <AuditTab />}
    </div>
  );
}

function InstalledTab({
  integrations,
  loading,
  onOpen,
  onBrowseCatalog,
}: {
  integrations: IntegrationRow[] | null;
  loading: boolean;
  onOpen: (slug: string) => void;
  onBrowseCatalog: () => void;
}) {
  if (loading && integrations === null) return <SkeletonRows rows={4} />;
  if (!integrations || integrations.length === 0) {
    return (
      <EmptyState
        icon={Wrench}
        title="No integrations configured yet"
        hint="Install an MCP integration from the catalog or connect a custom internal MCP endpoint."
        action={
          <Button size="sm" onClick={onBrowseCatalog}>
            Open catalog
          </Button>
        }
      />
    );
  }
  return (
    <div className="divide-y divide-border rounded-lg border border-border bg-card">
      {integrations.map((it) => {
        const reqTeams = Object.entries(it.team_grants ?? {})
          .filter(([, g]) => g.required)
          .map(([name]) => name);
        return (
          <button
            key={it.name}
            type="button"
            onClick={() => onOpen(it.name)}
            className="flex w-full items-center justify-between gap-4 px-4 py-3 text-left transition-colors hover:bg-muted/50"
          >
            <div className="min-w-0 flex-1 space-y-1">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-medium text-sm text-foreground">{it.label || it.name}</span>
                <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
                  {it.name}
                </code>
                <Badge variant={it.mode === "per_user_oauth" ? "secondary" : "outline"}>
                  {it.mode === "per_user_oauth" ? "Per-user OAuth" : "Shared org key"}
                </Badge>
                {!it.enabled && <Badge variant="outline">Disabled</Badge>}
                {it.last_probe_status === "ok" && (
                  <span className="inline-flex items-center gap-1 text-xs text-emerald-700 dark:text-emerald-400">
                    <CheckCircle2 className="size-3.5" /> {it.discovered_tools?.length ?? 0} tools
                  </span>
                )}
                {it.last_probe_status === "error" && (
                  <span className="inline-flex items-center gap-1 text-xs text-destructive">
                    <AlertCircle className="size-3.5" /> Probe error
                  </span>
                )}
              </div>
              <div className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
                <span className="truncate font-mono">{it.url}</span>
                <span>Audience: {it.audience_mode}</span>
                {reqTeams.length > 0 && <span>Required for teams: {reqTeams.join(", ")}</span>}
              </div>
            </div>
            <span className="text-xs font-medium text-primary">Configure</span>
          </button>
        );
      })}
    </div>
  );
}

function CatalogTab({
  installedSlugs,
  onInstall,
}: {
  installedSlugs: Set<string>;
  onInstall: (entry: CatalogEntry) => void;
}) {
  const [entries, setEntries] = useState<CatalogEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const [q, setQ] = useState("");
  const [category, setCategory] = useState("all");

  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    listCatalog("", "")
      .then((res) => {
        if (!cancelled) setEntries(res.entries ?? []);
      })
      .catch((e) => toast.error(e instanceof Error ? e.message : String(e)))
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const categories = useMemo(() => {
    const s = new Set<string>();
    for (const e of entries) if (e.category) s.add(e.category);
    return Array.from(s).sort();
  }, [entries]);

  const filtered = useMemo(() => {
    const needle = q.trim().toLowerCase();
    return entries.filter((e) => {
      if (category !== "all" && e.category !== category) return false;
      if (!needle) return true;
      return (
        e.name.toLowerCase().includes(needle) ||
        e.key.toLowerCase().includes(needle) ||
        e.short_description.toLowerCase().includes(needle)
      );
    });
  }, [entries, q, category]);

  if (loading) return <SkeletonRows rows={6} />;

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-[16rem] flex-1">
          <Search className="pointer-events-none absolute left-2.5 top-2.5 size-4 text-muted-foreground" />
          <Input
            value={q}
            onChange={(e) => setQ(e.target.value)}
            placeholder="Search integrations (GitHub, Linear, Sentry, Notion…)"
            className="pl-8"
          />
        </div>
        <Select value={category} onValueChange={setCategory}>
          <SelectTrigger className="w-48">
            <SelectValue placeholder="All categories" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">All categories ({entries.length})</SelectItem>
            {categories.map((c) => (
              <SelectItem key={c} value={c}>
                {c}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>

      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
        {filtered.map((entry) => {
          const installed = installedSlugs.has(entry.key);
          return (
            <div
              key={entry.key}
              className="flex flex-col justify-between gap-3 rounded-lg border border-border bg-card p-4"
            >
              <div className="space-y-1.5">
                <div className="flex items-start justify-between gap-2">
                  <div className="min-w-0">
                    <div className="truncate font-medium text-sm text-foreground">{entry.name}</div>
                    <div className="text-xs text-muted-foreground">{entry.category}</div>
                  </div>
                  <Badge variant={entry.default_mode === "per_user_oauth" ? "secondary" : "outline"}>
                    {entry.default_mode === "per_user_oauth" ? "Per-user OAuth" : "Shared"}
                  </Badge>
                </div>
                <p className="line-clamp-3 text-xs text-muted-foreground">{entry.short_description}</p>
                {entry.static_oauth_required && (
                  <p className="text-xs text-amber-700 dark:text-amber-400">
                    Requires static OAuth app credentials (client ID &amp; secret).
                  </p>
                )}
              </div>
              <div className="flex items-center justify-between gap-2 pt-1">
                <code className="truncate font-mono text-xs text-muted-foreground">{entry.key}</code>
                <Button size="sm" variant={installed ? "outline" : "default"} onClick={() => onInstall(entry)}>
                  {installed ? "Add instance" : "Install"}
                </Button>
              </div>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function AccessMatrixTab() {
  const [members, setMembers] = useState<AccessMatrixEntry[] | null>(null);
  const [filter, setFilter] = useState("");
  const [loading, setLoading] = useState(true);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await getAccessMatrix();
      setMembers(res.members ?? []);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const filtered = useMemo(() => {
    const q = filter.trim().toLowerCase();
    return (members ?? []).filter((m) => {
      if (!q) return true;
      return (
        m.email.toLowerCase().includes(q) ||
        (m.display_name ?? "").toLowerCase().includes(q) ||
        m.teams.some((t) => t.toLowerCase().includes(q)) ||
        m.tools.some((tl) => tl.tool.toLowerCase().includes(q) || tl.integration.toLowerCase().includes(q))
      );
    });
  }, [members, filter]);

  if (loading && members === null) return <SkeletonRows rows={5} />;

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="relative min-w-[16rem] flex-1">
          <Search className="pointer-events-none absolute left-2.5 top-2.5 size-4 text-muted-foreground" />
          <Input
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            placeholder="Filter by member, Keycloak team, integration, or tool…"
            className="pl-8"
          />
        </div>
        <Button variant="outline" size="sm" onClick={() => void load()}>
          <RefreshCw className="size-3.5" /> Refresh
        </Button>
      </div>
      <p className="text-xs text-muted-foreground">
        Keycloak owns team memberships and roles (read-only in Guild). This matrix computes every Member’s effective
        reachable tools across all configured integrations and flags missing required personal connections.
      </p>
      <div className="divide-y divide-border rounded-lg border border-border bg-card">
        {filtered.map((m) => (
          <div key={m.user_id} className="space-y-2 p-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-medium text-sm text-foreground">{m.display_name || m.email}</span>
                <span className="text-xs text-muted-foreground">{m.email}</span>
                <Badge variant={m.role === "admin" ? "default" : "outline"}>{m.role}</Badge>
                {m.teams.map((t) => (
                  <Badge key={t} variant="secondary">
                    <Users className="mr-1 size-3" /> {t}
                  </Badge>
                ))}
              </div>
              {m.missing_required.length > 0 ? (
                <Badge variant="destructive">Missing required: {m.missing_required.join(", ")}</Badge>
              ) : (
                <span className="inline-flex items-center gap-1 text-xs text-emerald-700 dark:text-emerald-400">
                  <ShieldCheck className="size-3.5" /> All required connected
                </span>
              )}
            </div>
            {m.tools.length === 0 ? (
              <p className="text-xs text-muted-foreground">No tools currently reachable.</p>
            ) : (
              <div className="flex flex-wrap gap-1.5">
                {m.tools.map((tl) => (
                  <span
                    key={`${tl.integration}:${tl.tool}`}
                    className="inline-flex items-center gap-1 rounded border border-border bg-background px-2 py-0.5 text-xs"
                    title={`Integration: ${tl.integration_label} • Class: ${tl.class} • Status: ${tl.connection_status}`}
                  >
                    <code className="font-mono text-foreground">
                      {tl.integration}/{tl.tool}
                    </code>
                    <span className="text-muted-foreground">({tl.class})</span>
                    {tl.connection_status !== "connected" && tl.connection_status !== "org_managed" && (
                      <span className="text-amber-700 dark:text-amber-400">· {tl.connection_status}</span>
                    )}
                  </span>
                ))}
              </div>
            )}
          </div>
        ))}
        {filtered.length === 0 && (
          <div className="p-6 text-center text-sm text-muted-foreground">No matching members found.</div>
        )}
      </div>
    </div>
  );
}

function AuditTab() {
  const [events, setEvents] = useState<AuditEventRow[] | null>(null);
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    listAudit("", 100)
      .then((res) => setEvents(res.events ?? []))
      .catch((e) => toast.error(e instanceof Error ? e.message : String(e)))
      .finally(() => setLoading(false));
  }, []);

  if (loading && events === null) return <SkeletonRows rows={5} />;
  if (!events || events.length === 0) {
    return (
      <EmptyState
        icon={ShieldCheck}
        title="No tool audit events yet"
        hint="Every MCP, Agent, and App tool invocation through Guild Gateway is recorded here."
      />
    );
  }
  return (
    <div className="overflow-x-auto rounded-lg border border-border bg-card">
      <table className="w-full text-left text-xs">
        <thead className="border-b border-border bg-muted/40 text-muted-foreground">
          <tr>
            <th className="px-3 py-2 font-medium">Time</th>
            <th className="px-3 py-2 font-medium">Member</th>
            <th className="px-3 py-2 font-medium">Integration / Tool</th>
            <th className="px-3 py-2 font-medium">Via</th>
            <th className="px-3 py-2 font-medium">Outcome</th>
            <th className="px-3 py-2 font-medium">Latency</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-border">
          {events.map((ev) => (
            <tr key={ev.id}>
              <td className="whitespace-nowrap px-3 py-2 text-muted-foreground">
                {new Date(ev.created_at).toLocaleString()}
              </td>
              <td className="px-3 py-2 text-foreground">{ev.user_email || "bot"}</td>
              <td className="px-3 py-2 font-mono text-foreground">
                {ev.integration_name}/{ev.tool_name}
              </td>
              <td className="px-3 py-2">
                <Badge variant="outline">{ev.via}</Badge>
              </td>
              <td className="px-3 py-2">
                <span className={ev.outcome === "ok" ? "text-emerald-700 dark:text-emerald-400" : "text-destructive"}>
                  {ev.outcome}
                </span>
                {ev.error_text && <span className="ml-2 text-muted-foreground">{ev.error_text}</span>}
              </td>
              <td className="px-3 py-2 text-muted-foreground">{ev.latency_ms}ms</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function IntegrationEditor({
  slug: initialSlug,
  existing,
  catalogSeed,
  teams,
  onBack,
  onSaved,
  onDeleted,
}: {
  slug: string;
  existing: IntegrationRow | null;
  catalogSeed: CatalogEntry | null;
  teams: OrgTeamRow[];
  onBack: () => void;
  onSaved: (slug: string) => Promise<void>;
  onDeleted: () => Promise<void>;
}) {
  const isNew = existing === null;
  const [slug, setSlug] = useState(initialSlug || catalogSeed?.key || "");
  const [kind, setKind] = useState(existing?.kind ?? catalogSeed?.key ?? "custom");
  const [label, setLabel] = useState(existing?.label ?? catalogSeed?.name ?? "");
  const [mode, setMode] = useState<"shared" | "per_user_oauth">(
    existing?.mode ?? catalogSeed?.default_mode ?? "shared",
  );
  const [url, setUrl] = useState(existing?.url ?? catalogSeed?.fixed_url ?? "");
  const [enabled, setEnabled] = useState(existing?.enabled ?? true);
  const [audienceMode, setAudienceMode] = useState<"admins" | "org" | "team">(existing?.audience_mode ?? "admins");
  const [audienceCeiling, setAudienceCeiling] = useState<"read" | "write">(existing?.audience_ceiling ?? "read");
  const [teamGrants, setTeamGrants] = useState<Record<string, TeamGrant>>(existing?.team_grants ?? {});
  const [toolCuration, setToolCuration] = useState<Record<string, ToolCuration>>(existing?.tool_curation ?? {});
  const [oauthClientId, setOauthClientId] = useState(existing?.oauth_config?.client_id ?? "");
  const [oauthClientSecret, setOauthClientSecret] = useState("");
  const [oauthScopes, setOauthScopes] = useState((existing?.oauth_config?.scopes ?? []).join(" "));
  const [oauthAuthUrl, setOauthAuthUrl] = useState(existing?.oauth_config?.authorization_url ?? "");
  const [oauthTokenUrl, setOauthTokenUrl] = useState(existing?.oauth_config?.token_url ?? "");
  const [sharedHeaderName, setSharedHeaderName] = useState("Authorization");
  const [sharedHeaderValue, setSharedHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);
  const [probing, setProbing] = useState(false);

  const toggleTeam = (teamName: string, included: boolean) => {
    setTeamGrants((prev) => {
      const next = { ...prev };
      if (!included) {
        delete next[teamName];
      } else {
        next[teamName] = next[teamName] ?? { ceiling: "read", required: false };
      }
      return next;
    });
  };

  const updateTeamGrant = (teamName: string, patch: Partial<TeamGrant>) => {
    setTeamGrants((prev) => ({
      ...prev,
      [teamName]: { ...(prev[teamName] ?? { ceiling: "read", required: false }), ...patch },
    }));
  };

  const updateTool = (toolName: string, patch: Partial<ToolCuration>) => {
    setToolCuration((prev) => ({
      ...prev,
      [toolName]: { ...(prev[toolName] ?? {}), ...patch },
    }));
  };

  const save = async () => {
    const cleanSlug = slug.trim().toLowerCase();
    if (!cleanSlug) {
      toast.error("Slug is required (e.g. github, linear, grafana)");
      return;
    }
    setSaving(true);
    try {
      const secrets: Record<string, string> = {};
      if (mode === "shared" && sharedHeaderName.trim() && sharedHeaderValue.trim()) {
        secrets[sharedHeaderName.trim()] = sharedHeaderValue.trim();
      }
      if (mode === "per_user_oauth" && oauthClientSecret.trim()) {
        secrets["oauth_client_secret"] = oauthClientSecret.trim();
      }
      await upsertIntegration(cleanSlug, {
        kind: kind.trim() || "custom",
        label: label.trim() || cleanSlug,
        mode,
        url: url.trim(),
        enabled,
        audience_mode: audienceMode,
        audience_ceiling: audienceCeiling,
        team_grants: teamGrants,
        tool_curation: toolCuration,
        oauth_config:
          mode === "per_user_oauth"
            ? {
                client_id: oauthClientId.trim() || undefined,
                scopes: oauthScopes.trim() ? oauthScopes.trim().split(/\s+/) : undefined,
                authorization_url: oauthAuthUrl.trim() || undefined,
                token_url: oauthTokenUrl.trim() || undefined,
                static_oauth_required:
                  catalogSeed?.static_oauth_required ?? existing?.oauth_config?.static_oauth_required,
              }
            : undefined,
        secrets: Object.keys(secrets).length > 0 ? secrets : undefined,
      });
      setSharedHeaderValue("");
      setOauthClientSecret("");
      toast.success(`Saved integration "${cleanSlug}"`);
      await onSaved(cleanSlug);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  const runProbe = async () => {
    if (!existing) return;
    setProbing(true);
    try {
      const res = await probeIntegration(existing.name);
      if (res.ok) {
        toast.success(`Discovered ${res.tools?.length ?? 0} tools from ${existing.name}`);
        await onSaved(existing.name);
      } else {
        toast.error(res.error || "Probe failed");
      }
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setProbing(false);
    }
  };

  const remove = async () => {
    if (!existing) return;
    if (!window.confirm(`Delete integration "${existing.name}" and all member connections for it?`)) return;
    try {
      await deleteIntegration(existing.name);
      toast.success(`Deleted "${existing.name}"`);
      await onDeleted();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    }
  };

  return (
    <div className="space-y-6">
      <PageHeader
        variant="section"
        title={isNew ? `Install ${catalogSeed?.name ?? "Integration"}` : existing.label || existing.name}
        description="Secrets are encrypted exclusively inside guild-gateway and never exposed to guild-server."
        back={{ label: "Integrations", onClick: onBack }}
        actions={
          <div className="flex items-center gap-2">
            {!isNew && (
              <>
                <Button variant="outline" size="sm" onClick={() => void runProbe()} disabled={probing}>
                  <RefreshCw className={`size-3.5 ${probing ? "animate-spin" : ""}`} /> Test &amp; probe tools
                </Button>
                <Button variant="ghost" size="sm" className="text-destructive" onClick={() => void remove()}>
                  <Trash2 className="size-3.5" /> Delete
                </Button>
              </>
            )}
            <Button size="sm" onClick={() => void save()} disabled={saving}>
              {saving ? "Saving…" : "Save changes"}
            </Button>
          </div>
        }
      />

      <div className="grid gap-4 rounded-lg border border-border bg-card p-4 sm:grid-cols-2">
        <Field label="Slug" hint="Lowercase identifier used to namespace tools (e.g. github, linear).">
          <Input value={slug} onChange={(e) => setSlug(e.target.value)} disabled={!isNew} placeholder="github" />
        </Field>
        <Field label="Display label">
          <Input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="GitHub" />
        </Field>
        <Field label="Upstream MCP URL" hint="HTTPS Streamable HTTP MCP endpoint.">
          <Input value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://mcp.example.com/mcp" />
        </Field>
        <Field label="Authentication mode">
          <Select value={mode} onValueChange={(v) => setMode(v as "shared" | "per_user_oauth")}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="shared">Shared org credential (service account)</SelectItem>
              <SelectItem value="per_user_oauth">Per-user OAuth 2.1 (members connect own account)</SelectItem>
            </SelectContent>
          </Select>
        </Field>
        <Field label="Catalog kind">
          <Input value={kind} onChange={(e) => setKind(e.target.value)} placeholder="custom" />
        </Field>
        <Field label="Status">
          <label className="flex items-center gap-2 pt-1.5 text-sm">
            <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
            <span>Integration enabled</span>
          </label>
        </Field>
      </div>

      {mode === "shared" ? (
        <div className="space-y-3 rounded-lg border border-border bg-card p-4">
          <div className="flex items-center gap-2 font-medium text-sm">
            <KeyRound className="size-4 text-muted-foreground" /> Shared credentials (write-only)
          </div>
          {existing && existing.secret_keys.length > 0 && (
            <p className="text-xs text-muted-foreground">
              Stored encrypted headers: {existing.secret_keys.join(", ")}. Leave blank to keep existing values.
            </p>
          )}
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="Header name">
              <Input value={sharedHeaderName} onChange={(e) => setSharedHeaderName(e.target.value)} />
            </Field>
            <Field label="Header value (encrypted on save)">
              <Input
                type="password"
                value={sharedHeaderValue}
                onChange={(e) => setSharedHeaderValue(e.target.value)}
                placeholder="Bearer …"
              />
            </Field>
          </div>
        </div>
      ) : (
        <div className="space-y-3 rounded-lg border border-border bg-card p-4">
          <div className="flex items-center gap-2 font-medium text-sm">
            <KeyRound className="size-4 text-muted-foreground" /> OAuth 2.1 configuration
          </div>
          <p className="text-xs text-muted-foreground">
            Servers supporting MCP OAuth 2.1 Dynamic Client Registration (RFC 7591) work with empty Client ID/Secret.
            For Static OAuth apps (e.g. GitHub, Slack, Google), enter your self-hosted OAuth app credentials below.
          </p>
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="Client ID (optional for DCR)">
              <Input value={oauthClientId} onChange={(e) => setOauthClientId(e.target.value)} />
            </Field>
            <Field label="Client Secret (write-only)">
              <Input
                type="password"
                value={oauthClientSecret}
                onChange={(e) => setOauthClientSecret(e.target.value)}
                placeholder={existing?.secret_keys.includes("oauth_client_secret") ? "•••••• (stored)" : ""}
              />
            </Field>
            <Field label="Scopes (space-separated)">
              <Input value={oauthScopes} onChange={(e) => setOauthScopes(e.target.value)} placeholder="read:user" />
            </Field>
            <Field label="Authorization URL override (optional)">
              <Input value={oauthAuthUrl} onChange={(e) => setOauthAuthUrl(e.target.value)} />
            </Field>
            <Field label="Token URL override (optional)">
              <Input value={oauthTokenUrl} onChange={(e) => setOauthTokenUrl(e.target.value)} />
            </Field>
          </div>
        </div>
      )}

      <div className="space-y-4 rounded-lg border border-border bg-card p-4">
        <div className="flex items-center gap-2 font-medium text-sm">
          <Users className="size-4 text-muted-foreground" /> Keycloak Team Audience &amp; Required Onboarding
        </div>
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label="Audience mode">
            <Select value={audienceMode} onValueChange={(v) => setAudienceMode(v as "admins" | "org" | "team")}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="admins">Admins only</SelectItem>
                <SelectItem value="org">Whole organization</SelectItem>
                <SelectItem value="team">Specific Keycloak teams</SelectItem>
              </SelectContent>
            </Select>
          </Field>
          <Field label="Default ceiling">
            <Select value={audienceCeiling} onValueChange={(v) => setAudienceCeiling(v as "read" | "write")}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="read">Read-only (safe tools)</SelectItem>
                <SelectItem value="write">Read &amp; write</SelectItem>
              </SelectContent>
            </Select>
          </Field>
        </div>

        <div className="space-y-2">
          <div className="text-xs font-medium text-muted-foreground">
            Per-Team grants (teams synced read-only from Keycloak)
          </div>
          {teams.length === 0 ? (
            <p className="text-xs text-muted-foreground">No Keycloak teams synced yet.</p>
          ) : (
            <div className="divide-y divide-border rounded border border-border">
              {teams.map((t) => {
                const grant = teamGrants[t.name];
                const granted = grant !== undefined;
                return (
                  <div key={t.id} className="flex flex-wrap items-center justify-between gap-3 px-3 py-2 text-xs">
                    <label className="flex items-center gap-2 font-medium text-foreground">
                      <input type="checkbox" checked={granted} onChange={(e) => toggleTeam(t.name, e.target.checked)} />
                      <span>{t.name}</span>
                    </label>
                    {granted && (
                      <div className="flex flex-wrap items-center gap-3">
                        <Select
                          value={grant.ceiling}
                          onValueChange={(v) => updateTeamGrant(t.name, { ceiling: v as "read" | "write" })}
                        >
                          <SelectTrigger className="h-7 w-32 text-xs">
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            <SelectItem value="read">Read only</SelectItem>
                            <SelectItem value="write">Read &amp; write</SelectItem>
                          </SelectContent>
                        </Select>
                        {mode === "per_user_oauth" && (
                          <label className="flex items-center gap-1.5 text-foreground">
                            <input
                              type="checkbox"
                              checked={Boolean(grant.required)}
                              onChange={(e) => updateTeamGrant(t.name, { required: e.target.checked })}
                            />
                            <span>Required for team (onboarding &amp; badge)</span>
                          </label>
                        )}
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </div>

      {existing && (
        <div className="space-y-3 rounded-lg border border-border bg-card p-4">
          <div className="flex items-center justify-between gap-2">
            <div className="font-medium text-sm">
              Discovered tools &amp; curation ({existing.discovered_tools?.length ?? 0})
            </div>
            <span className="text-xs text-muted-foreground">
              Only enabled read-class tools (not marked always-ask) may be used in Apps.
            </span>
          </div>
          {!existing.discovered_tools || existing.discovered_tools.length === 0 ? (
            <p className="text-xs text-muted-foreground">
              Run “Test &amp; probe tools” to discover upstream MCP tools.
            </p>
          ) : (
            <div className="divide-y divide-border rounded border border-border">
              {existing.discovered_tools.map((tl) => {
                const cur = toolCuration[tl.name] ?? {};
                const isEnabled = cur.enabled ?? true;
                const effClass = cur.class ?? tl.class;
                const alwaysAsk = Boolean(cur.always_ask);
                return (
                  <div key={tl.name} className="flex flex-wrap items-center justify-between gap-3 px-3 py-2 text-xs">
                    <div className="min-w-0 flex-1">
                      <div className="font-mono font-medium text-foreground">{tl.name}</div>
                      {tl.description && <div className="truncate text-muted-foreground">{tl.description}</div>}
                    </div>
                    <div className="flex items-center gap-3">
                      <label className="flex items-center gap-1">
                        <input
                          type="checkbox"
                          checked={isEnabled}
                          onChange={(e) => updateTool(tl.name, { enabled: e.target.checked })}
                        />
                        <span>Enabled</span>
                      </label>
                      <Select
                        value={effClass}
                        onValueChange={(v) => updateTool(tl.name, { class: v as "read" | "write" | "admin" })}
                      >
                        <SelectTrigger className="h-7 w-24 text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="read">read</SelectItem>
                          <SelectItem value="write">write</SelectItem>
                          <SelectItem value="admin">admin</SelectItem>
                        </SelectContent>
                      </Select>
                      <label className="flex items-center gap-1">
                        <input
                          type="checkbox"
                          checked={alwaysAsk}
                          onChange={(e) => updateTool(tl.name, { always_ask: e.target.checked })}
                        />
                        <span>Always ask</span>
                      </label>
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      )}
    </div>
  );
}
