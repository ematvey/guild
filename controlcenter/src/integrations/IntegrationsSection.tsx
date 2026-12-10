// Restored two-pane Control Center Integrations interface backed by guild-gateway:
// left searchable pane (Installed / Catalog + Member access & Audit views) and
// wide right detail pane (installed integration with EnableSwitch & Overview /
// Configuration / Access / Tools / Audit tabs, catalog landing page, or custom MCP).

import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AlertCircle,
  ArrowLeft,
  CheckCircle2,
  KeyRound,
  Plug,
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
import { useIsMobile } from "@guild/ui/hooks/use-mobile";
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

type InstalledTab = "overview" | "configuration" | "access" | "tools" | "audit";

type ParsedDetail =
  | { kind: "installed"; slug: string | null; tab: InstalledTab }
  | { kind: "catalog"; key: string | null }
  | { kind: "new"; seedKey: string | null }
  | { kind: "access-matrix" }
  | { kind: "audit" };

function parseDetail(detail: string | null): ParsedDetail {
  if (!detail) return { kind: "installed", slug: null, tab: "overview" };
  if (detail === "access") return { kind: "access-matrix" };
  if (detail === "audit") return { kind: "audit" };
  if (detail === "new") return { kind: "new", seedKey: null };
  if (detail.startsWith("new/")) return { kind: "new", seedKey: detail.slice(4) || null };
  if (detail === "catalog") return { kind: "catalog", key: null };
  if (detail.startsWith("catalog/")) return { kind: "catalog", key: detail.slice(8) || null };
  const [slug, rawTab] = detail.split("/", 2);
  const tab: InstalledTab =
    rawTab === "configuration" || rawTab === "access" || rawTab === "tools" || rawTab === "audit" ? rawTab : "overview";
  return { kind: "installed", slug, tab };
}

function BrandMark({ iconUrl, label, size = "size-8" }: { iconUrl?: string; label: string; size?: string }) {
  const [failed, setFailed] = useState(false);
  if (iconUrl && !failed) {
    return (
      <span
        className={`flex ${size} shrink-0 items-center justify-center overflow-hidden rounded-md border border-border bg-background`}
      >
        <img src={iconUrl} alt="" className="size-5 object-contain" onError={() => setFailed(true)} />
      </span>
    );
  }
  const initial = (label || "?").slice(0, 1).toUpperCase();
  return (
    <span
      className={`flex ${size} shrink-0 items-center justify-center rounded-md border border-border bg-background text-xs font-semibold text-muted-foreground`}
    >
      {initial}
    </span>
  );
}

function StatusDot({ row }: { row: IntegrationRow }) {
  const cls = !row.enabled
    ? "border border-muted-foreground/50"
    : row.last_probe_status === "error"
      ? "bg-destructive"
      : row.last_probe_status === "ok"
        ? "bg-emerald-500"
        : "bg-amber-500";
  return <span aria-hidden="true" className={`inline-block size-2 shrink-0 rounded-full ${cls}`} />;
}

function statusSummary(row: IntegrationRow): string {
  if (!row.enabled) return "Off";
  if (row.last_probe_status === "error") return "Connection error";
  const tools = row.discovered_tools?.length ?? 0;
  const mode = row.mode === "per_user_oauth" ? "Per-user OAuth" : "Shared";
  return tools > 0 ? `${tools} tools · ${mode}` : `${mode} · Needs probe`;
}

function ListRow({
  selected,
  onClick,
  iconUrl,
  title,
  line,
  dot,
}: {
  selected: boolean;
  onClick: () => void;
  iconUrl?: string;
  title: string;
  line: React.ReactNode;
  dot?: React.ReactNode;
}) {
  return (
    <li>
      <button
        type="button"
        onClick={onClick}
        aria-current={selected ? "page" : undefined}
        className={`flex w-full items-center gap-3 rounded-md px-2.5 py-2 text-left outline-none transition-colors focus-visible:ring-2 focus-visible:ring-ring ${
          selected ? "bg-sidebar-accent" : "hover:bg-sidebar-accent/60"
        }`}
      >
        <BrandMark iconUrl={iconUrl} label={title} />
        <span className="min-w-0 flex-1">
          <span className="block truncate text-sm font-medium text-foreground">{title}</span>
          <span className="flex items-center gap-1.5 truncate text-xs text-muted-foreground">
            {dot}
            <span className="truncate">{line}</span>
          </span>
        </span>
      </button>
    </li>
  );
}

function EnableSwitch({ row, onChanged }: { row: IntegrationRow; onChanged: () => Promise<void> }) {
  const [busy, setBusy] = useState(false);
  const toggle = async () => {
    setBusy(true);
    try {
      await upsertIntegration(row.name, {
        kind: row.kind,
        label: row.label,
        mode: row.mode,
        url: row.url,
        enabled: !row.enabled,
        oauth_config: row.oauth_config,
        audience_mode: row.audience_mode,
        audience_ceiling: row.audience_ceiling,
        team_grants: row.team_grants ?? {},
        tool_curation: row.tool_curation ?? {},
      });
      toast.success(row.enabled ? `Turned ${row.label || row.name} off` : `Turned ${row.label || row.name} on`);
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <button
      type="button"
      role="switch"
      aria-checked={row.enabled}
      aria-label={row.enabled ? `Turn ${row.label || row.name} off` : `Turn ${row.label || row.name} on`}
      disabled={busy}
      onClick={() => void toggle()}
      className="flex items-center gap-2 rounded-md px-2 py-1 text-sm outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60"
    >
      <span className="text-xs text-muted-foreground">{busy ? "Saving…" : row.enabled ? "On" : "Off"}</span>
      <span
        className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
          row.enabled ? "bg-foreground" : "bg-muted-foreground/30"
        }`}
      >
        <span
          className={`inline-block size-4 rounded-full bg-background shadow-sm transition-transform ${
            row.enabled ? "translate-x-4" : "translate-x-0.5"
          }`}
        />
      </span>
    </button>
  );
}

export function IntegrationsSection({
  detail,
  onDetailChange,
}: {
  detail: string | null;
  onDetailChange: (detail: string | null) => void;
}) {
  const isMobile = useIsMobile();
  const [integrations, setIntegrations] = useState<IntegrationRow[] | null>(null);
  const [catalog, setCatalog] = useState<CatalogEntry[] | null>(null);
  const [teams, setTeams] = useState<OrgTeamRow[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");

  const parsed = useMemo(() => parseDetail(detail), [detail]);
  const listMode: "installed" | "catalog" = parsed.kind === "catalog" ? "catalog" : "installed";

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [intRes, catRes, teamRes] = await Promise.all([
        listIntegrations(),
        listCatalog("", ""),
        listOrgTeams().catch(() => ({ teams: [] as OrgTeamRow[] })),
      ]);
      setIntegrations(intRes.integrations ?? []);
      setCatalog(catRes.entries ?? []);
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

  const catalogByKey = useMemo(() => {
    const m = new Map<string, CatalogEntry>();
    for (const c of catalog ?? []) m.set(c.key, c);
    return m;
  }, [catalog]);

  // Auto-select first installed integration on desktop when landing on bare /integrations.
  useEffect(() => {
    if (!isMobile && parsed.kind === "installed" && parsed.slug === null && integrations && integrations.length > 0) {
      onDetailChange(`${integrations[0].name}/overview`);
    }
  }, [isMobile, parsed, integrations, onDetailChange]);

  const filteredInstalled = useMemo(() => {
    const q = search.trim().toLowerCase();
    return (integrations ?? []).filter(
      (it) => !q || `${it.label} ${it.name} ${it.kind} ${it.url}`.toLowerCase().includes(q),
    );
  }, [integrations, search]);

  const groupedCatalog = useMemo(() => {
    const q = search.trim().toLowerCase();
    const groups = new Map<string, CatalogEntry[]>();
    for (const entry of catalog ?? []) {
      if (q && !`${entry.name} ${entry.key} ${entry.short_description} ${entry.category}`.toLowerCase().includes(q)) {
        continue;
      }
      const cat = entry.category || "Other";
      const list = groups.get(cat) ?? [];
      list.push(entry);
      groups.set(cat, list);
    }
    return Array.from(groups.entries()).sort(([a], [b]) => a.localeCompare(b));
  }, [catalog, search]);

  const selectedInstalled =
    parsed.kind === "installed" && parsed.slug
      ? ((integrations ?? []).find((i) => i.name === parsed.slug) ?? null)
      : null;

  const selectedCatalog = parsed.kind === "catalog" && parsed.key ? (catalogByKey.get(parsed.key) ?? null) : null;

  const listPane = (
    <div className="flex h-full min-h-0 flex-col">
      <div className="shrink-0 space-y-2 border-b border-border p-3">
        <div className="flex items-center gap-1.5">
          <div className="grid flex-1 grid-cols-2 rounded-md bg-muted p-0.5 text-xs">
            <button
              type="button"
              onClick={() => onDetailChange(integrations?.[0] ? `${integrations[0].name}/overview` : null)}
              className={`rounded px-2 py-1 font-medium transition-colors ${
                listMode === "installed"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              Installed ({integrations?.length ?? 0})
            </button>
            <button
              type="button"
              onClick={() => onDetailChange("catalog")}
              className={`rounded px-2 py-1 font-medium transition-colors ${
                listMode === "catalog"
                  ? "bg-background text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              Catalog ({catalog?.length ?? 0})
            </button>
          </div>
          <Button
            variant="ghost"
            size="icon"
            className="size-7 shrink-0"
            title="Connect custom MCP server"
            aria-label="Connect custom MCP server"
            onClick={() => onDetailChange("new")}
          >
            <Plus className="size-4" />
          </Button>
        </div>

        <div className="relative">
          <Search className="pointer-events-none absolute left-2.5 top-2 size-3.5 text-muted-foreground" />
          <Input
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder={listMode === "catalog" ? "Search 193 integrations…" : "Filter installed…"}
            className="h-8 pl-8 text-xs"
          />
        </div>
      </div>

      <div className="min-h-0 flex-1 overflow-y-auto px-2 py-2">
        {loading && integrations === null ? (
          <div className="px-2 py-2">
            <SkeletonRows rows={5} />
          </div>
        ) : listMode === "installed" ? (
          <>
            {filteredInstalled.length === 0 ? (
              <div className="px-2.5 py-6 text-center text-xs text-muted-foreground">
                {integrations?.length ? "No matching integrations." : "No integrations installed yet."}
              </div>
            ) : (
              <ul className="space-y-0.5">
                {filteredInstalled.map((row) => (
                  <ListRow
                    key={row.name}
                    selected={parsed.kind === "installed" && parsed.slug === row.name}
                    onClick={() => onDetailChange(`${row.name}/overview`)}
                    iconUrl={catalogByKey.get(row.kind)?.icon_url}
                    title={row.label || row.name}
                    dot={<StatusDot row={row} />}
                    line={statusSummary(row)}
                  />
                ))}
              </ul>
            )}

            <div className="mt-4 border-t border-border pt-3">
              <p className="px-2.5 pb-1 text-xs font-medium text-muted-foreground">Governance</p>
              <ul className="space-y-0.5">
                <li>
                  <button
                    type="button"
                    onClick={() => onDetailChange("access")}
                    aria-current={parsed.kind === "access-matrix" ? "page" : undefined}
                    className={`flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-xs font-medium transition-colors ${
                      parsed.kind === "access-matrix"
                        ? "bg-sidebar-accent text-foreground"
                        : "text-muted-foreground hover:bg-sidebar-accent/60 hover:text-foreground"
                    }`}
                  >
                    <Users className="size-3.5 shrink-0" />
                    <span>Member access matrix</span>
                  </button>
                </li>
                <li>
                  <button
                    type="button"
                    onClick={() => onDetailChange("audit")}
                    aria-current={parsed.kind === "audit" ? "page" : undefined}
                    className={`flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-xs font-medium transition-colors ${
                      parsed.kind === "audit"
                        ? "bg-sidebar-accent text-foreground"
                        : "text-muted-foreground hover:bg-sidebar-accent/60 hover:text-foreground"
                    }`}
                  >
                    <ShieldCheck className="size-3.5 shrink-0" />
                    <span>Tool audit log</span>
                  </button>
                </li>
              </ul>
            </div>
          </>
        ) : (
          <div className="space-y-3">
            {groupedCatalog.map(([catName, entries]) => (
              <div key={catName}>
                <p className="px-2.5 pb-1 text-xs font-medium text-muted-foreground">{catName}</p>
                <ul className="space-y-0.5">
                  {entries.map((entry) => (
                    <ListRow
                      key={entry.key}
                      selected={parsed.kind === "catalog" && parsed.key === entry.key}
                      onClick={() => onDetailChange(`catalog/${entry.key}`)}
                      iconUrl={entry.icon_url}
                      title={entry.name}
                      line={entry.default_mode === "per_user_oauth" ? "Per-user OAuth" : "Shared org key"}
                    />
                  ))}
                </ul>
              </div>
            ))}
            {groupedCatalog.length === 0 && (
              <div className="px-2.5 py-6 text-center text-xs text-muted-foreground">No matching catalog entries.</div>
            )}
          </div>
        )}
      </div>
    </div>
  );

  const hasDetailSelected =
    (parsed.kind === "installed" && parsed.slug !== null) ||
    (parsed.kind === "catalog" && parsed.key !== null) ||
    parsed.kind === "new" ||
    parsed.kind === "access-matrix" ||
    parsed.kind === "audit";

  const detailContent = (() => {
    if (error) {
      return (
        <div
          role="alert"
          className="flex items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-sm text-destructive"
        >
          <AlertCircle className="size-4 shrink-0" />
          <span>{error}</span>
        </div>
      );
    }
    if (parsed.kind === "access-matrix") return <AccessMatrixView />;
    if (parsed.kind === "audit") return <AuditLogView slug="" />;
    if (parsed.kind === "new") {
      const seed = parsed.seedKey ? (catalogByKey.get(parsed.seedKey) ?? null) : null;
      return (
        <CreateIntegrationForm
          seed={seed}
          teams={teams}
          onCancel={() => onDetailChange(seed ? `catalog/${seed.key}` : null)}
          onCreated={async (slug) => {
            await load();
            onDetailChange(`${slug}/overview`);
          }}
        />
      );
    }
    if (parsed.kind === "catalog") {
      if (selectedCatalog) {
        return (
          <CatalogLanding
            entry={selectedCatalog}
            alreadyInstalled={(integrations ?? []).some((i) => i.name === selectedCatalog.key)}
            onInstall={() => onDetailChange(`new/${selectedCatalog.key}`)}
          />
        );
      }
      return (
        <EmptyState
          icon={Plug}
          title="Integrations catalog"
          hint="Select an integration from the catalog on the left to inspect its tools and install it into Guild Gateway, or click + to connect a custom MCP server."
        />
      );
    }
    if (selectedInstalled) {
      return (
        <InstalledDetail
          row={selectedInstalled}
          tab={parsed.tab}
          iconUrl={catalogByKey.get(selectedInstalled.kind)?.icon_url}
          teams={teams}
          onTabChange={(nextTab) => onDetailChange(`${selectedInstalled.name}/${nextTab}`)}
          onChanged={load}
          onDeleted={async () => {
            await load();
            onDetailChange(null);
          }}
        />
      );
    }
    return (
      <EmptyState
        icon={Wrench}
        title="Manage workspace integrations"
        hint="Pick an installed integration on the left to configure credentials, Keycloak Team audiences, required personal onboarding, and tool curation — or switch to Catalog to add a new one."
        action={
          <div className="flex items-center gap-2">
            <Button size="sm" variant="outline" onClick={() => onDetailChange("catalog")}>
              Browse catalog
            </Button>
            <Button size="sm" onClick={() => onDetailChange("new")}>
              <Plus className="size-4" /> Custom MCP
            </Button>
          </div>
        }
      />
    );
  })();

  if (isMobile) {
    if (!hasDetailSelected) {
      return <div className="flex min-h-0 flex-1 flex-col bg-sidebar">{listPane}</div>;
    }
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background">
        <div className="flex shrink-0 items-center gap-2 border-b border-border px-3 py-2">
          <Button
            variant="ghost"
            size="sm"
            className="h-8 gap-1.5 px-2 text-xs text-muted-foreground"
            onClick={() => onDetailChange(parsed.kind === "catalog" ? "catalog" : null)}
          >
            <ArrowLeft className="size-3.5" /> Back to list
          </Button>
        </div>
        <div className="min-h-0 flex-1 overflow-y-auto px-4 py-5">{detailContent}</div>
      </div>
    );
  }

  return (
    <div className="flex min-h-0 flex-1">
      <aside className="w-64 shrink-0 border-r border-border bg-sidebar lg:w-72">{listPane}</aside>
      <section className="flex min-w-0 flex-1 flex-col bg-background" aria-label="Integration details">
        <div className="min-h-0 flex-1 overflow-y-auto">
          <div className="w-full max-w-5xl px-6 pb-16 pt-6 lg:px-10">{detailContent}</div>
        </div>
      </section>
    </div>
  );
}

/* ---------- Installed Integration Detail (original tabbed layout) ---------- */

const INSTALLED_TABS: [InstalledTab, string][] = [
  ["overview", "Overview"],
  ["configuration", "Configuration"],
  ["access", "Access"],
  ["tools", "Tools"],
  ["audit", "Audit"],
];

function InstalledDetail({
  row,
  tab,
  iconUrl,
  teams,
  onTabChange,
  onChanged,
  onDeleted,
}: {
  row: IntegrationRow;
  tab: InstalledTab;
  iconUrl?: string;
  teams: OrgTeamRow[];
  onTabChange: (tab: InstalledTab) => void;
  onChanged: () => Promise<void>;
  onDeleted: () => Promise<void>;
}) {
  const [probing, setProbing] = useState(false);

  const runProbe = async () => {
    setProbing(true);
    try {
      const res = await probeIntegration(row.name);
      if (res.ok) {
        toast.success(`Discovered ${res.tools?.length ?? 0} tools from ${row.label || row.name}`);
        await onChanged();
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
    if (!window.confirm(`Delete "${row.label || row.name}" and all member connections for it?`)) return;
    try {
      await deleteIntegration(row.name);
      toast.success(`Deleted ${row.label || row.name}`);
      await onDeleted();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    }
  };

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="flex min-w-0 items-start gap-3">
          <BrandMark iconUrl={iconUrl} label={row.label || row.name} size="size-10" />
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <h1 className="truncate text-lg font-semibold tracking-tight text-foreground">{row.label || row.name}</h1>
              <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">{row.name}</code>
            </div>
            <p className="mt-0.5 flex items-center gap-1.5 text-xs text-muted-foreground">
              <StatusDot row={row} />
              <span>{statusSummary(row)}</span>
            </p>
          </div>
        </div>
        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <EnableSwitch row={row} onChanged={onChanged} />
          <Button variant="outline" size="sm" onClick={() => void runProbe()} disabled={probing}>
            <RefreshCw className={`size-3.5 ${probing ? "animate-spin" : ""}`} /> Probe tools
          </Button>
          <Button variant="ghost" size="sm" className="text-destructive" onClick={() => void remove()}>
            <Trash2 className="size-3.5" />
          </Button>
        </div>
      </div>

      <div role="tablist" aria-label="Integration sections" className="flex flex-wrap gap-1 border-b border-border">
        {INSTALLED_TABS.map(([id, label]) => {
          const active = tab === id;
          return (
            <button
              key={id}
              type="button"
              role="tab"
              aria-selected={active}
              onClick={() => onTabChange(id)}
              className={`-mb-px border-b-2 px-3 py-2 text-sm font-medium transition-colors ${
                active
                  ? "border-foreground text-foreground"
                  : "border-transparent text-muted-foreground hover:text-foreground"
              }`}
            >
              {label}
              {id === "tools" && row.discovered_tools?.length ? ` (${row.discovered_tools.length})` : ""}
            </button>
          );
        })}
      </div>

      {tab === "overview" && <OverviewTab row={row} onProbe={runProbe} probing={probing} onTabChange={onTabChange} />}
      {tab === "configuration" && <ConfigurationTab row={row} onChanged={onChanged} />}
      {tab === "access" && <AccessTab row={row} teams={teams} onChanged={onChanged} />}
      {tab === "tools" && <ToolsTab row={row} onChanged={onChanged} onProbe={runProbe} probing={probing} />}
      {tab === "audit" && <AuditLogView slug={row.name} />}
    </div>
  );
}

function OverviewTab({
  row,
  onProbe,
  probing,
  onTabChange,
}: {
  row: IntegrationRow;
  onProbe: () => Promise<void>;
  probing: boolean;
  onTabChange: (tab: InstalledTab) => void;
}) {
  const reqTeams = Object.entries(row.team_grants ?? {})
    .filter(([, g]) => g.required)
    .map(([name]) => name);
  const grantedTeams = Object.keys(row.team_grants ?? {});
  return (
    <div className="space-y-5">
      {row.last_probe_status === "error" && row.last_probe_error && (
        <div
          role="alert"
          className="flex items-start gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3.5 py-2.5 text-xs text-destructive"
        >
          <AlertCircle className="mt-0.5 size-4 shrink-0" />
          <div>
            <div className="font-medium">Last probe failed</div>
            <div className="mt-0.5 font-mono">{row.last_probe_error}</div>
          </div>
        </div>
      )}

      <dl className="grid gap-4 rounded-lg border border-border bg-card p-4 text-xs sm:grid-cols-2">
        <div>
          <dt className="text-muted-foreground">Endpoint URL</dt>
          <dd className="mt-1 break-all font-mono text-foreground">{row.url}</dd>
        </div>
        <div>
          <dt className="text-muted-foreground">Authentication mode</dt>
          <dd className="mt-1 font-medium text-foreground">
            {row.mode === "per_user_oauth"
              ? "Per-user OAuth 2.1 (each member connects their own account)"
              : "Shared organization credentials"}
          </dd>
        </div>
        <div>
          <dt className="text-muted-foreground">Audience &amp; ceiling</dt>
          <dd className="mt-1 text-foreground">
            {row.audience_mode} · default ceiling <span className="font-mono">{row.audience_ceiling}</span>
            {grantedTeams.length > 0 && ` · teams: ${grantedTeams.join(", ")}`}
          </dd>
        </div>
        <div>
          <dt className="text-muted-foreground">Required for team onboarding</dt>
          <dd className="mt-1 text-foreground">{reqTeams.length > 0 ? reqTeams.join(", ") : "None (optional)"}</dd>
        </div>
      </dl>

      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="outline" onClick={() => onTabChange("configuration")}>
          Edit credentials
        </Button>
        <Button size="sm" variant="outline" onClick={() => onTabChange("access")}>
          Manage team access
        </Button>
        <Button size="sm" variant="outline" onClick={() => void onProbe()} disabled={probing}>
          <RefreshCw className={`size-3.5 ${probing ? "animate-spin" : ""}`} /> Re-probe tools
        </Button>
      </div>
    </div>
  );
}

function ConfigurationTab({ row, onChanged }: { row: IntegrationRow; onChanged: () => Promise<void> }) {
  const [label, setLabel] = useState(row.label);
  const [mode, setMode] = useState<"shared" | "per_user_oauth">(row.mode);
  const [url, setUrl] = useState(row.url);
  const [oauthClientId, setOauthClientId] = useState(row.oauth_config?.client_id ?? "");
  const [oauthClientSecret, setOauthClientSecret] = useState("");
  const [oauthScopes, setOauthScopes] = useState((row.oauth_config?.scopes ?? []).join(" "));
  const [oauthAuthUrl, setOauthAuthUrl] = useState(row.oauth_config?.authorization_url ?? "");
  const [oauthTokenUrl, setOauthTokenUrl] = useState(row.oauth_config?.token_url ?? "");
  const [headerName, setHeaderName] = useState("Authorization");
  const [headerValue, setHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);

  const save = async () => {
    setSaving(true);
    try {
      const secrets: Record<string, string> = {};
      if (mode === "shared" && headerName.trim() && headerValue.trim()) {
        secrets[headerName.trim()] = headerValue.trim();
      }
      if (mode === "per_user_oauth" && oauthClientSecret.trim()) {
        secrets["oauth_client_secret"] = oauthClientSecret.trim();
      }
      await upsertIntegration(row.name, {
        kind: row.kind,
        label: label.trim() || row.name,
        mode,
        url: url.trim(),
        enabled: row.enabled,
        audience_mode: row.audience_mode,
        audience_ceiling: row.audience_ceiling,
        team_grants: row.team_grants ?? {},
        tool_curation: row.tool_curation ?? {},
        oauth_config:
          mode === "per_user_oauth"
            ? {
                client_id: oauthClientId.trim() || undefined,
                scopes: oauthScopes.trim() ? oauthScopes.trim().split(/\s+/) : undefined,
                authorization_url: oauthAuthUrl.trim() || undefined,
                token_url: oauthTokenUrl.trim() || undefined,
                static_oauth_required: row.oauth_config?.static_oauth_required,
              }
            : undefined,
        secrets: Object.keys(secrets).length > 0 ? secrets : undefined,
      });
      setHeaderValue("");
      setOauthClientSecret("");
      toast.success("Configuration saved");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="space-y-5">
      <div className="grid gap-4 sm:grid-cols-2">
        <Field label="Display label">
          <Input value={label} onChange={(e) => setLabel(e.target.value)} />
        </Field>
        <Field label="Authentication mode">
          <Select value={mode} onValueChange={(v) => setMode(v as "shared" | "per_user_oauth")}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="shared">Shared organization key</SelectItem>
              <SelectItem value="per_user_oauth">Per-user OAuth 2.1</SelectItem>
            </SelectContent>
          </Select>
        </Field>
        <div className="sm:col-span-2">
          <Field label="Upstream MCP URL">
            <Input value={url} onChange={(e) => setUrl(e.target.value)} />
          </Field>
        </div>
      </div>

      {mode === "shared" ? (
        <div className="space-y-3 rounded-lg border border-border bg-card p-4">
          <div className="flex items-center gap-2 text-sm font-medium">
            <KeyRound className="size-4 text-muted-foreground" /> Shared credentials (write-only)
          </div>
          {row.secret_keys.length > 0 && (
            <p className="text-xs text-muted-foreground">
              Encrypted headers stored in guild-gateway: <span className="font-mono">{row.secret_keys.join(", ")}</span>
              . Leave value blank to keep existing credentials.
            </p>
          )}
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="Header name">
              <Input value={headerName} onChange={(e) => setHeaderName(e.target.value)} />
            </Field>
            <Field label="Header value">
              <Input
                type="password"
                value={headerValue}
                onChange={(e) => setHeaderValue(e.target.value)}
                placeholder="Bearer …"
              />
            </Field>
          </div>
        </div>
      ) : (
        <div className="space-y-3 rounded-lg border border-border bg-card p-4">
          <div className="flex items-center gap-2 text-sm font-medium">
            <KeyRound className="size-4 text-muted-foreground" /> OAuth 2.1 client credentials
          </div>
          <p className="text-xs text-muted-foreground">
            Leave Client ID &amp; Secret empty for MCP servers that support Dynamic Client Registration (RFC 7591).
          </p>
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="Client ID">
              <Input value={oauthClientId} onChange={(e) => setOauthClientId(e.target.value)} />
            </Field>
            <Field label="Client Secret (write-only)">
              <Input
                type="password"
                value={oauthClientSecret}
                onChange={(e) => setOauthClientSecret(e.target.value)}
                placeholder={row.secret_keys.includes("oauth_client_secret") ? "•••••• (stored)" : ""}
              />
            </Field>
            <Field label="Scopes (space-separated)">
              <Input value={oauthScopes} onChange={(e) => setOauthScopes(e.target.value)} />
            </Field>
            <Field label="Authorization URL override">
              <Input value={oauthAuthUrl} onChange={(e) => setOauthAuthUrl(e.target.value)} />
            </Field>
            <Field label="Token URL override">
              <Input value={oauthTokenUrl} onChange={(e) => setOauthTokenUrl(e.target.value)} />
            </Field>
          </div>
        </div>
      )}

      <Button size="sm" onClick={() => void save()} disabled={saving}>
        {saving ? "Saving…" : "Save configuration"}
      </Button>
    </div>
  );
}

function AccessTab({
  row,
  teams,
  onChanged,
}: {
  row: IntegrationRow;
  teams: OrgTeamRow[];
  onChanged: () => Promise<void>;
}) {
  const [audienceMode, setAudienceMode] = useState<"admins" | "org" | "team">(row.audience_mode);
  const [audienceCeiling, setAudienceCeiling] = useState<"read" | "write">(row.audience_ceiling);
  const [teamGrants, setTeamGrants] = useState<Record<string, TeamGrant>>(row.team_grants ?? {});
  const [saving, setSaving] = useState(false);

  const toggleTeam = (teamName: string, included: boolean) => {
    setTeamGrants((prev) => {
      const next = { ...prev };
      if (!included) delete next[teamName];
      else next[teamName] = next[teamName] ?? { ceiling: "read", required: false };
      return next;
    });
  };

  const updateTeamGrant = (teamName: string, patch: Partial<TeamGrant>) => {
    setTeamGrants((prev) => ({
      ...prev,
      [teamName]: { ...(prev[teamName] ?? { ceiling: "read", required: false }), ...patch },
    }));
  };

  const save = async () => {
    setSaving(true);
    try {
      await upsertIntegration(row.name, {
        kind: row.kind,
        label: row.label,
        mode: row.mode,
        url: row.url,
        enabled: row.enabled,
        oauth_config: row.oauth_config,
        audience_mode: audienceMode,
        audience_ceiling: audienceCeiling,
        team_grants: teamGrants,
        tool_curation: row.tool_curation ?? {},
      });
      toast.success("Access & team requirements saved");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="space-y-5">
      <div className="grid gap-4 sm:grid-cols-2">
        <Field label="Audience">
          <Select value={audienceMode} onValueChange={(v) => setAudienceMode(v as "admins" | "org" | "team")}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="admins">Admins only</SelectItem>
              <SelectItem value="org">Every organization member</SelectItem>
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
              <SelectItem value="read">Read only (safe tools)</SelectItem>
              <SelectItem value="write">Read &amp; write</SelectItem>
            </SelectContent>
          </Select>
        </Field>
      </div>

      <div className="space-y-2">
        <div className="text-xs font-medium text-muted-foreground">
          Keycloak teams (memberships are synced read-only from Keycloak)
        </div>
        {teams.length === 0 ? (
          <p className="rounded-md border border-border bg-card px-3.5 py-3 text-xs text-muted-foreground">
            No Keycloak teams synced yet.
          </p>
        ) : (
          <ul className="divide-y divide-border rounded-lg border border-border bg-card">
            {teams.map((t) => {
              const grant = teamGrants[t.name];
              const granted = grant !== undefined;
              return (
                <li key={t.id} className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5 text-xs">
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
                      {row.mode === "per_user_oauth" && (
                        <label className="flex items-center gap-1.5 text-foreground">
                          <input
                            type="checkbox"
                            checked={Boolean(grant.required)}
                            onChange={(e) => updateTeamGrant(t.name, { required: e.target.checked })}
                          />
                          <span>Required for team onboarding</span>
                        </label>
                      )}
                    </div>
                  )}
                </li>
              );
            })}
          </ul>
        )}
      </div>

      <Button size="sm" onClick={() => void save()} disabled={saving}>
        {saving ? "Saving…" : "Save access policy"}
      </Button>
    </div>
  );
}

function ToolsTab({
  row,
  onChanged,
  onProbe,
  probing,
}: {
  row: IntegrationRow;
  onChanged: () => Promise<void>;
  onProbe: () => Promise<void>;
  probing: boolean;
}) {
  const [curation, setCuration] = useState<Record<string, ToolCuration>>(row.tool_curation ?? {});
  const [saving, setSaving] = useState(false);

  const patchTool = (toolName: string, patch: Partial<ToolCuration>) => {
    setCuration((prev) => ({ ...prev, [toolName]: { ...(prev[toolName] ?? {}), ...patch } }));
  };

  const save = async () => {
    setSaving(true);
    try {
      await upsertIntegration(row.name, {
        kind: row.kind,
        label: row.label,
        mode: row.mode,
        url: row.url,
        enabled: row.enabled,
        oauth_config: row.oauth_config,
        audience_mode: row.audience_mode,
        audience_ceiling: row.audience_ceiling,
        team_grants: row.team_grants ?? {},
        tool_curation: curation,
      });
      toast.success("Tool curation saved");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  if (!row.discovered_tools || row.discovered_tools.length === 0) {
    return (
      <EmptyState
        icon={Wrench}
        title="No tools discovered yet"
        hint="Probe the upstream MCP endpoint to discover and curate its tools."
        action={
          <Button size="sm" onClick={() => void onProbe()} disabled={probing}>
            <RefreshCw className={`size-3.5 ${probing ? "animate-spin" : ""}`} /> Probe tools
          </Button>
        }
      />
    );
  }

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground">
        <span>Only enabled read-class tools (not marked always-ask) may be used in Guild Apps.</span>
        <Button size="sm" onClick={() => void save()} disabled={saving}>
          {saving ? "Saving…" : "Save tool curation"}
        </Button>
      </div>
      <ul className="divide-y divide-border rounded-lg border border-border bg-card">
        {row.discovered_tools.map((tl) => {
          const cur = curation[tl.name] ?? {};
          const enabled = cur.enabled ?? true;
          const effClass = cur.class ?? tl.class;
          const alwaysAsk = Boolean(cur.always_ask);
          return (
            <li key={tl.name} className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5 text-xs">
              <div className="min-w-0 flex-1">
                <div className="font-mono font-medium text-foreground">{tl.name}</div>
                {tl.description && <p className="mt-0.5 text-muted-foreground">{tl.description}</p>}
              </div>
              <div className="flex flex-wrap items-center gap-3">
                <label className="flex items-center gap-1.5">
                  <input
                    type="checkbox"
                    checked={enabled}
                    onChange={(e) => patchTool(tl.name, { enabled: e.target.checked })}
                  />
                  <span>Enabled</span>
                </label>
                <Select
                  value={effClass}
                  onValueChange={(v) => patchTool(tl.name, { class: v as "read" | "write" | "admin" })}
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
                <label className="flex items-center gap-1.5">
                  <input
                    type="checkbox"
                    checked={alwaysAsk}
                    onChange={(e) => patchTool(tl.name, { always_ask: e.target.checked })}
                  />
                  <span>Always ask</span>
                </label>
              </div>
            </li>
          );
        })}
      </ul>
    </div>
  );
}

/* ---------- Catalog Landing Page ---------- */

function CatalogLanding({
  entry,
  alreadyInstalled,
  onInstall,
}: {
  entry: CatalogEntry;
  alreadyInstalled: boolean;
  onInstall: () => void;
}) {
  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="flex items-start gap-3">
          <BrandMark iconUrl={entry.icon_url} label={entry.name} size="size-11" />
          <div>
            <h1 className="text-lg font-semibold tracking-tight text-foreground">{entry.name}</h1>
            <p className="mt-0.5 text-xs text-muted-foreground">
              {entry.category} · {entry.default_mode === "per_user_oauth" ? "Per-user OAuth 2.1" : "Shared org key"}
            </p>
          </div>
        </div>
        <Button size="sm" onClick={onInstall}>
          {alreadyInstalled ? "Add another instance" : "Install integration"}
        </Button>
      </div>

      <p className="text-sm text-muted-foreground">{entry.short_description}</p>

      <dl className="grid gap-4 rounded-lg border border-border bg-card p-4 text-xs sm:grid-cols-2">
        <div>
          <dt className="text-muted-foreground">Default endpoint</dt>
          <dd className="mt-1 break-all font-mono text-foreground">{entry.fixed_url || "Custom / self-hosted URL"}</dd>
        </div>
        <div>
          <dt className="text-muted-foreground">OAuth registration</dt>
          <dd className="mt-1 text-foreground">
            {entry.default_mode === "per_user_oauth"
              ? entry.static_oauth_required
                ? "Requires static OAuth Client ID & Secret"
                : "Supports OAuth 2.1 Dynamic Client Registration (DCR)"
              : "Shared org credentials (service account / token)"}
          </dd>
        </div>
      </dl>

      {entry.tool_preview && entry.tool_preview.length > 0 && (
        <div className="space-y-2">
          <h2 className="text-sm font-semibold text-foreground">Representative tools</h2>
          <ul className="divide-y divide-border rounded-lg border border-border bg-card">
            {entry.tool_preview.map((t) => (
              <li key={t.name} className="px-3.5 py-2 text-xs">
                <div className="font-mono font-medium text-foreground">{t.name}</div>
                {t.description && <p className="mt-0.5 text-muted-foreground">{t.description}</p>}
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}

/* ---------- Create / Install Form ---------- */

function CreateIntegrationForm({
  seed,
  teams,
  onCancel,
  onCreated,
}: {
  seed: CatalogEntry | null;
  teams: OrgTeamRow[];
  onCancel: () => void;
  onCreated: (slug: string) => Promise<void>;
}) {
  const [slug, setSlug] = useState(seed?.key ?? "");
  const [label, setLabel] = useState(seed?.name ?? "");
  const [mode, setMode] = useState<"shared" | "per_user_oauth">(seed?.default_mode ?? "shared");
  const [url, setUrl] = useState(seed?.fixed_url ?? "");
  const [audienceMode, setAudienceMode] = useState<"admins" | "org" | "team">("org");
  const [audienceCeiling, setAudienceCeiling] = useState<"read" | "write">("read");
  const [teamGrants, setTeamGrants] = useState<Record<string, TeamGrant>>({});
  const [oauthClientId, setOauthClientId] = useState("");
  const [oauthClientSecret, setOauthClientSecret] = useState("");
  const [headerName, setHeaderName] = useState("Authorization");
  const [headerValue, setHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);

  const submit = async () => {
    const clean = slug.trim().toLowerCase();
    if (!clean || !url.trim()) {
      toast.error("Slug and upstream MCP URL are required");
      return;
    }
    setSaving(true);
    try {
      const secrets: Record<string, string> = {};
      if (mode === "shared" && headerName.trim() && headerValue.trim()) {
        secrets[headerName.trim()] = headerValue.trim();
      }
      if (mode === "per_user_oauth" && oauthClientSecret.trim()) {
        secrets["oauth_client_secret"] = oauthClientSecret.trim();
      }
      await upsertIntegration(clean, {
        kind: seed?.key ?? "custom",
        label: label.trim() || clean,
        mode,
        url: url.trim(),
        enabled: true,
        audience_mode: audienceMode,
        audience_ceiling: audienceCeiling,
        team_grants: teamGrants,
        tool_curation: {},
        oauth_config:
          mode === "per_user_oauth"
            ? {
                client_id: oauthClientId.trim() || undefined,
                static_oauth_required: seed?.static_oauth_required,
              }
            : undefined,
        secrets: Object.keys(secrets).length > 0 ? secrets : undefined,
      });
      toast.success(`Installed ${label.trim() || clean}`);
      await onCreated(clean);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="space-y-5">
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-3">
          <BrandMark iconUrl={seed?.icon_url} label={seed?.name ?? "Custom MCP"} size="size-10" />
          <div>
            <h1 className="text-lg font-semibold tracking-tight text-foreground">
              {seed ? `Install ${seed.name}` : "Connect custom MCP server"}
            </h1>
            <p className="text-xs text-muted-foreground">
              Credentials are encrypted inside guild-gateway and never exposed to guild-server.
            </p>
          </div>
        </div>
        <Button variant="ghost" size="sm" onClick={onCancel}>
          Cancel
        </Button>
      </div>

      <div className="grid gap-4 sm:grid-cols-2">
        <Field label="Slug" hint="Lowercase identifier (e.g. github, linear, grafana).">
          <Input value={slug} onChange={(e) => setSlug(e.target.value)} placeholder="github" />
        </Field>
        <Field label="Display label">
          <Input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="GitHub" />
        </Field>
        <div className="sm:col-span-2">
          <Field label="Upstream MCP URL">
            <Input value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://mcp.example.com/mcp" />
          </Field>
        </div>
        <Field label="Authentication mode">
          <Select value={mode} onValueChange={(v) => setMode(v as "shared" | "per_user_oauth")}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="shared">Shared organization key</SelectItem>
              <SelectItem value="per_user_oauth">Per-user OAuth 2.1</SelectItem>
            </SelectContent>
          </Select>
        </Field>
        <Field label="Initial audience">
          <Select value={audienceMode} onValueChange={(v) => setAudienceMode(v as "admins" | "org" | "team")}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="admins">Admins only</SelectItem>
              <SelectItem value="org">Every organization member</SelectItem>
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
              <SelectItem value="read">Read only</SelectItem>
              <SelectItem value="write">Read &amp; write</SelectItem>
            </SelectContent>
          </Select>
        </Field>
      </div>

      {mode === "shared" ? (
        <div className="grid gap-3 rounded-lg border border-border bg-card p-4 sm:grid-cols-2">
          <Field label="Header name">
            <Input value={headerName} onChange={(e) => setHeaderName(e.target.value)} />
          </Field>
          <Field label="Header value (optional)">
            <Input
              type="password"
              value={headerValue}
              onChange={(e) => setHeaderValue(e.target.value)}
              placeholder="Bearer …"
            />
          </Field>
        </div>
      ) : (
        <div className="grid gap-3 rounded-lg border border-border bg-card p-4 sm:grid-cols-2">
          <Field label="OAuth Client ID (optional for DCR)">
            <Input value={oauthClientId} onChange={(e) => setOauthClientId(e.target.value)} />
          </Field>
          <Field label="OAuth Client Secret (optional for DCR)">
            <Input type="password" value={oauthClientSecret} onChange={(e) => setOauthClientSecret(e.target.value)} />
          </Field>
        </div>
      )}

      {teams.length > 0 && audienceMode === "team" && (
        <div className="space-y-2">
          <p className="text-xs font-medium text-muted-foreground">Select Keycloak teams</p>
          <ul className="divide-y divide-border rounded-lg border border-border bg-card">
            {teams.map((t) => {
              const g = teamGrants[t.name];
              return (
                <li key={t.id} className="flex items-center justify-between gap-3 px-3.5 py-2 text-xs">
                  <label className="flex items-center gap-2 font-medium text-foreground">
                    <input
                      type="checkbox"
                      checked={Boolean(g)}
                      onChange={(e) =>
                        setTeamGrants((prev) => {
                          const next = { ...prev };
                          if (!e.target.checked) delete next[t.name];
                          else next[t.name] = { ceiling: "read", required: false };
                          return next;
                        })
                      }
                    />
                    <span>{t.name}</span>
                  </label>
                  {g && mode === "per_user_oauth" && (
                    <label className="flex items-center gap-1.5">
                      <input
                        type="checkbox"
                        checked={Boolean(g.required)}
                        onChange={(e) =>
                          setTeamGrants((prev) => ({
                            ...prev,
                            [t.name]: { ...prev[t.name], required: e.target.checked },
                          }))
                        }
                      />
                      <span>Required for onboarding</span>
                    </label>
                  )}
                </li>
              );
            })}
          </ul>
        </div>
      )}

      <Button size="sm" onClick={() => void submit()} disabled={saving}>
        {saving ? "Installing…" : "Install & save"}
      </Button>
    </div>
  );
}

/* ---------- Effective Member-to-Tool Access Matrix ---------- */

function AccessMatrixView() {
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

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h1 className="text-lg font-semibold tracking-tight text-foreground">Member access matrix</h1>
          <p className="text-xs text-muted-foreground">
            Effective tools reachable per Member from Keycloak roles &amp; teams plus personal OAuth connection status.
          </p>
        </div>
        <Button variant="outline" size="sm" onClick={() => void load()}>
          <RefreshCw className="size-3.5" /> Refresh
        </Button>
      </div>

      <div className="relative max-w-md">
        <Search className="pointer-events-none absolute left-2.5 top-2.5 size-4 text-muted-foreground" />
        <Input
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          placeholder="Filter by member, team, integration, or tool…"
          className="pl-8"
        />
      </div>

      {loading && members === null ? (
        <SkeletonRows rows={4} />
      ) : (
        <ul className="divide-y divide-border rounded-lg border border-border bg-card">
          {filtered.map((m) => (
            <li key={m.user_id} className="space-y-2 px-4 py-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-sm font-medium text-foreground">{m.display_name || m.email}</span>
                  <span className="text-xs text-muted-foreground">{m.email}</span>
                  <Badge variant={m.role === "admin" ? "default" : "outline"}>{m.role}</Badge>
                  {m.teams.map((t) => (
                    <Badge key={t} variant="secondary">
                      {t}
                    </Badge>
                  ))}
                </div>
                {m.missing_required.length > 0 ? (
                  <Badge variant="destructive">Missing required: {m.missing_required.join(", ")}</Badge>
                ) : (
                  <span className="inline-flex items-center gap-1 text-xs text-emerald-700 dark:text-emerald-400">
                    <CheckCircle2 className="size-3.5" /> Ready
                  </span>
                )}
              </div>
              {m.tools.length === 0 ? (
                <p className="text-xs text-muted-foreground">No tools reachable.</p>
              ) : (
                <div className="flex flex-wrap gap-1.5">
                  {m.tools.map((tl) => (
                    <span
                      key={`${tl.integration}:${tl.tool}`}
                      className="inline-flex items-center gap-1 rounded border border-border bg-background px-2 py-0.5 text-xs"
                    >
                      <code className="font-mono text-foreground">
                        {tl.integration}/{tl.tool}
                      </code>
                      <span className="text-muted-foreground">({tl.class})</span>
                    </span>
                  ))}
                </div>
              )}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

/* ---------- Audit Log ---------- */

function AuditLogView({ slug }: { slug: string }) {
  const [events, setEvents] = useState<AuditEventRow[] | null>(null);
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    setLoading(true);
    listAudit(slug, 100)
      .then((res) => setEvents(res.events ?? []))
      .catch((e) => toast.error(e instanceof Error ? e.message : String(e)))
      .finally(() => setLoading(false));
  }, [slug]);

  if (loading && events === null) return <SkeletonRows rows={4} />;
  if (!events || events.length === 0) {
    return (
      <EmptyState
        icon={ShieldCheck}
        title="No audit events yet"
        hint="Every MCP, Agent, and App tool invocation through Guild Gateway appears here."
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
            <th className="px-3 py-2 font-medium">Tool</th>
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
              </td>
              <td className="px-3 py-2 text-muted-foreground">{ev.latency_ms}ms</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
