// Restored two-pane Control Center Integrations interface backed by guild-gateway:
// left searchable pane (Installed / Catalog + Member access & Audit views) and
// wide right detail pane (installed integration with EnableSwitch & Overview /
// Connections / Access / Tools / Audit tabs, catalog landing page, or custom MCP).

import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AlertCircle,
  ArrowLeft,
  Bot,
  CheckCircle2,
  Info,
  KeyRound,
  Plug,
  Plus,
  RefreshCw,
  Search,
  ShieldCheck,
  Trash2,
  UserCheck,
  Users,
  Wrench,
} from "lucide-react";
import { toast } from "sonner";
import { UserIdentity } from "@guild/ui/components/avatar";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { useIsMobile } from "@guild/ui/hooks/use-mobile";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { Field } from "../../../client/src/views/settings/components/field";
import { AccessTesterTab } from "./AccessTesterTab";
import { CapabilityBadge, ConnectionsTab, CopyableCode, parseRolesInput } from "./ConnectionsTab";
import { useAdminIntegrations } from "./integrations-store";
import {
  defaultMemberRole,
  defaultSharedRole,
  deleteIntegration,
  getAccessMatrix,
  getAuthCapabilityLabel,
  getDefaultMemberAuthMethod,
  getSupportedMemberAuthModes,
  isMemberAuthAllowed,
  listAudit,
  listCatalog,
  listOrgTeams,
  MEMBER_AUTH_GUIDANCE,
  probeIntegration,
  toMemberAuthInput,
  upsertIntegration,
  type AccessMatrixEntry,
  type AudienceMode,
  type AuditEventRow,
  type CatalogEntry,
  type IntegrationRow,
  type MemberAuthMethod,
  type OrgTeamRow,
  type ToolCeiling,
  type ToolCuration,
} from "./gateway-api";

type InstalledTab = "overview" | "connections" | "access" | "tools" | "audit";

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
    rawTab === "connections" || rawTab === "configuration"
      ? "connections"
      : rawTab === "access" || rawTab === "tools" || rawTab === "audit"
        ? rawTab
        : "overview";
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

function connectorsSummary(row: IntegrationRow): string {
  const hasPersonal = isMemberAuthAllowed(row) && Boolean(row.member_auth?.enabled);
  const activeShared = (row.shared_connections ?? []).filter((c) => c.enabled).length;
  const totalShared = (row.shared_connections ?? []).length;
  if (hasPersonal && activeShared > 0) return `Personal + ${activeShared} shared`;
  if (hasPersonal) return "Personal";
  if (activeShared > 0) return `${activeShared} shared`;
  if (totalShared > 0) return `${totalShared} shared (disabled)`;
  return isMemberAuthAllowed(row) && row.mode === "per_user_oauth" ? "Personal" : "No connections";
}

function statusSummary(row: IntegrationRow): string {
  if (!row.enabled) return "Off";
  if (row.last_probe_status === "error") return "Connection error";
  const tools = row.discovered_tools?.length ?? 0;
  const conns = connectorsSummary(row);
  return tools > 0 ? `${tools} tools · ${conns}` : `${conns} · Needs probe`;
}

function methodLabel(method?: MemberAuthMethod): string {
  if (method === "oauth_static") return "OAuth App (Static)";
  if (method === "personal_token") return "Personal token";
  return "OAuth (DCR)";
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
        config: row.config,
        tool_curation: row.tool_curation ?? {},
        member_auth: toMemberAuthInput(row.member_auth),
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
  const { integrations: liveIntegrations, rolePrefix, loaded: integrationsLoaded } = useAdminIntegrations();
  const integrations: IntegrationRow[] | null = integrationsLoaded ? liveIntegrations : null;
  const [catalog, setCatalog] = useState<CatalogEntry[] | null>(null);
  const [teams, setTeams] = useState<OrgTeamRow[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");

  const parsed = useMemo(() => parseDetail(detail), [detail]);
  const listMode: "installed" | "catalog" = parsed.kind === "catalog" ? "catalog" : "installed";

  const loadReferenceData = useCallback(async () => {
    setError(null);
    try {
      const [catRes, teamRes] = await Promise.all([
        listCatalog("", ""),
        listOrgTeams().catch(() => ({ teams: [] as OrgTeamRow[] })),
      ]);
      setCatalog(catRes.entries ?? []);
      setTeams(teamRes.teams ?? []);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    void loadReferenceData();
  }, [loadReferenceData]);

  // Live integration, shared-connection, and probe state is pushed by the server
  // over the Control WebSocket (`admin_integrations` frame), so mutations do not
  // need to re-fetch HTTP snapshots.
  const onLiveStateChanged = useCallback(async () => {}, []);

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
            placeholder={
              listMode === "catalog" ? `Search ${catalog?.length ?? ""} integrations…`.trim() : "Filter installed…"
            }
            className="h-8 pl-8 text-xs"
          />
        </div>
      </div>

      <div className="min-h-0 flex-1 overflow-y-auto px-2 py-2">
        {!integrationsLoaded && listMode === "installed" ? (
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
                      line={<CapabilityBadge label={getAuthCapabilityLabel(entry)} compact />}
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
          key={seed?.key ?? "custom"}
          seed={seed}
          rolePrefix={rolePrefix}
          teams={teams}
          onCancel={() => onDetailChange(seed ? `catalog/${seed.key}` : null)}
          onCreated={async (slug) => {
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
      const catalogEntry = catalogByKey.get(selectedInstalled.kind);
      const effectiveRow: IntegrationRow = catalogEntry
        ? {
            ...selectedInstalled,
            allow_member_auth:
              selectedInstalled.allow_member_auth !== undefined
                ? selectedInstalled.allow_member_auth
                : catalogEntry.allow_member_auth,
            supported_member_auth_modes: selectedInstalled.supported_member_auth_modes?.length
              ? selectedInstalled.supported_member_auth_modes
              : catalogEntry.supported_member_auth_modes,
            auth_summary: selectedInstalled.auth_summary || catalogEntry.auth_summary,
          }
        : selectedInstalled;
      return (
        <InstalledDetail
          row={effectiveRow}
          tab={parsed.tab}
          rolePrefix={rolePrefix}
          iconUrl={catalogEntry?.icon_url}
          teams={teams}
          onTabChange={(nextTab) => onDetailChange(`${selectedInstalled.name}/${nextTab}`)}
          onChanged={onLiveStateChanged}
          onDeleted={async () => {
            onDetailChange(null);
          }}
        />
      );
    }
    return (
      <EmptyState
        icon={Wrench}
        title="Manage workspace integrations"
        hint="Pick an installed integration on the left to configure shared connections, Member Auth, identity provider role access, and tool curation — or switch to Catalog to add a new one."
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

/* ---------- Installed Integration Detail ---------- */

const INSTALLED_TABS: [InstalledTab, string][] = [
  ["overview", "Overview"],
  ["connections", "Connections"],
  ["access", "Access"],
  ["tools", "Tools"],
  ["audit", "Audit"],
];

function InstalledDetail({
  row,
  tab,
  rolePrefix,
  iconUrl,
  teams,
  onTabChange,
  onChanged,
  onDeleted,
}: {
  row: IntegrationRow;
  tab: InstalledTab;
  rolePrefix: string;
  iconUrl?: string;
  teams: OrgTeamRow[];
  onTabChange: (tab: InstalledTab) => void;
  onChanged: () => Promise<void>;
  onDeleted: () => Promise<void>;
}) {
  const [probing, setProbing] = useState(false);

  const runProbe = async (connection?: string) => {
    setProbing(true);
    try {
      const res = await probeIntegration(row.name, connection);
      if (res.ok) {
        const via = res.probed_connection ? ` via ${res.probed_connection}` : "";
        toast.success(`Discovered ${res.tools?.length ?? 0} tools from ${row.label || row.name}${via}`);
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
              <CapabilityBadge label={getAuthCapabilityLabel(row)} />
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

      {tab === "overview" && (
        <OverviewTab row={row} rolePrefix={rolePrefix} onProbe={runProbe} probing={probing} onTabChange={onTabChange} />
      )}
      {tab === "connections" && (
        <ConnectionsTab row={row} rolePrefix={rolePrefix} teams={teams} onChanged={onChanged} />
      )}
      {tab === "access" && <AccessTesterTab row={row} />}
      {tab === "tools" && <ToolsTab row={row} onChanged={onChanged} onProbe={() => runProbe()} probing={probing} />}
      {tab === "audit" && <AuditLogView slug={row.name} />}
    </div>
  );
}

function OverviewTab({
  row,
  rolePrefix,
  onProbe,
  probing,
  onTabChange,
}: {
  row: IntegrationRow;
  rolePrefix: string;
  onProbe: (connection?: string) => Promise<void>;
  probing: boolean;
  onTabChange: (tab: InstalledTab) => void;
}) {
  const shared = row.shared_connections ?? [];
  const [probeTarget, setProbeTarget] = useState<string>("__auto__");

  useEffect(() => {
    setProbeTarget("__auto__");
  }, [row.name]);

  const ma = row.member_auth;
  const reqTeams = ma?.required_teams ?? [];
  const toolsCount = row.discovered_tools?.length ?? 0;

  type PriorityPreviewItem = {
    key: string;
    kind: "personal" | "shared";
    title: string;
    slug?: string;
    enabled: boolean;
    ceiling: ToolCeiling;
    audienceSummary: string;
    allowAutonomous?: boolean;
    subtitle?: string;
  };

  const priorityItems: PriorityPreviewItem[] = [];
  if (isMemberAuthAllowed(row) && ma?.enabled) {
    const roles = ma.effective_roles?.length ? ma.effective_roles : [defaultMemberRole(rolePrefix, row.name)];
    priorityItems.push({
      key: "personal",
      kind: "personal",
      title: "Personal (Member Auth)",
      enabled: true,
      ceiling: ma.ceiling,
      audienceSummary:
        ma.audience_mode === "roles"
          ? roles.join(", ")
          : ma.audience_mode === "admins"
            ? "Admins only"
            : "Everyone in org",
      subtitle: methodLabel(ma.method),
    });
  }
  for (const sc of shared) {
    const roles = sc.effective_roles?.length ? sc.effective_roles : [defaultSharedRole(rolePrefix, row.name, sc.name)];
    priorityItems.push({
      key: `shared:${sc.name}`,
      kind: "shared",
      title: `Shared: ${sc.label || sc.name}`,
      slug: sc.name,
      enabled: sc.enabled,
      ceiling: sc.ceiling,
      audienceSummary:
        sc.audience_mode === "roles"
          ? roles.join(", ")
          : sc.audience_mode === "admins"
            ? "Admins only"
            : "Everyone in org",
      allowAutonomous: sc.allow_autonomous,
    });
  }

  return (
    <div className="space-y-6">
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

      {/* Status summary cards */}
      <dl className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <div className="rounded-lg border border-border bg-card p-3.5 text-xs">
          <dt className="text-muted-foreground">Status</dt>
          <dd className="mt-1.5 flex items-center gap-1.5 font-medium text-foreground">
            <StatusDot row={row} />
            <span>{!row.enabled ? "Disabled" : row.last_probe_status === "ok" ? "Healthy" : "Enabled"}</span>
          </dd>
          {row.last_probed_at && (
            <dd className="mt-1 text-[11px] text-muted-foreground">
              Probed {new Date(row.last_probed_at).toLocaleString()}
            </dd>
          )}
        </div>

        <div className="rounded-lg border border-border bg-card p-3.5 text-xs">
          <dt className="text-muted-foreground">Active connectors</dt>
          <dd className="mt-1.5 font-medium text-foreground">{connectorsSummary(row)}</dd>
          {reqTeams.length > 0 && (
            <dd className="mt-1 truncate text-[11px] text-muted-foreground">Onboarding: {reqTeams.join(", ")}</dd>
          )}
        </div>

        <div className="rounded-lg border border-border bg-card p-3.5 text-xs">
          <dt className="text-muted-foreground">Tools</dt>
          <dd className="mt-1.5 font-medium text-foreground">
            {toolsCount > 0 ? `${toolsCount} discovered` : "Needs probe"}
          </dd>
          <dd className="mt-1 text-[11px] text-muted-foreground">
            {toolsCount > 0 ? "Curate in Tools tab" : "Run probe to fetch tools"}
          </dd>
        </div>

        <div className="rounded-lg border border-border bg-card p-3.5 text-xs">
          <dt className="text-muted-foreground">Default URL</dt>
          <dd className="mt-1.5 break-all font-mono text-[11px] text-foreground">{row.url}</dd>
        </div>
      </dl>

      {/* Priority order visual preview */}
      <section className="space-y-2.5">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="text-sm font-semibold text-foreground">Connection priority order</h2>
            <p className="text-xs text-muted-foreground">
              Guild Gateway evaluates connectors from top to bottom for each tool call and picks the first qualified
              connection.
            </p>
          </div>
          <Button type="button" size="sm" variant="outline" onClick={() => onTabChange("connections")}>
            Manage connections
          </Button>
        </div>

        {priorityItems.length === 0 ? (
          <div className="rounded-lg border border-dashed border-border bg-muted/20 px-4 py-5 text-center text-xs text-muted-foreground">
            {isMemberAuthAllowed(row)
              ? "No connections configured yet. Open the Connections tab to add a shared connection or enable Member Auth."
              : "No connections configured yet. Open the Connections tab to add a shared connection."}
          </div>
        ) : (
          <ol className="divide-y divide-border rounded-lg border border-border bg-card">
            {priorityItems.map((item, idx) => (
              <li key={item.key} className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5 text-xs">
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <Badge variant="outline" className="font-mono text-[11px]">
                    #{idx + 1}
                  </Badge>
                  {item.kind === "personal" ? (
                    <UserCheck className="size-3.5 shrink-0 text-primary" />
                  ) : (
                    <KeyRound className="size-3.5 shrink-0 text-muted-foreground" />
                  )}
                  <span className="font-medium text-foreground">{item.title}</span>
                  {item.slug && (
                    <code className="rounded bg-muted px-1 py-0.5 font-mono text-[11px] text-muted-foreground">
                      {item.slug}
                    </code>
                  )}
                  {item.subtitle && <span className="text-muted-foreground">· {item.subtitle}</span>}
                  {!item.enabled && (
                    <Badge variant="outline" className="text-[11px] text-muted-foreground">
                      Disabled
                    </Badge>
                  )}
                </div>

                <div className="flex flex-wrap items-center gap-2">
                  <Badge variant="secondary" className="text-[11px]">
                    {item.ceiling}
                  </Badge>
                  <span className="font-mono text-[11px] text-muted-foreground">{item.audienceSummary}</span>
                  {item.allowAutonomous && (
                    <Badge variant="outline" className="gap-1 text-[11px]">
                      <Bot className="size-3" /> Autonomous
                    </Badge>
                  )}
                </div>
              </li>
            ))}
          </ol>
        )}
      </section>

      {/* Quick actions & Probe */}
      <div className="flex flex-wrap items-center gap-2 pt-1">
        {shared.length > 1 && (
          <Select value={probeTarget} onValueChange={setProbeTarget}>
            <SelectTrigger className="h-8 w-48 text-xs" aria-label="Shared connection to probe">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="__auto__">Probe: Auto (highest)</SelectItem>
              {shared.map((sc) => (
                <SelectItem key={sc.name} value={sc.name}>
                  Probe: {sc.label || sc.name} ({sc.name})
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
        <Button
          type="button"
          size="sm"
          variant="outline"
          onClick={() => void onProbe(probeTarget === "__auto__" ? undefined : probeTarget)}
          disabled={probing}
        >
          <RefreshCw className={`size-3.5 ${probing ? "animate-spin" : ""}`} />
          {probeTarget === "__auto__" ? "Probe tools" : `Probe ${probeTarget}`}
        </Button>
        <Button type="button" size="sm" variant="outline" onClick={() => onTabChange("access")}>
          Test member access
        </Button>
      </div>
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
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    setCuration(row.tool_curation ?? {});
    setDirty(false);
  }, [row.name]);

  useEffect(() => {
    if (!dirty) {
      setCuration(row.tool_curation ?? {});
    }
  }, [row.tool_curation, dirty]);

  const patchTool = (toolName: string, patch: Partial<ToolCuration>) => {
    setDirty(true);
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
        config: row.config,
        tool_curation: curation,
        member_auth: toMemberAuthInput(row.member_auth),
      });
      setDirty(false);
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
                <div className="font-mono font-medium text-foreground [overflow-wrap:anywhere]">{tl.name}</div>
                {tl.description && (
                  <p className="mt-0.5 text-muted-foreground [overflow-wrap:anywhere]">
                    {stripMarkdown(tl.description)}
                  </p>
                )}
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
                <Select value={effClass} onValueChange={(v) => patchTool(tl.name, { class: v as ToolCeiling })}>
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
  const capabilityLabel = getAuthCapabilityLabel(entry);
  const memberAuthAllowed = isMemberAuthAllowed(entry);
  const supportedModes = getSupportedMemberAuthModes(entry);
  const defaultAuthDescription = !memberAuthAllowed
    ? "Organization shared integration only — personal member accounts are not supported."
    : entry.supported_member_auth_modes && entry.supported_member_auth_modes.length > 0
      ? supportedModes[0] === "oauth_dcr"
        ? "Automatic OAuth 2.1 (Dynamic Client Registration) — App-less OAuth"
        : supportedModes[0] === "oauth_static"
          ? "OAuth App (Static Client ID & Secret)"
          : "Personal API key / access token (with optional shared connection)"
      : entry.default_mode === "per_user_oauth"
        ? entry.static_oauth_required
          ? "OAuth App (Static Client ID & Secret)"
          : "Automatic OAuth 2.1 (Dynamic Client Registration)"
        : "Shared organization credentials (with optional Member Auth)";

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="flex items-start gap-3">
          <BrandMark iconUrl={entry.icon_url} label={entry.name} size="size-11" />
          <div>
            <div className="flex flex-wrap items-center gap-2">
              <h1 className="text-lg font-semibold tracking-tight text-foreground">{entry.name}</h1>
              <CapabilityBadge label={capabilityLabel} />
            </div>
            <p className="mt-0.5 text-xs text-muted-foreground">
              {entry.category} · {capabilityLabel}
            </p>
          </div>
        </div>
        <Button size="sm" onClick={onInstall}>
          {alreadyInstalled ? "Add another instance" : "Install integration"}
        </Button>
      </div>

      <p className="text-sm text-muted-foreground">{stripMarkdown(entry.short_description)}</p>

      <dl className="grid gap-4 rounded-lg border border-border bg-card p-4 text-xs sm:grid-cols-2">
        <div>
          <dt className="text-muted-foreground">Default endpoint</dt>
          <dd className="mt-1 break-all font-mono text-foreground">{entry.fixed_url || "Custom / self-hosted URL"}</dd>
        </div>
        <div>
          <dt className="text-muted-foreground">Default authentication</dt>
          <dd className="mt-1 text-foreground">{defaultAuthDescription}</dd>
        </div>
      </dl>

      {entry.tool_preview && entry.tool_preview.length > 0 && (
        <div className="space-y-2">
          <h2 className="text-sm font-semibold text-foreground">Representative tools</h2>
          <ul className="divide-y divide-border rounded-lg border border-border bg-card">
            {entry.tool_preview.map((t) => (
              <li key={t.name} className="min-w-0 px-3.5 py-2 text-xs">
                <div className="font-mono font-medium text-foreground [overflow-wrap:anywhere]">{t.name}</div>
                {t.description && (
                  <p className="mt-0.5 text-muted-foreground [overflow-wrap:anywhere]">
                    {stripMarkdown(t.description)}
                  </p>
                )}
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}

/* ---------- Create / Install Form ---------- */

const INSTALL_MEMBER_AUTH_OPTIONS: readonly { id: MemberAuthMethod; title: string }[] = [
  { id: "oauth_dcr", title: "Automatic OAuth (DCR)" },
  { id: "oauth_static", title: "OAuth App (Static)" },
  { id: "personal_token", title: "Personal API token" },
];

function CreateIntegrationForm({
  seed,
  rolePrefix,
  teams,
  onCancel,
  onCreated,
}: {
  seed: CatalogEntry | null;
  rolePrefix: string;
  teams: OrgTeamRow[];
  onCancel: () => void;
  onCreated: (slug: string) => Promise<void>;
}) {
  const memberAuthAllowed = isMemberAuthAllowed(seed);
  const supportedModes = getSupportedMemberAuthModes(seed);
  const isPersonalDefault = memberAuthAllowed && seed?.default_mode === "per_user_oauth";
  const initialMaMethod: MemberAuthMethod = getDefaultMemberAuthMethod(seed);

  const [slug, setSlug] = useState(seed?.key ?? "");
  const [label, setLabel] = useState(seed?.name ?? "");
  const [url, setUrl] = useState(seed?.fixed_url ?? "");

  // Member Auth state
  const [enableMemberAuth, setEnableMemberAuth] = useState<boolean>(isPersonalDefault);
  const [maMethod, setMaMethod] = useState<MemberAuthMethod>(initialMaMethod);
  const [maCeiling, setMaCeiling] = useState<ToolCeiling>("write");
  const [maAudienceMode, setMaAudienceMode] = useState<AudienceMode>("org");
  const [maRolesText, setMaRolesText] = useState("");
  const [maRequiredTeams, setMaRequiredTeams] = useState<string[]>([]);
  const [oauthClientId, setOauthClientId] = useState("");
  const [oauthClientSecret, setOauthClientSecret] = useState("");

  // Initial shared connection state
  const [addShared, setAddShared] = useState<boolean>(!memberAuthAllowed || !isPersonalDefault);
  const [sharedCeiling, setSharedCeiling] = useState<ToolCeiling>("read");
  const [sharedAudience, setSharedAudience] = useState<AudienceMode>("roles");
  const [sharedRolesText, setSharedRolesText] = useState("");
  const [sharedAutonomous, setSharedAutonomous] = useState(false);
  const [headerName, setHeaderName] = useState(seed?.headers?.[0] || "Authorization");
  const [headerValue, setHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);

  const cleanSlug = slug.trim().toLowerCase();
  const callbackUrl = `${window.location.origin}/oauth/mcp/callback`;
  const defSharedRole = defaultSharedRole(rolePrefix, cleanSlug || "integration", "default");
  const defMemberRole = defaultMemberRole(rolePrefix, cleanSlug || "integration");
  const availableModeOptions = INSTALL_MEMBER_AUTH_OPTIONS.filter((opt) => supportedModes.includes(opt.id));

  const toggleReqTeam = (teamName: string, checked: boolean) => {
    setMaRequiredTeams((prev) => (checked ? [...prev, teamName].sort() : prev.filter((t) => t !== teamName)));
  };

  const submit = async () => {
    const effectiveEnableMemberAuth = memberAuthAllowed && enableMemberAuth;
    if (!cleanSlug || !url.trim()) {
      toast.error("Slug and upstream MCP URL are required");
      return;
    }
    if (!effectiveEnableMemberAuth && !addShared) {
      toast.error(
        memberAuthAllowed
          ? "Enable Member Auth or add an initial shared connection"
          : "Add an initial shared connection for this integration",
      );
      return;
    }
    setSaving(true);
    try {
      const sharedSecrets: Record<string, string> = {};
      if (addShared && headerName.trim() && headerValue.trim()) {
        sharedSecrets[headerName.trim()] = headerValue.trim();
      }
      const memberSecrets: Record<string, string> = {};
      if (effectiveEnableMemberAuth && maMethod !== "personal_token" && oauthClientSecret.trim()) {
        memberSecrets.oauth_client_secret = oauthClientSecret.trim();
      }

      const mode =
        effectiveEnableMemberAuth && addShared ? "both" : effectiveEnableMemberAuth ? "per_user_oauth" : "shared";

      await upsertIntegration(cleanSlug, {
        kind: seed?.key ?? "custom",
        label: label.trim() || cleanSlug,
        url: url.trim(),
        enabled: true,
        mode,
        tool_curation: {},
        member_auth: {
          enabled: effectiveEnableMemberAuth,
          method: maMethod,
          ceiling: maCeiling,
          audience_mode: maAudienceMode,
          allowed_roles: maAudienceMode === "roles" ? parseRolesInput(maRolesText) : [],
          required_teams: effectiveEnableMemberAuth ? maRequiredTeams : [],
          oauth_config:
            effectiveEnableMemberAuth && maMethod !== "personal_token"
              ? {
                  client_id: oauthClientId.trim() || undefined,
                  static_oauth_required: maMethod === "oauth_static",
                }
              : {},
          secrets: Object.keys(memberSecrets).length > 0 ? memberSecrets : undefined,
        },
        shared_connections: addShared
          ? [
              {
                name: "default",
                label: "Default",
                priority: 100,
                enabled: true,
                ceiling: sharedCeiling,
                audience_mode: sharedAudience,
                allowed_roles: sharedAudience === "roles" ? parseRolesInput(sharedRolesText) : [],
                allow_autonomous: sharedAutonomous,
                secrets: Object.keys(sharedSecrets).length > 0 ? sharedSecrets : undefined,
              },
            ]
          : undefined,
      });
      toast.success(`Installed ${label.trim() || cleanSlug}`);
      await onCreated(cleanSlug);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-3">
          <BrandMark iconUrl={seed?.icon_url} label={seed?.name ?? "Custom MCP"} size="size-10" />
          <div>
            <div className="flex flex-wrap items-center gap-2">
              <h1 className="text-lg font-semibold tracking-tight text-foreground">
                {seed ? `Install ${seed.name}` : "Connect custom MCP server"}
              </h1>
              {seed && <CapabilityBadge label={getAuthCapabilityLabel(seed)} />}
            </div>
            <p className="text-xs text-muted-foreground">
              Credentials are encrypted inside guild-gateway and never exposed to guild-server.
            </p>
          </div>
        </div>
        <Button variant="ghost" size="sm" onClick={onCancel}>
          Cancel
        </Button>
      </div>

      {/* Base identity */}
      <div className="grid gap-4 sm:grid-cols-2">
        <Field label="Slug" hint="Lowercase identifier (e.g. github, linear, grafana).">
          <Input value={slug} onChange={(e) => setSlug(e.target.value)} placeholder="github" className="font-mono" />
        </Field>
        <Field label="Display label">
          <Input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="GitHub" />
        </Field>
        <div className="sm:col-span-2">
          <Field label="Upstream MCP URL">
            <Input value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://mcp.example.com/mcp" />
          </Field>
        </div>
      </div>

      {/* Member Auth section */}
      {!memberAuthAllowed ? (
        <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/30 px-4 py-3 text-xs text-muted-foreground">
          <Info className="mt-0.5 size-4 shrink-0" />
          <span>Organization shared integration only — personal member accounts are not supported.</span>
        </div>
      ) : (
        <div className="space-y-4 rounded-lg border border-border bg-card p-4">
          <label className="flex cursor-pointer items-center gap-2 text-sm font-medium text-foreground">
            <input type="checkbox" checked={enableMemberAuth} onChange={(e) => setEnableMemberAuth(e.target.checked)} />
            <span>Enable Member Auth (members connect their own personal account)</span>
          </label>

          {enableMemberAuth && (
            <div className="space-y-4 border-t border-border pt-3">
              <div
                className={`grid gap-2 ${
                  availableModeOptions.length === 1
                    ? "max-w-xs sm:grid-cols-1"
                    : availableModeOptions.length === 2
                      ? "sm:grid-cols-2"
                      : "sm:grid-cols-3"
                }`}
              >
                {availableModeOptions.map((opt) => (
                  <button
                    key={opt.id}
                    type="button"
                    aria-pressed={maMethod === opt.id}
                    onClick={() => setMaMethod(opt.id)}
                    className={`rounded-md border px-3 py-2 text-left text-xs font-medium transition-colors ${
                      maMethod === opt.id
                        ? "border-foreground bg-accent/60 text-foreground"
                        : "border-border bg-background text-muted-foreground hover:text-foreground"
                    }`}
                  >
                    {opt.title}
                  </button>
                ))}
              </div>

              {maMethod === "oauth_dcr" && (
                <div className="flex items-start gap-2 rounded-md border border-border bg-muted/40 px-3 py-2.5 text-xs text-muted-foreground">
                  <Info className="mt-0.5 size-3.5 shrink-0" />
                  <span>{MEMBER_AUTH_GUIDANCE.oauth_dcr}</span>
                </div>
              )}

              {maMethod === "oauth_static" && (
                <div className="space-y-3 rounded-md border border-border bg-background/60 p-3">
                  <div className="flex items-start gap-2 rounded-md border border-border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
                    <Info className="mt-0.5 size-3.5 shrink-0" />
                    <span>{MEMBER_AUTH_GUIDANCE.oauth_static}</span>
                  </div>
                  <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                    <span>Callback URL:</span>
                    <CopyableCode value={callbackUrl} label="OAuth callback URL" />
                  </div>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <Field label="OAuth Client ID">
                      <Input value={oauthClientId} onChange={(e) => setOauthClientId(e.target.value)} />
                    </Field>
                    <Field label="OAuth Client Secret (write-only)">
                      <Input
                        type="password"
                        value={oauthClientSecret}
                        onChange={(e) => setOauthClientSecret(e.target.value)}
                      />
                    </Field>
                  </div>
                </div>
              )}

              {maMethod === "personal_token" && (
                <div className="flex items-start gap-2 rounded-md border border-border bg-muted/40 px-3 py-2.5 text-xs text-muted-foreground">
                  <Info className="mt-0.5 size-3.5 shrink-0" />
                  <span>{MEMBER_AUTH_GUIDANCE.personal_token}</span>
                </div>
              )}

              <div className="grid gap-3 sm:grid-cols-2">
                <Field label="Member ceiling">
                  <Select value={maCeiling} onValueChange={(v) => setMaCeiling(v as ToolCeiling)}>
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="read">Read only</SelectItem>
                      <SelectItem value="write">Read &amp; write</SelectItem>
                      <SelectItem value="admin">Admin (all tools)</SelectItem>
                    </SelectContent>
                  </Select>
                </Field>
                <Field label="Who can connect">
                  <Select value={maAudienceMode} onValueChange={(v) => setMaAudienceMode(v as AudienceMode)}>
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="org">Everyone in org</SelectItem>
                      <SelectItem value="roles">Identity provider roles</SelectItem>
                      <SelectItem value="admins">Admins only</SelectItem>
                    </SelectContent>
                  </Select>
                </Field>
              </div>

              {maAudienceMode === "roles" && (
                <div className="space-y-2 rounded-md border border-border bg-muted/30 p-3 text-xs">
                  <div className="flex flex-wrap items-center gap-2 text-muted-foreground">
                    <span>Default role:</span>
                    <CopyableCode value={defMemberRole} label="default Member Auth role" />
                  </div>
                  <Input
                    value={maRolesText}
                    onChange={(e) => setMaRolesText(e.target.value)}
                    placeholder={`Optional override (${defMemberRole})`}
                    className="font-mono text-xs"
                  />
                </div>
              )}

              {teams.length > 0 && (
                <div className="space-y-1.5">
                  <div className="text-xs font-medium text-muted-foreground">
                    Required for team onboarding (optional)
                  </div>
                  <div className="flex flex-wrap gap-2">
                    {teams.map((t) => (
                      <label
                        key={t.id}
                        className="inline-flex cursor-pointer items-center gap-1.5 rounded border border-border bg-background px-2.5 py-1 text-xs"
                      >
                        <input
                          type="checkbox"
                          checked={maRequiredTeams.includes(t.name)}
                          onChange={(e) => toggleReqTeam(t.name, e.target.checked)}
                        />
                        <span>{t.name}</span>
                      </label>
                    ))}
                  </div>
                </div>
              )}
            </div>
          )}
        </div>
      )}

      {/* Initial Shared Connection section */}
      <div className="space-y-4 rounded-lg border border-border bg-card p-4">
        <label className="flex cursor-pointer items-center gap-2 text-sm font-medium text-foreground">
          <input type="checkbox" checked={addShared} onChange={(e) => setAddShared(e.target.checked)} />
          <span>
            {isPersonalDefault
              ? "Also add an initial 'default' shared connection"
              : "Create initial 'default' shared connection"}
          </span>
        </label>

        {addShared && (
          <div className="space-y-4 border-t border-border pt-3">
            <div className="grid gap-3 sm:grid-cols-2">
              <Field label="Shared tool ceiling">
                <Select value={sharedCeiling} onValueChange={(v) => setSharedCeiling(v as ToolCeiling)}>
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="read">Read only</SelectItem>
                    <SelectItem value="write">Read &amp; write</SelectItem>
                    <SelectItem value="admin">Admin (all tools)</SelectItem>
                  </SelectContent>
                </Select>
              </Field>
              <Field label="Shared access">
                <Select value={sharedAudience} onValueChange={(v) => setSharedAudience(v as AudienceMode)}>
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="org">Everyone in org</SelectItem>
                    <SelectItem value="roles">Identity provider roles</SelectItem>
                    <SelectItem value="admins">Admins only</SelectItem>
                  </SelectContent>
                </Select>
              </Field>
            </div>

            {sharedAudience === "roles" && (
              <div className="space-y-2 rounded-md border border-border bg-muted/30 p-3 text-xs">
                <div className="flex flex-wrap items-center gap-2 text-muted-foreground">
                  <span>Default identity provider role:</span>
                  <CopyableCode value={defSharedRole} label="default shared role" />
                </div>
                <Input
                  value={sharedRolesText}
                  onChange={(e) => setSharedRolesText(e.target.value)}
                  placeholder={`Optional comma-separated override (${defSharedRole})`}
                  className="font-mono text-xs"
                />
              </div>
            )}

            <label className="flex items-center gap-2 text-xs text-foreground">
              <input
                type="checkbox"
                checked={sharedAutonomous}
                onChange={(e) => setSharedAutonomous(e.target.checked)}
              />
              <span>Allow autonomous agents / routines (no user identity)</span>
            </label>

            <div className="grid gap-3 sm:grid-cols-2">
              <Field label="Header name">
                <Input value={headerName} onChange={(e) => setHeaderName(e.target.value)} placeholder="Authorization" />
              </Field>
              <Field label="Header value (optional, write-only)">
                <Input
                  type="password"
                  value={headerValue}
                  onChange={(e) => setHeaderValue(e.target.value)}
                  placeholder="Bearer …"
                />
              </Field>
            </div>
          </div>
        )}
      </div>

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
        (m.oidc_roles ?? []).some((r) => r.toLowerCase().includes(q)) ||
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
            Effective tools reachable per Member from identity provider roles &amp; teams plus personal connection
            status.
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
          placeholder="Filter by member, role, team, integration, or tool…"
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
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <UserIdentity name={m.display_name} email={m.email} avatarUrl={m.avatar_url} size="sm" />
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

              {m.oidc_roles && m.oidc_roles.length > 0 && (
                <div className="flex flex-wrap items-center gap-1">
                  <span className="text-[11px] text-muted-foreground">Roles:</span>
                  {m.oidc_roles.map((r) => (
                    <code
                      key={r}
                      className="rounded border border-border bg-muted/60 px-1.5 py-0.5 font-mono text-[11px] text-foreground"
                    >
                      {r}
                    </code>
                  ))}
                </div>
              )}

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
            <th className="px-3 py-2 font-medium">Connection</th>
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
              <td className="whitespace-nowrap px-3 py-2">
                {ev.connection_name ? (
                  <Badge variant="outline" className="font-mono text-[11px]">
                    {ev.connection_name}
                  </Badge>
                ) : (
                  <span className="text-muted-foreground">—</span>
                )}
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
