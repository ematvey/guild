// Admin Integrations (v2 Proposal B):
// Single-pane, full-width service-grouped directory (no nested inner sidebar)
// separating Personal and Shared integrations with inline 30d usage sparklines
// and active-user compliance status. Clicking an integration opens a calm
// breadcrumb detail page with governance tabs first (Overview, Access & Teams,
// Tools, Usage, Adoption) and low-level locked Connection settings last.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Add01Icon,
  AlertCircleIcon,
  ArrowRight01Icon,
  ArrowRight02Icon,
  CheckmarkCircle02Icon,
  InformationCircleIcon,
  Key01Icon,
  Plug01Icon,
  RefreshIcon,
  Robot01Icon,
  Search01Icon,
  SquareLock02Icon,
  UserCheck01Icon,
  Wrench01Icon,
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
import { UserIdentity } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { serverUrl } from "../../../lib/session";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../../lib/titlebar";
import { Field } from "../../settings/components/field";
import { AccessTab } from "./AccessTab";
import { AdoptionTab, OrgComplianceView } from "./AdoptionTab";
import { AllowedTeamsEditor, CapabilityBadge, ConnectionsTab, CopyableCode, parseTeamsInput } from "./ConnectionsTab";
import {
  CEILING_NONE,
  MEMBER_AUTH_GUIDANCE,
  ceilingDisplayLabel,
  ceilingFromSelectValue,
  ceilingToSelectValue,
  deleteIntegration,
  getAccessMatrix,
  getAuthCapabilityLabel,
  getDefaultMemberAuthMethod,
  getIntegrationUsage,
  getSupportedMemberAuthModes,
  getUsageSummary,
  integrationTrackKind,
  isMemberAuthAllowed,
  listCatalog,
  listOrgTeams,
  probeIntegration,
  toMemberAuthInput,
  upsertIntegration,
  type AccessMatrixEntry,
  type AudienceMode,
  type CatalogEntry,
  type IntegrationAdoptionResponse,
  type IntegrationRow,
  type IntegrationUsageResponse,
  type IntegrationUsageSummaryItem,
  type MemberAuthMethod,
  type OrgComplianceIntegrationSummary,
  type OrgTeamRow,
  type ToolCeiling,
  type UsageSummaryResponse,
} from "./gateway-api";
import { useAdminCompliance, useAdminIntegrations } from "./integrations-store";
import { ToolsTab } from "./ToolsTab";
import { CallsChart, Sparkline, UsageStats, UsageTab, compactCount, formatErrorRate } from "./UsageTab";

type InstalledTab = "overview" | "access" | "tools" | "usage" | "audit" | "adoption" | "connection";

type ParsedDetail =
  | { kind: "index" }
  | { kind: "installed"; slug: string; tab: InstalledTab }
  | { kind: "catalog"; key: string | null }
  | { kind: "new"; seedKey: string | null; presetTrack: "personal" | "shared" | null }
  | { kind: "compliance" }
  | { kind: "access-matrix" };

function parseDetail(detail: string | null): ParsedDetail {
  if (!detail) return { kind: "index" };
  if (detail === "compliance") return { kind: "compliance" };
  if (detail === "access") return { kind: "access-matrix" };
  if (detail === "new") return { kind: "new", seedKey: null, presetTrack: null };
  if (detail.startsWith("new/")) {
    const rest = detail.slice(4);
    const [seed, track] = rest.split(":", 2);
    const presetTrack = track === "personal" || track === "shared" ? track : null;
    return { kind: "new", seedKey: seed || null, presetTrack };
  }
  if (detail === "catalog") return { kind: "catalog", key: null };
  if (detail.startsWith("catalog/")) return { kind: "catalog", key: detail.slice(8) || null };
  const [slug, rawTab] = detail.split("/", 2);
  if (!slug) return { kind: "index" };
  const tab: InstalledTab =
    rawTab === "connection" || rawTab === "connections" || rawTab === "configuration"
      ? "connection"
      : rawTab === "access" || rawTab === "tools" || rawTab === "usage" || rawTab === "audit" || rawTab === "adoption"
        ? rawTab
        : "overview";
  return { kind: "installed", slug, tab };
}

function BrandMark({ iconUrl, label, size = "size-8" }: { iconUrl?: string; label: string; size?: string }) {
  const [failed, setFailed] = useState(false);
  if (iconUrl && !failed) {
    return (
      <span
        className={`flex ${size} shrink-0 items-center justify-center overflow-hidden rounded-lg border border-border bg-card`}
      >
        <img src={iconUrl} alt="" className="size-5 object-contain" onError={() => setFailed(true)} />
      </span>
    );
  }
  const initial = (label || "?").slice(0, 1).toUpperCase();
  return (
    <span
      className={`flex ${size} shrink-0 items-center justify-center rounded-lg border border-border bg-card text-sm font-semibold text-muted-foreground`}
    >
      {initial}
    </span>
  );
}

function StatusDot({ row, needsAttention = false }: { row: IntegrationRow; needsAttention?: boolean }) {
  const cls = !row.enabled
    ? "border border-muted-foreground/50"
    : row.last_probe_status === "error"
      ? "bg-destructive"
      : needsAttention
        ? "bg-amber-500"
        : row.last_probe_status === "ok"
          ? "bg-emerald-500"
          : "bg-emerald-500/75";
  return <span aria-hidden="true" className={`inline-block size-2 shrink-0 rounded-full ${cls}`} />;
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
      className="flex items-center gap-2 rounded-md px-2 py-1 text-sm outline-none hover:bg-accent disabled:opacity-60"
    >
      <span className="text-muted-foreground">{busy ? "Saving…" : row.enabled ? "On" : "Off"}</span>
      <span
        className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
          row.enabled ? "bg-foreground" : "bg-muted-foreground/30"
        }`}
      >
        <span
          className={`inline-block size-4 rounded-full bg-background shadow-xs transition-transform ${
            row.enabled ? "translate-x-4" : "translate-x-0.5"
          }`}
        />
      </span>
    </button>
  );
}

function formatAudienceSummary(mode?: AudienceMode, teams?: string[], requiredTeams?: string[]): string {
  const reqSet = new Set((requiredTeams ?? []).map((t) => t.toLowerCase()));
  if (mode === "admins") return "Admins only";
  if (mode === "teams") {
    const list = teams ?? [];
    if (list.length === 0) return "No teams selected";
    return list.map((t) => (reqSet.has(t.toLowerCase()) ? `${t} (required)` : t)).join(", ");
  }
  return requiredTeams && requiredTeams.length > 0
    ? `Everyone in org · Required: ${requiredTeams.join(", ")}`
    : "Everyone in org";
}

function trackAudienceLine(row: IntegrationRow): string {
  const track = integrationTrackKind(row);
  if (track === "personal") {
    const ma = row.member_auth;
    const aud = formatAudienceSummary(ma?.audience_mode, ma?.allowed_teams, ma?.required_teams);
    return `${aud} · ${ceilingDisplayLabel(ma?.ceiling)}`;
  }
  const activeShared = (row.shared_connections ?? []).filter((c) => c.enabled);
  const primary = activeShared[0] ?? row.shared_connections?.[0];
  if (!primary) return "No connections configured";
  const aud = formatAudienceSummary(primary.audience_mode, primary.allowed_teams);
  const extra = activeShared.length > 1 ? ` (+${activeShared.length - 1} tiers)` : "";
  return `${aud} · ${ceilingDisplayLabel(primary.ceiling)}${extra}`;
}

function trackDetailLine(row: IntegrationRow, comp?: OrgComplianceIntegrationSummary): string {
  const track = integrationTrackKind(row);
  if (track === "personal") {
    const method =
      row.member_auth?.method === "oauth_static"
        ? "OAuth App"
        : row.member_auth?.method === "personal_token"
          ? "Personal token"
          : "App-less OAuth";
    if (comp && comp.required_all_total > 0) {
      const parts = [
        `${comp.required_active_connected}/${comp.required_active_total} active required connected`,
        `${comp.required_all_connected}/${comp.required_all_total} all`,
      ];
      if (comp.required_all_expired > 0) parts.push(`${comp.required_all_expired} expired`);
      if (comp.required_all_missing > 0) parts.push(`${comp.required_all_missing} missing`);
      return parts.join(" · ");
    }
    return `${method} · Per-member login`;
  }
  if (track === "both") {
    const sharedCount = (row.shared_connections ?? []).length;
    return `Personal + ${sharedCount} shared tier${sharedCount === 1 ? "" : "s"}`;
  }
  const allowAuto = (row.shared_connections ?? []).some((c) => c.enabled && c.allow_autonomous);
  return allowAuto
    ? "Org service credential · Autonomous routines allowed"
    : "Org service credential · Interactive chats only";
}

function serviceKeyForRow(row: IntegrationRow): string {
  if (row.kind && row.kind !== "custom") return row.kind;
  return row.name;
}

export function IntegrationsSection({
  detail,
  onDetailChange,
}: {
  detail: string | null;
  onDetailChange: (detail: string | null) => void;
}) {
  const { integrations: liveIntegrations, loaded: integrationsLoaded } = useAdminIntegrations();
  const { compliance } = useAdminCompliance();
  const integrations: IntegrationRow[] | null = integrationsLoaded ? liveIntegrations : null;
  const [catalog, setCatalog] = useState<CatalogEntry[] | null>(null);
  const [teams, setTeams] = useState<OrgTeamRow[]>([]);
  const [usageSummary, setUsageSummary] = useState<UsageSummaryResponse | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");

  const parsed = useMemo(() => parseDetail(detail), [detail]);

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

  const loadIndexAnalytics = useCallback(async () => {
    const sumRes = await getUsageSummary(30).catch(() => null);
    if (sumRes) setUsageSummary(sumRes);
  }, []);

  useEffect(() => {
    void loadReferenceData();
  }, [loadReferenceData]);

  useEffect(() => {
    if (parsed.kind === "index") {
      void loadIndexAnalytics();
    }
  }, [parsed.kind, loadIndexAnalytics]);

  // Live integration state arrives over WebSocket (`admin_integrations` frame).
  const onLiveStateChanged = useCallback(async () => {}, []);

  const catalogByKey = useMemo(() => {
    const m = new Map<string, CatalogEntry>();
    for (const c of catalog ?? []) m.set(c.key, c);
    return m;
  }, [catalog]);

  const usageBySlug = useMemo(() => {
    const m = new Map<string, IntegrationUsageSummaryItem>();
    for (const item of usageSummary?.items ?? []) m.set(item.slug, item);
    return m;
  }, [usageSummary]);

  const complianceBySlug = useMemo(() => {
    const m = new Map<string, OrgComplianceIntegrationSummary>();
    for (const item of compliance?.integrations ?? []) m.set(item.slug, item);
    return m;
  }, [compliance]);

  const selectedInstalled =
    parsed.kind === "installed" ? ((integrations ?? []).find((i) => i.name === parsed.slug) ?? null) : null;

  const selectedCatalog = parsed.kind === "catalog" && parsed.key ? (catalogByKey.get(parsed.key) ?? null) : null;

  const serviceGroups = useMemo(() => {
    const q = search.trim().toLowerCase();
    const byService = new Map<
      string,
      {
        key: string;
        name: string;
        description: string;
        iconUrl?: string;
        allowMemberAuth: boolean;
        rows: IntegrationRow[];
        totalCalls: number;
      }
    >();

    for (const row of integrations ?? []) {
      const cat = catalogByKey.get(row.kind);
      const sKey = serviceKeyForRow(row);
      const sName = cat?.name || row.label || row.name;
      const sDesc = cat?.short_description ? stripMarkdown(cat.short_description) : row.url;

      if (q && !`${sName} ${row.label} ${row.name} ${row.kind} ${row.url}`.toLowerCase().includes(q)) {
        continue;
      }

      const existing = byService.get(sKey);
      const calls = usageBySlug.get(row.name)?.calls ?? 0;
      if (existing) {
        existing.rows.push(row);
        existing.totalCalls += calls;
      } else {
        byService.set(sKey, {
          key: sKey,
          name: sName,
          description: sDesc,
          iconUrl: cat?.icon_url,
          allowMemberAuth: isMemberAuthAllowed(cat ?? row),
          rows: [row],
          totalCalls: calls,
        });
      }
    }

    const list = Array.from(byService.values());
    for (const grp of list) {
      grp.rows.sort((a, b) => {
        const ka = integrationTrackKind(a) === "personal" ? 0 : 1;
        const kb = integrationTrackKind(b) === "personal" ? 0 : 1;
        if (ka !== kb) return ka - kb;
        return (a.label || a.name).localeCompare(b.label || b.name);
      });
    }
    return list.sort((a, b) => b.totalCalls - a.totalCalls || a.name.localeCompare(b.name));
  }, [integrations, catalogByKey, usageBySlug, search]);

  const activeComplianceGaps = compliance ? compliance.total_required_active - compliance.connected_required_active : 0;

  // Breadcrumb + Topbar actions
  const topbar = (() => {
    if (parsed.kind === "index") {
      return (
        <header
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center justify-between gap-3 border-b border-border/60 bg-background px-6 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
        >
          <span className="font-semibold text-foreground">Integrations</span>
          <div className="flex items-center gap-3 text-sm">
            <button
              type="button"
              onClick={() => onDetailChange("compliance")}
              className={`inline-flex items-center gap-1.5 transition-colors ${
                activeComplianceGaps > 0
                  ? "font-medium text-amber-600 hover:text-amber-500 dark:text-amber-400"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              {activeComplianceGaps > 0 && <span className="size-1.5 rounded-full bg-amber-500" aria-hidden="true" />}
              <span>Compliance{activeComplianceGaps > 0 ? ` (${activeComplianceGaps} need action)` : ""}</span>
            </button>
            <span className="text-muted-foreground/40" aria-hidden="true">
              ·
            </span>
            <button
              type="button"
              onClick={() => onDetailChange("access")}
              className="text-muted-foreground transition-colors hover:text-foreground"
            >
              Access matrix
            </button>
            <span className="text-muted-foreground/40" aria-hidden="true">
              ·
            </span>
            <Button
              variant="outline"
              size="sm"
              className="h-7 px-2.5 text-sm"
              onClick={() => onDetailChange("catalog")}
            >
              Catalog{catalog ? ` (${catalog.length})` : ""}
            </Button>
            <Button size="sm" className="h-7 px-2.5 text-sm" onClick={() => onDetailChange("new")}>
              <Icon icon={Add01Icon} className="size-3.5" /> Add integration
            </Button>
          </div>
        </header>
      );
    }

    const crumbs: { label: string; onClick?: () => void }[] = [
      { label: "Integrations", onClick: () => onDetailChange(null) },
    ];

    if (parsed.kind === "installed" && selectedInstalled) {
      const cat = catalogByKey.get(selectedInstalled.kind);
      if (cat && cat.name !== (selectedInstalled.label || selectedInstalled.name)) {
        crumbs.push({ label: cat.name, onClick: () => onDetailChange(null) });
      }
      crumbs.push({ label: selectedInstalled.label || selectedInstalled.name });
    } else if (parsed.kind === "compliance") {
      crumbs.push({ label: "Compliance" });
    } else if (parsed.kind === "access-matrix") {
      crumbs.push({ label: "Access matrix" });
    } else if (parsed.kind === "catalog") {
      if (selectedCatalog) {
        crumbs.push({ label: "Catalog", onClick: () => onDetailChange("catalog") });
        crumbs.push({ label: selectedCatalog.name });
      } else {
        crumbs.push({ label: "Catalog" });
      }
    } else if (parsed.kind === "new") {
      const seed = parsed.seedKey ? catalogByKey.get(parsed.seedKey) : null;
      crumbs.push({ label: seed ? `Add ${seed.name}` : "Add integration" });
    }

    return (
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-3 border-b border-border/60 bg-background px-6 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <nav aria-label="Breadcrumb" className="flex min-w-0 items-center gap-2 text-sm">
          {crumbs.map((c, idx) => (
            <span key={`${c.label}-${idx}`} className="flex min-w-0 items-center gap-2">
              {idx > 0 && (
                <span aria-hidden="true" className="text-muted-foreground/50">
                  /
                </span>
              )}
              {c.onClick ? (
                <button
                  type="button"
                  onClick={c.onClick}
                  className="text-muted-foreground transition-colors hover:text-foreground"
                >
                  <FadeText>{c.label}</FadeText>
                </button>
              ) : (
                <FadeText className="font-semibold text-foreground">{c.label}</FadeText>
              )}
            </span>
          ))}
        </nav>
      </header>
    );
  })();

  const body = (() => {
    if (error) {
      return (
        <div
          role="alert"
          className="flex items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3.5 py-2.5 text-sm text-destructive"
        >
          <Icon icon={AlertCircleIcon} className="size-4 shrink-0" />
          <span>{error}</span>
        </div>
      );
    }

    if (parsed.kind === "compliance") {
      return <OrgComplianceView onOpenIntegration={(slug, tab) => onDetailChange(`${slug}/${tab}`)} />;
    }

    if (parsed.kind === "access-matrix") {
      return <AccessMatrixView />;
    }

    if (parsed.kind === "new") {
      const seed = parsed.seedKey ? (catalogByKey.get(parsed.seedKey) ?? null) : null;
      return (
        <CreateIntegrationForm
          key={`${seed?.key ?? "custom"}:${parsed.presetTrack ?? "auto"}`}
          seed={seed}
          presetTrack={parsed.presetTrack}
          teams={teams}
          existingSlugs={(integrations ?? []).map((i) => i.name)}
          onCancel={() => onDetailChange(seed ? `catalog/${seed.key}` : null)}
          onCreated={async (slug) => {
            onDetailChange(`${slug}/access`);
          }}
        />
      );
    }

    if (parsed.kind === "catalog") {
      if (selectedCatalog) {
        const installedForKind = (integrations ?? []).filter((i) => i.kind === selectedCatalog.key);
        return (
          <CatalogLanding
            entry={selectedCatalog}
            installedCount={installedForKind.length}
            onInstall={(track) =>
              onDetailChange(track ? `new/${selectedCatalog.key}:${track}` : `new/${selectedCatalog.key}`)
            }
          />
        );
      }
      return (
        <CatalogDirectory
          catalog={catalog}
          installedKinds={new Set((integrations ?? []).map((i) => i.kind))}
          onSelect={(key) => onDetailChange(`catalog/${key}`)}
          onCustom={() => onDetailChange("new")}
        />
      );
    }

    if (parsed.kind === "installed") {
      if (!integrationsLoaded) return <SkeletonRows rows={5} />;
      if (!selectedInstalled) {
        return (
          <EmptyState
            icon={Plug01Icon}
            title="Integration not found"
            hint="This integration may have been deleted or renamed."
            action={
              <Button size="sm" variant="outline" onClick={() => onDetailChange(null)}>
                Back to integrations
              </Button>
            }
          />
        );
      }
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

      const siblings = (integrations ?? []).filter(
        (other) =>
          other.name !== selectedInstalled.name && serviceKeyForRow(other) === serviceKeyForRow(selectedInstalled),
      );

      return (
        <InstalledDetail
          key={selectedInstalled.name}
          row={effectiveRow}
          tab={parsed.tab}
          iconUrl={catalogEntry?.icon_url}
          teams={teams}
          siblings={siblings}
          onTabChange={(nextTab) => onDetailChange(`${selectedInstalled.name}/${nextTab}`)}
          onOpenSibling={(slug) => onDetailChange(`${slug}/overview`)}
          onChanged={onLiveStateChanged}
          onDeleted={async () => {
            onDetailChange(null);
          }}
        />
      );
    }

    /* ---------- Proposal B: Service-Grouped Directory Index ---------- */
    const reqPct =
      compliance && compliance.total_required_active > 0
        ? `${Math.round((compliance.connected_required_active / compliance.total_required_active) * 100)}% required connected`
        : null;

    return (
      <div className="space-y-6">
        <div className="flex flex-wrap items-end justify-between gap-4 border-b border-border pb-5">
          <div>
            <h1 className="text-lg font-semibold tracking-tight text-foreground">Integrations</h1>
            <p className="mt-1 max-w-2xl text-sm text-muted-foreground">
              Each service runs Personal and Shared integrations separately with independent team rules, compliance
              tracking, and locked credentials.
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-3">
            {usageSummary && (
              <span className="whitespace-nowrap text-sm tabular-nums text-muted-foreground">
                {compactCount(usageSummary.totals.calls)} calls ·{" "}
                {formatErrorRate(usageSummary.totals.errors, usageSummary.totals.calls)} failed
                {reqPct ? ` · ${reqPct}` : ""}
              </span>
            )}
            <div className="relative w-52">
              <Icon
                icon={Search01Icon}
                className="pointer-events-none absolute left-2.5 top-2 size-3.5 text-muted-foreground"
              />
              <Input
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                placeholder="Filter services…"
                aria-label="Filter services"
                className="h-8 pl-8 text-sm"
              />
            </div>
          </div>
        </div>

        {/* Two-column model legend explaining Personal vs Shared */}
        <div className="grid gap-6 border-b border-border pb-5 md:grid-cols-2">
          <div className="flex items-start gap-3">
            <span className="mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-md border border-border text-foreground">
              <Icon icon={UserCheck01Icon} className="size-4" />
            </span>
            <div>
              <div className="text-sm font-semibold text-foreground">Personal integration</div>
              <p className="mt-0.5 text-sm text-muted-foreground">
                Members sign in with their own account. Actions run under their individual permissions and never power
                autonomous routines.
              </p>
            </div>
          </div>
          <div className="flex items-start gap-3">
            <span className="mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-md border border-border text-foreground">
              <Icon icon={Key01Icon} className="size-4" />
            </span>
            <div>
              <div className="text-sm font-semibold text-foreground">Shared integration</div>
              <p className="mt-0.5 text-sm text-muted-foreground">
                Org-managed service credential scoped to Guild teams and a tool ceiling. Can power scheduled tasks and
                autonomous agents.
              </p>
            </div>
          </div>
        </div>

        {!integrationsLoaded ? (
          <SkeletonRows rows={5} />
        ) : serviceGroups.length === 0 ? (
          <EmptyState
            icon={Wrench01Icon}
            title={integrations?.length ? "No matching integrations" : "No integrations installed yet"}
            hint={
              integrations?.length
                ? "Try clearing your search filter."
                : "Browse the catalog to add a Personal or Shared integration, or connect a custom MCP server."
            }
            action={
              !integrations?.length ? (
                <div className="flex items-center gap-2">
                  <Button size="sm" variant="outline" onClick={() => onDetailChange("catalog")}>
                    Browse catalog
                  </Button>
                  <Button size="sm" onClick={() => onDetailChange("new")}>
                    <Icon icon={Add01Icon} className="size-4" /> Custom MCP
                  </Button>
                </div>
              ) : undefined
            }
          />
        ) : (
          <div className="divide-y divide-border">
            {serviceGroups.map((group) => {
              const hasPersonal = group.rows.some((r) => integrationTrackKind(r) === "personal");
              const hasShared = group.rows.some((r) => integrationTrackKind(r) === "shared");
              const missingTrack: "personal" | "shared" | null =
                hasPersonal && !hasShared
                  ? "shared"
                  : hasShared && !hasPersonal && group.allowMemberAuth
                    ? "personal"
                    : null;

              return (
                <section key={group.key} className="py-5 first:pt-1">
                  <div className="flex flex-wrap items-center justify-between gap-3 pb-3">
                    <div className="flex min-w-0 items-center gap-3">
                      <BrandMark iconUrl={group.iconUrl} label={group.name} size="size-9" />
                      <div className="min-w-0">
                        <FadeText as="h2" className="text-base font-semibold text-foreground">
                          {group.name}
                        </FadeText>
                        <FadeText as="p" className="text-sm text-muted-foreground">
                          {group.description}
                        </FadeText>
                      </div>
                    </div>
                    <div className="whitespace-nowrap text-sm tabular-nums text-muted-foreground">
                      {group.rows.length} {group.rows.length === 1 ? "integration" : "integrations"}
                      {usageSummary ? ` · ${compactCount(group.totalCalls)} calls (30d)` : ""}
                    </div>
                  </div>

                  <div className="space-y-0.5 sm:pl-12">
                    {group.rows.map((row) => {
                      const track = integrationTrackKind(row);
                      const usage = usageBySlug.get(row.name);
                      const comp = complianceBySlug.get(row.name);
                      const compGaps = comp ? comp.required_active_missing + comp.required_active_expired : 0;
                      const needsAttention = row.last_probe_status === "error" || compGaps > 0;
                      const statusText = !row.enabled
                        ? "Off"
                        : row.last_probe_status === "error"
                          ? "Connection error"
                          : compGaps > 0
                            ? `${compGaps} need action`
                            : "Healthy";
                      const statusTone =
                        row.last_probe_status === "error"
                          ? "text-destructive"
                          : compGaps > 0
                            ? "text-amber-600 dark:text-amber-400"
                            : "text-muted-foreground";

                      return (
                        <button
                          key={row.name}
                          type="button"
                          onClick={() => onDetailChange(`${row.name}/overview`)}
                          className="grid w-full grid-cols-1 items-center gap-3 rounded-md border-t border-border/60 px-2.5 py-2.5 text-left transition-colors hover:bg-accent/50 md:grid-cols-[13rem_minmax(0,1fr)_9.5rem_8.5rem_1rem]"
                        >
                          <div className="min-w-0">
                            <div className="flex items-center gap-2 text-sm font-medium text-foreground">
                              {track === "personal" ? (
                                <Icon icon={UserCheck01Icon} className="size-4 shrink-0 text-muted-foreground" />
                              ) : (
                                <Icon icon={Key01Icon} className="size-4 shrink-0 text-muted-foreground" />
                              )}
                              <FadeText>{row.label || row.name}</FadeText>
                            </div>
                            <FadeText className="pl-6 font-mono text-sm text-muted-foreground">{row.name}</FadeText>
                          </div>

                          <div className="min-w-0">
                            <FadeText className="text-sm text-foreground">{trackAudienceLine(row)}</FadeText>
                            <FadeText className="text-sm text-muted-foreground">{trackDetailLine(row, comp)}</FadeText>
                          </div>

                          <div className="flex items-center gap-2.5 md:justify-end">
                            <Sparkline byDay={usage?.by_day} warn={needsAttention} />
                            <div className="text-right tabular-nums">
                              <div className="text-sm font-medium text-foreground">
                                {usage ? compactCount(usage.calls) : "0"}
                              </div>
                              <div className="text-sm text-muted-foreground">30d</div>
                            </div>
                          </div>

                          <div className={`flex items-center gap-1.5 text-sm md:justify-end ${statusTone}`}>
                            <StatusDot row={row} needsAttention={needsAttention} />
                            <span>{statusText}</span>
                          </div>

                          <Icon icon={ArrowRight01Icon} className="hidden size-3.5 text-muted-foreground/60 md:block" />
                        </button>
                      );
                    })}

                    {missingTrack && catalogByKey.has(group.key) && (
                      <button
                        type="button"
                        onClick={() => onDetailChange(`new/${group.key}:${missingTrack}`)}
                        className="mt-1 inline-flex items-center gap-1.5 px-2.5 py-1.5 text-sm text-muted-foreground transition-colors hover:text-foreground"
                      >
                        <Icon icon={Add01Icon} className="size-3.5" />
                        <span>
                          Add a separate {missingTrack === "shared" ? "Shared" : "Personal"} {group.name} integration
                        </span>
                      </button>
                    )}
                  </div>
                </section>
              );
            })}
          </div>
        )}
      </div>
    );
  })();

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      {topbar}
      <div className="min-h-0 flex-1 overflow-y-auto overscroll-none" data-scrollable>
        <div className="mx-auto w-full max-w-5xl px-6 pb-16 pt-6 sm:px-10">{body}</div>
      </div>
    </div>
  );
}

/* ---------- Installed Integration Detail (Governance First, Locked Connection Last) ---------- */

function InstalledDetail({
  row,
  tab,
  iconUrl,
  teams,
  siblings,
  onTabChange,
  onOpenSibling,
  onChanged,
  onDeleted,
}: {
  row: IntegrationRow;
  tab: InstalledTab;
  iconUrl?: string;
  teams: OrgTeamRow[];
  siblings: IntegrationRow[];
  onTabChange: (tab: InstalledTab) => void;
  onOpenSibling: (slug: string) => void;
  onChanged: () => Promise<void>;
  onDeleted: () => Promise<void>;
}) {
  const [probing, setProbing] = useState(false);
  const [usage, setUsage] = useState<IntegrationUsageResponse | null>(null);
  const { compliance } = useAdminCompliance();

  const hasPersonal = isMemberAuthAllowed(row) && Boolean(row.member_auth?.enabled);
  const trackKind = integrationTrackKind(row);
  const adoption: IntegrationAdoptionResponse | null = hasPersonal ? (compliance?.adoptions?.[row.name] ?? null) : null;

  useEffect(() => {
    let active = true;
    setUsage(null);
    void getIntegrationUsage(row.name, 30)
      .then((res) => {
        if (active) setUsage(res);
      })
      .catch(() => {});
    return () => {
      active = false;
    };
  }, [row.name]);

  // Automatically refresh stale tool catalogs in the background when opening an enabled integration.
  // The server enforces the 5-minute freshness window, single-flight deduplication, and diff-before-write.
  const autoRefreshedKeyRef = useRef<string | null>(null);
  useEffect(() => {
    if (!row.enabled) return;
    const key = `${row.name}:enabled`;
    if (autoRefreshedKeyRef.current === key) return;
    autoRefreshedKeyRef.current = key;
    void probeIntegration(row.name, undefined, { ifStaleSeconds: 300 }).catch(() => {});
  }, [row.name, row.enabled]);

  const runSync = async (connection?: string, mode: "refresh" | "test" = "refresh") => {
    setProbing(true);
    try {
      const res = await probeIntegration(row.name, connection);
      if (res.ok) {
        const count = res.tools?.length ?? 0;
        const via = res.probed_connection ? ` via ${res.probed_connection}` : "";
        toast.success(
          mode === "test"
            ? `Connection verified · ${count} tools${via}`
            : `Synced ${count} tools from ${row.label || row.name}${via}`,
        );
        await onChanged();
      } else {
        toast.error(res.error || (mode === "test" ? "Connection test failed" : "Tool refresh failed"));
      }
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setProbing(false);
    }
  };

  const [confirmDeleteOpen, setConfirmDeleteOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const confirmRemove = async () => {
    if (deleting) return;
    setDeleting(true);
    try {
      await deleteIntegration(row.name);
      setConfirmDeleteOpen(false);
      toast.success(`Deleted ${row.label || row.name}`);
      await onDeleted();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setDeleting(false);
    }
  };

  const descriptionLine =
    trackKind === "personal"
      ? "Personal integration: each member connects their own account. Actions run under their personal permissions and never power autonomous routines."
      : trackKind === "both"
        ? "Runs both Personal member auth and Shared service credentials. Prefer separate integrations when roles diverge."
        : "Shared integration: organization-managed service credentials gated by Guild teams and tool ceilings. Can be enabled for autonomous routines.";

  const adoptionTabLabel =
    adoption && adoption.required_active_total > 0
      ? `Adoption · ${adoption.required_active_connected}/${adoption.required_active_total}`
      : "Adoption";

  const leftTabs: [InstalledTab, string][] = [
    ["overview", "Overview"],
    ["access", "Access & Teams"],
    ["tools", `Tools${row.discovered_tools?.length ? ` (${row.discovered_tools.length})` : ""}`],
    ["usage", "Usage"],
    ...(hasPersonal ? ([["adoption", adoptionTabLabel]] as [InstalledTab, string][]) : []),
  ];

  const activeGaps = adoption ? adoption.required_active_missing + adoption.required_active_expired : 0;

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="flex min-w-0 items-start gap-4">
          <BrandMark iconUrl={iconUrl} label={row.label || row.name} size="size-11" />
          <div className="min-w-0">
            <div className="flex flex-wrap items-baseline gap-2.5">
              <FadeText as="h1" className="text-lg font-semibold tracking-tight text-foreground">
                {row.label || row.name}
              </FadeText>
              <code className="font-mono text-sm text-muted-foreground">{row.name}</code>
            </div>
            <p className="mt-1 max-w-2xl text-sm text-muted-foreground">{descriptionLine}</p>
            <p className="mt-2 flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
              <StatusDot row={row} needsAttention={activeGaps > 0} />
              <span className="text-foreground">
                {!row.enabled ? "Off" : row.last_probe_status === "error" ? "Connection error" : "Healthy"}
              </span>
              <span aria-hidden="true">·</span>
              <span>{trackAudienceLine(row)}</span>
              {adoption && adoption.required_active_total > 0 && (
                <>
                  <span aria-hidden="true">·</span>
                  <span className="tabular-nums">
                    {adoption.required_active_connected}/{adoption.required_active_total} active connected
                  </span>
                </>
              )}
              {usage && (
                <>
                  <span aria-hidden="true">·</span>
                  <span className="tabular-nums">{compactCount(usage.totals.calls)} calls (30d)</span>
                </>
              )}
            </p>
          </div>
        </div>
        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <EnableSwitch row={row} onChanged={onChanged} />
        </div>
      </div>

      {/* Tab bar: Governance first, Locked Connection right-aligned last */}
      <div
        role="tablist"
        aria-label="Integration sections"
        className="flex flex-wrap items-center gap-1 border-b border-border"
      >
        {leftTabs.map(([id, label]) => {
          const active = tab === id || (id === "usage" && tab === "audit");
          return (
            <button
              key={id}
              type="button"
              role="tab"
              aria-selected={active}
              onClick={() => onTabChange(id)}
              className={`-mb-px border-b-2 px-3 py-2 text-sm transition-colors ${
                active
                  ? "border-foreground font-medium text-foreground"
                  : "border-transparent text-muted-foreground hover:text-foreground"
              }`}
            >
              {label}
            </button>
          );
        })}

        <button
          type="button"
          role="tab"
          aria-selected={tab === "connection"}
          onClick={() => onTabChange("connection")}
          className={`-mb-px ml-auto inline-flex items-center gap-1.5 border-b-2 px-3 py-2 text-sm transition-colors ${
            tab === "connection"
              ? "border-foreground font-medium text-foreground"
              : "border-transparent text-muted-foreground hover:text-foreground"
          }`}
        >
          <Icon icon={SquareLock02Icon} className="size-3.5" />
          <span>Connection</span>
        </button>
      </div>

      {/* Tab content */}
      {tab === "overview" && (
        <OverviewTab
          row={row}
          usage={usage}
          adoption={adoption}
          siblings={siblings}
          onRetry={() => runSync(undefined, "test")}
          retrying={probing}
          onTabChange={onTabChange}
          onOpenSibling={onOpenSibling}
        />
      )}
      {tab === "access" && (
        <AccessTab
          row={row}
          teams={teams}
          adoption={adoption}
          siblings={siblings}
          onChanged={onChanged}
          onOpenConnection={() => onTabChange("connection")}
          onOpenAdoption={() => onTabChange("adoption")}
        />
      )}
      {tab === "tools" && (
        <ToolsTab
          row={row}
          usage={usage}
          onChanged={onChanged}
          onRefresh={() => runSync(undefined, "refresh")}
          refreshing={probing}
        />
      )}
      {(tab === "usage" || tab === "audit") && (
        <UsageTab
          slug={row.name}
          initialUsage={usage}
          view={tab === "audit" ? "audit" : "analytics"}
          onViewChange={(next) => onTabChange(next === "audit" ? "audit" : "usage")}
        />
      )}
      {tab === "adoption" && (
        <AdoptionTab slug={row.name} initialAdoption={adoption} onOpenAccess={() => onTabChange("access")} />
      )}
      {tab === "connection" && (
        <ConnectionsTab
          row={row}
          teams={teams}
          siblings={siblings}
          onChanged={onChanged}
          onOpenSibling={onOpenSibling}
          onDelete={() => setConfirmDeleteOpen(true)}
          onTestConnection={() => runSync(undefined, "test")}
          testingConnection={probing}
        />
      )}

      <AlertDialog
        open={confirmDeleteOpen}
        onOpenChange={(open) => {
          if (!open && !deleting) setConfirmDeleteOpen(false);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete “{row.label || row.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently removes this integration and all member connections for it. This cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void confirmRemove();
              }}
            >
              {deleting ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

/* ---------- Overview Tab (Calm v0.7.0 Style + Live Usage & Compliance Callouts) ---------- */

function OverviewTab({
  row,
  usage,
  adoption,
  siblings,
  onRetry,
  retrying,
  onTabChange,
  onOpenSibling,
}: {
  row: IntegrationRow;
  usage: IntegrationUsageResponse | null;
  adoption: IntegrationAdoptionResponse | null;
  siblings: IntegrationRow[];
  onRetry: () => Promise<void>;
  retrying: boolean;
  onTabChange: (tab: InstalledTab) => void;
  onOpenSibling: (slug: string) => void;
}) {
  const shared = row.shared_connections ?? [];
  const ma = row.member_auth;
  const activeGaps = adoption ? adoption.required_active_missing + adoption.required_active_expired : 0;

  type PriorityItem = {
    key: string;
    kind: "personal" | "shared";
    title: string;
    slug?: string;
    enabled: boolean;
    ceiling: ToolCeiling;
    audienceSummary: string;
    allowAutonomous?: boolean;
  };
  const priorityItems: PriorityItem[] = [];
  if (isMemberAuthAllowed(row) && ma?.enabled) {
    priorityItems.push({
      key: "personal",
      kind: "personal",
      title: "Personal (Member Auth)",
      enabled: true,
      ceiling: ma.ceiling,
      audienceSummary: formatAudienceSummary(ma.audience_mode, ma.allowed_teams, ma.required_teams),
    });
  }
  for (const sc of shared) {
    priorityItems.push({
      key: `shared:${sc.name}`,
      kind: "shared",
      title: `Shared: ${sc.label || sc.name}`,
      slug: sc.name,
      enabled: sc.enabled,
      ceiling: sc.ceiling,
      audienceSummary: formatAudienceSummary(sc.audience_mode, sc.allowed_teams),
      allowAutonomous: sc.allow_autonomous,
    });
  }

  return (
    <div className="space-y-8">
      {row.last_probe_status === "error" && row.last_probe_error && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-4 rounded-lg border border-destructive/40 bg-destructive/5 px-4 py-3.5 text-sm"
        >
          <div className="flex items-start gap-2.5 text-destructive">
            <Icon icon={AlertCircleIcon} className="mt-0.5 size-4 shrink-0" />
            <div>
              <div className="font-medium">Last tool sync failed</div>
              <div className="mt-0.5 font-mono">{row.last_probe_error}</div>
            </div>
          </div>
          <Button variant="outline" size="sm" onClick={() => void onRetry()} disabled={retrying}>
            Retry
          </Button>
        </div>
      )}

      {activeGaps > 0 && adoption && (
        <div className="flex flex-wrap items-center justify-between gap-4 rounded-lg border border-amber-500/40 bg-amber-500/5 px-4 py-3.5 text-sm">
          <div className="flex items-start gap-2.5">
            <Icon icon={AlertCircleIcon} className="mt-0.5 size-4 shrink-0 text-amber-600 dark:text-amber-400" />
            <div>
              <div className="font-medium text-foreground">
                {activeGaps} active required {activeGaps === 1 ? "member needs" : "members need"} attention
              </div>
              <p className="mt-0.5 text-muted-foreground">
                {adoption.required_active_missing} not connected · {adoption.required_active_expired} token expired
                across required teams.
              </p>
            </div>
          </div>
          <Button variant="outline" size="sm" onClick={() => onTabChange("adoption")}>
            View adoption
          </Button>
        </div>
      )}

      {/* Embedded 30-day Usage Snapshot (v0.7.0 style) */}
      <section className="space-y-4 border-b border-border pb-8">
        <div className="flex items-center justify-between gap-2">
          <h2 className="text-sm font-semibold text-foreground">Last 30 days</h2>
          <button
            type="button"
            onClick={() => onTabChange("usage")}
            className="text-sm text-muted-foreground hover:text-foreground"
          >
            Full usage breakdown →
          </button>
        </div>
        {usage && usage.totals.calls > 0 ? (
          <>
            <UsageStats totals={usage.totals} />
            <CallsChart byDay={usage.by_day} days={usage.days} height={130} />
          </>
        ) : (
          <p className="text-sm text-muted-foreground">
            No tool calls recorded in the last 30 days. Usage appears here once members or agents invoke tools.
          </p>
        )}
      </section>

      {/* Active connectors & priority */}
      <section className="space-y-3 border-b border-border pb-8">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-sm font-semibold text-foreground">How this integration runs</h2>
          <button
            type="button"
            onClick={() => onTabChange("access")}
            className="text-sm text-muted-foreground hover:text-foreground"
          >
            Edit access &amp; teams →
          </button>
        </div>

        {priorityItems.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            No connections configured yet. Open the Connection tab to finish setup.
          </p>
        ) : (
          <ol className="divide-y divide-border/60 border-y border-border">
            {priorityItems.map((item, idx) => (
              <li key={item.key} className="flex flex-wrap items-center justify-between gap-3 py-3 text-sm">
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  {priorityItems.length > 1 && <span className="font-mono text-muted-foreground">#{idx + 1}</span>}
                  {item.kind === "personal" ? (
                    <Icon icon={UserCheck01Icon} className="size-4 shrink-0 text-muted-foreground" />
                  ) : (
                    <Icon icon={Key01Icon} className="size-4 shrink-0 text-muted-foreground" />
                  )}
                  <span className="font-medium text-foreground">{item.title}</span>
                  {item.slug && <code className="font-mono text-muted-foreground">{item.slug}</code>}
                  {!item.enabled && <span className="text-muted-foreground">· Disabled</span>}
                </div>
                <div className="flex flex-wrap items-center gap-2 text-muted-foreground">
                  <span>{ceilingDisplayLabel(item.ceiling)}</span>
                  <span aria-hidden="true">·</span>
                  <span>{item.audienceSummary}</span>
                  {item.allowAutonomous && (
                    <span className="inline-flex items-center gap-1">
                      <span aria-hidden="true">·</span>
                      <Icon icon={Robot01Icon} className="size-3.5" /> Autonomous
                    </span>
                  )}
                </div>
              </li>
            ))}
          </ol>
        )}
      </section>

      {/* Sibling integrations + quick links */}
      {siblings.length > 0 && (
        <section className="space-y-3">
          <h2 className="text-sm font-semibold text-foreground">Related integrations for this service</h2>
          <div className="divide-y divide-border/60 border-y border-border">
            {siblings.map((sib) => (
              <div key={sib.name} className="flex flex-wrap items-center justify-between gap-3 py-3 text-sm">
                <div>
                  <div className="font-medium text-foreground">{sib.label || sib.name}</div>
                  <div className="mt-0.5 text-muted-foreground">{trackAudienceLine(sib)}</div>
                </div>
                <Button variant="outline" size="sm" onClick={() => onOpenSibling(sib.name)}>
                  Open <Icon icon={ArrowRight02Icon} className="size-3.5" />
                </Button>
              </div>
            ))}
          </div>
        </section>
      )}
    </div>
  );
}

/* ---------- Catalog Directory & Landing Page ---------- */

function CatalogDirectory({
  catalog,
  installedKinds,
  onSelect,
  onCustom,
}: {
  catalog: CatalogEntry[] | null;
  installedKinds: Set<string>;
  onSelect: (key: string) => void;
  onCustom: () => void;
}) {
  const [query, setQuery] = useState("");

  const grouped = useMemo(() => {
    const q = query.trim().toLowerCase();
    const map = new Map<string, CatalogEntry[]>();
    for (const entry of catalog ?? []) {
      if (q && !`${entry.name} ${entry.key} ${entry.short_description} ${entry.category}`.toLowerCase().includes(q)) {
        continue;
      }
      const cat = entry.category || "Other";
      const list = map.get(cat) ?? [];
      list.push(entry);
      map.set(cat, list);
    }
    return Array.from(map.entries()).sort(([a], [b]) => a.localeCompare(b));
  }, [catalog, query]);

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-end justify-between gap-4 border-b border-border pb-5">
        <div>
          <h1 className="text-lg font-semibold tracking-tight text-foreground">Integrations catalog</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            Choose a service to inspect its tools and install a Personal or Shared integration into Guild Gateway.
          </p>
        </div>
        <div className="flex items-center gap-3">
          <div className="relative w-56">
            <Icon
              icon={Search01Icon}
              className="pointer-events-none absolute left-2.5 top-2 size-3.5 text-muted-foreground"
            />
            <Input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="Search catalog…"
              className="h-8 pl-8 text-sm"
            />
          </div>
          <Button size="sm" onClick={onCustom}>
            <Icon icon={Add01Icon} className="size-3.5" /> Custom MCP
          </Button>
        </div>
      </div>

      {catalog === null ? (
        <SkeletonRows rows={6} />
      ) : grouped.length === 0 ? (
        <p className="py-8 text-center text-sm text-muted-foreground">No matching catalog entries.</p>
      ) : (
        <div className="space-y-8">
          {grouped.map(([category, entries]) => (
            <section key={category} className="space-y-2">
              <h2 className="text-sm font-semibold text-muted-foreground">{category}</h2>
              <div className="grid gap-x-8 divide-y divide-border/60 border-y border-border md:grid-cols-2">
                {entries.map((entry) => (
                  <button
                    key={entry.key}
                    type="button"
                    onClick={() => onSelect(entry.key)}
                    className="flex items-center gap-3 py-3 text-left transition-colors hover:bg-accent/40"
                  >
                    <BrandMark iconUrl={entry.icon_url} label={entry.name} size="size-9" />
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center gap-2">
                        <FadeText className="text-sm font-medium text-foreground">{entry.name}</FadeText>
                        {installedKinds.has(entry.key) && (
                          <span className="text-sm text-emerald-600 dark:text-emerald-400">· Installed</span>
                        )}
                      </div>
                      <FadeText className="text-sm text-muted-foreground">
                        {getAuthCapabilityLabel(entry)} · {stripMarkdown(entry.short_description)}
                      </FadeText>
                    </div>
                    <Icon icon={ArrowRight01Icon} className="size-3.5 shrink-0 text-muted-foreground/60" />
                  </button>
                ))}
              </div>
            </section>
          ))}
        </div>
      )}
    </div>
  );
}

function CatalogLanding({
  entry,
  installedCount,
  onInstall,
}: {
  entry: CatalogEntry;
  installedCount: number;
  onInstall: (track?: "personal" | "shared") => void;
}) {
  const capabilityLabel = getAuthCapabilityLabel(entry);
  const memberAuthAllowed = isMemberAuthAllowed(entry);

  return (
    <div className="space-y-8">
      <div className="flex flex-wrap items-start justify-between gap-4 border-b border-border pb-6">
        <div className="flex items-start gap-4">
          <BrandMark iconUrl={entry.icon_url} label={entry.name} size="size-12" />
          <div>
            <div className="flex flex-wrap items-center gap-2.5">
              <h1 className="text-lg font-semibold tracking-tight text-foreground">{entry.name}</h1>
              <CapabilityBadge label={capabilityLabel} />
            </div>
            <p className="mt-1 text-sm text-muted-foreground">
              {entry.category}
              {installedCount > 0 ? ` · ${installedCount} instance${installedCount === 1 ? "" : "s"} installed` : ""}
            </p>
            <p className="mt-3 max-w-2xl text-base text-foreground/90">{stripMarkdown(entry.short_description)}</p>
          </div>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {memberAuthAllowed && (
            <Button size="sm" onClick={() => onInstall("personal")}>
              <Icon icon={UserCheck01Icon} className="size-3.5" /> Install Personal
            </Button>
          )}
          <Button size="sm" variant={memberAuthAllowed ? "outline" : "default"} onClick={() => onInstall("shared")}>
            <Icon icon={Key01Icon} className="size-3.5" /> Install Shared
          </Button>
        </div>
      </div>

      <dl className="grid gap-6 border-b border-border pb-6 text-sm sm:grid-cols-2">
        <div>
          <dt className="text-muted-foreground">Default endpoint</dt>
          <dd className="mt-1 break-all font-mono text-foreground">{entry.fixed_url || "Custom / self-hosted URL"}</dd>
        </div>
        <div>
          <dt className="text-muted-foreground">Supported models</dt>
          <dd className="mt-1 text-foreground">
            {memberAuthAllowed
              ? "Supports separate Personal (per-member login) and Shared (org service account) integrations."
              : "Shared organization integration only — personal member accounts are not supported."}
          </dd>
        </div>
      </dl>

      {entry.tool_preview && entry.tool_preview.length > 0 && (
        <section className="space-y-3">
          <h2 className="text-sm font-semibold text-foreground">Representative tools</h2>
          <ul className="divide-y divide-border/60 border-y border-border">
            {entry.tool_preview.map((t) => (
              <li key={t.name} className="py-2.5 text-sm">
                <div className="font-mono font-medium text-foreground [overflow-wrap:anywhere]">{t.name}</div>
                {t.description && (
                  <p className="mt-0.5 text-muted-foreground [overflow-wrap:anywhere]">
                    {stripMarkdown(t.description)}
                  </p>
                )}
              </li>
            ))}
          </ul>
        </section>
      )}
    </div>
  );
}

/* ---------- Create / Install Form (Explicit Personal vs Shared Choice) ---------- */

const INSTALL_MEMBER_AUTH_OPTIONS: readonly { id: MemberAuthMethod; title: string }[] = [
  { id: "oauth_dcr", title: "App-less OAuth (DCR)" },
  { id: "oauth_static", title: "OAuth App (Static)" },
  { id: "personal_token", title: "Personal API token" },
];

function CreateIntegrationForm({
  seed,
  presetTrack,
  teams,
  existingSlugs,
  onCancel,
  onCreated,
}: {
  seed: CatalogEntry | null;
  presetTrack: "personal" | "shared" | null;
  teams: OrgTeamRow[];
  existingSlugs: string[];
  onCancel: () => void;
  onCreated: (slug: string) => Promise<void>;
}) {
  const memberAuthAllowed = isMemberAuthAllowed(seed);
  const supportedModes = getSupportedMemberAuthModes(seed);
  const initialTrack: "personal" | "shared" = !memberAuthAllowed
    ? "shared"
    : presetTrack
      ? presetTrack
      : seed?.default_mode === "per_user_oauth"
        ? "personal"
        : "shared";

  const existingSlugSet = useMemo(() => new Set(existingSlugs.map((s) => s.toLowerCase())), [existingSlugs]);

  const suggestSlug = (targetTrack: "personal" | "shared", preferTrackSuffix = false): string => {
    if (!seed) return "";
    if (!preferTrackSuffix && !presetTrack && !existingSlugSet.has(seed.key.toLowerCase())) return seed.key;
    const base = `${seed.key}-${targetTrack}`;
    if (!existingSlugSet.has(base.toLowerCase())) return base;
    for (let n = 2; n < 1000; n++) {
      const candidate = `${base}-${n}`;
      if (!existingSlugSet.has(candidate.toLowerCase())) return candidate;
    }
    return base;
  };

  const suggestLabel = (targetTrack: "personal" | "shared", preferTrackSuffix = false): string => {
    if (!seed) return "";
    if (!preferTrackSuffix && !presetTrack && !existingSlugSet.has(seed.key.toLowerCase())) return seed.name;
    return `${seed.name} · ${targetTrack === "personal" ? "Personal" : "Shared"}`;
  };

  const [track, setTrack] = useState<"personal" | "shared">(initialTrack);
  const [slug, setSlug] = useState(() => suggestSlug(initialTrack));
  const [label, setLabel] = useState(() => suggestLabel(initialTrack));
  const [url, setUrl] = useState(seed?.fixed_url ?? "");

  // Member Auth fields
  const [maMethod, setMaMethod] = useState<MemberAuthMethod>(getDefaultMemberAuthMethod(seed));
  const [maCeiling, setMaCeiling] = useState<ToolCeiling>("");
  const [maAudienceMode, setMaAudienceMode] = useState<AudienceMode>("org");
  const [maTeamsText, setMaTeamsText] = useState("");
  const [maRequiredTeams, setMaRequiredTeams] = useState<string[]>([]);
  const [oauthClientId, setOauthClientId] = useState("");
  const [oauthClientSecret, setOauthClientSecret] = useState("");

  // Shared connection fields
  const [sharedCeiling, setSharedCeiling] = useState<ToolCeiling>("");
  const [sharedAudience, setSharedAudience] = useState<AudienceMode>("teams");
  const [sharedTeamsText, setSharedTeamsText] = useState("");
  const [sharedAutonomous, setSharedAutonomous] = useState(false);
  const [headerName, setHeaderName] = useState(seed?.headers?.[0] || "Authorization");
  const [headerValue, setHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);

  const switchTrack = (next: "personal" | "shared") => {
    setTrack(next);
    if (seed) {
      setSlug(suggestSlug(next, true));
      setLabel(suggestLabel(next, true));
    }
  };

  const cleanSlug = slug.trim().toLowerCase();
  const callbackUrl = `${serverUrl().replace(/\/$/, "")}/oauth/mcp/callback`;
  const availableModeOptions = INSTALL_MEMBER_AUTH_OPTIONS.filter((opt) => supportedModes.includes(opt.id));

  const toggleReqTeam = (teamName: string, checked: boolean) => {
    setMaRequiredTeams((prev) => (checked ? [...prev, teamName].sort() : prev.filter((t) => t !== teamName)));
  };

  const submit = async () => {
    const isPersonal = memberAuthAllowed && track === "personal";
    if (!cleanSlug || !url.trim()) {
      toast.error("Slug and upstream MCP URL are required");
      return;
    }
    if (existingSlugSet.has(cleanSlug)) {
      toast.error(`An integration with slug "${cleanSlug}" already exists. Choose a unique slug.`);
      return;
    }
    setSaving(true);
    try {
      const sharedSecrets: Record<string, string> = {};
      if (!isPersonal && headerName.trim() && headerValue.trim()) {
        sharedSecrets[headerName.trim()] = headerValue.trim();
      }
      const memberSecrets: Record<string, string> = {};
      if (isPersonal && maMethod !== "personal_token" && oauthClientSecret.trim()) {
        memberSecrets.oauth_client_secret = oauthClientSecret.trim();
      }

      await upsertIntegration(cleanSlug, {
        kind: seed?.key ?? "custom",
        label: label.trim() || cleanSlug,
        url: url.trim(),
        enabled: true,
        mode: isPersonal ? "per_user_oauth" : "shared",
        tool_curation: {},
        member_auth: {
          enabled: isPersonal,
          method: maMethod,
          ceiling: maCeiling,
          audience_mode: maAudienceMode,
          allowed_teams: maAudienceMode === "teams" ? parseTeamsInput(maTeamsText) : [],
          required_teams: isPersonal ? maRequiredTeams : [],
          oauth_config:
            isPersonal && maMethod !== "personal_token"
              ? {
                  client_id: oauthClientId.trim() || undefined,
                  static_oauth_required: maMethod === "oauth_static",
                }
              : {},
          secrets: Object.keys(memberSecrets).length > 0 ? memberSecrets : undefined,
        },
        shared_connections: !isPersonal
          ? [
              {
                name: "default",
                label: "Default",
                priority: 100,
                enabled: true,
                ceiling: sharedCeiling,
                audience_mode: sharedAudience,
                allowed_teams: sharedAudience === "teams" ? parseTeamsInput(sharedTeamsText) : [],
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
    <div className="space-y-8">
      <div className="flex items-start justify-between gap-4 border-b border-border pb-5">
        <div className="flex items-center gap-3.5">
          <BrandMark iconUrl={seed?.icon_url} label={seed?.name ?? "Custom MCP"} size="size-10" />
          <div>
            <h1 className="text-lg font-semibold tracking-tight text-foreground">
              {seed ? `Add ${seed.name} integration` : "Connect custom MCP server"}
            </h1>
            <p className="mt-0.5 text-sm text-muted-foreground">
              Choose Personal or Shared — each integration keeps one clear credential model and locks low-level
              credentials after saving.
            </p>
          </div>
        </div>
        <Button variant="ghost" size="sm" onClick={onCancel}>
          Cancel
        </Button>
      </div>

      {/* Step 1: Personal vs Shared Model Picker */}
      {memberAuthAllowed ? (
        <section className="space-y-3 border-b border-border pb-6">
          <h2 className="text-sm font-semibold text-foreground">Integration model</h2>
          <div className="grid gap-3 sm:grid-cols-2">
            <button
              type="button"
              aria-pressed={track === "personal"}
              onClick={() => switchTrack("personal")}
              className={`rounded-lg border p-4 text-left transition-colors ${
                track === "personal"
                  ? "border-foreground bg-accent/40"
                  : "border-border bg-background hover:border-muted-foreground/50"
              }`}
            >
              <div className="flex items-center gap-2 text-sm font-semibold text-foreground">
                <Icon icon={UserCheck01Icon} className="size-4" /> Personal integration
              </div>
              <p className="mt-1 text-sm text-muted-foreground">
                Each member signs in with their own account. Actions run under their permissions and never power
                autonomous routines.
              </p>
            </button>

            <button
              type="button"
              aria-pressed={track === "shared"}
              onClick={() => switchTrack("shared")}
              className={`rounded-lg border p-4 text-left transition-colors ${
                track === "shared"
                  ? "border-foreground bg-accent/40"
                  : "border-border bg-background hover:border-muted-foreground/50"
              }`}
            >
              <div className="flex items-center gap-2 text-sm font-semibold text-foreground">
                <Icon icon={Key01Icon} className="size-4" /> Shared integration
              </div>
              <p className="mt-1 text-sm text-muted-foreground">
                Org-managed service credential scoped to Guild teams and a tool ceiling. Can power scheduled tasks and
                autonomous agents.
              </p>
            </button>
          </div>
        </section>
      ) : (
        <div className="flex items-start gap-2.5 border-b border-border pb-5 text-sm text-muted-foreground">
          <Icon icon={InformationCircleIcon} className="mt-0.5 size-4 shrink-0" />
          <span>
            Organization shared integration only — personal member accounts are not supported for this service.
          </span>
        </div>
      )}

      {/* Step 2: Identity & Endpoint */}
      <section className="space-y-4 border-b border-border pb-6">
        <h2 className="text-sm font-semibold text-foreground">Identity &amp; endpoint</h2>
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Slug" hint="Lowercase identifier (e.g. hubspot-personal, hubspot-shared).">
            <Input
              value={slug}
              onChange={(e) => setSlug(e.target.value)}
              placeholder="hubspot-personal"
              className="font-mono"
            />
          </Field>
          <Field label="Display label">
            <Input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="HubSpot · Personal" />
          </Field>
          <div className="sm:col-span-2">
            <Field label="Upstream MCP URL">
              <Input
                value={url}
                onChange={(e) => setUrl(e.target.value)}
                placeholder="https://mcp.example.com/mcp"
                className="font-mono"
              />
            </Field>
          </div>
        </div>
      </section>

      {/* Step 3: Model-specific setup */}
      {memberAuthAllowed && track === "personal" ? (
        <section className="space-y-5">
          <h2 className="text-sm font-semibold text-foreground">Personal sign-in &amp; initial teams</h2>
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
                className={`rounded-md border px-3 py-2 text-left text-sm font-medium transition-colors ${
                  maMethod === opt.id
                    ? "border-foreground bg-accent/50 text-foreground"
                    : "border-border bg-background text-muted-foreground hover:text-foreground"
                }`}
              >
                {opt.title}
              </button>
            ))}
          </div>

          <p className="text-sm text-muted-foreground">{MEMBER_AUTH_GUIDANCE[maMethod]}</p>

          {maMethod === "oauth_static" && (
            <div className="space-y-3">
              <div className="flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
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

          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Tool ceiling">
              <Select
                value={ceilingToSelectValue(maCeiling)}
                onValueChange={(v) => setMaCeiling(ceilingFromSelectValue(v))}
              >
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={CEILING_NONE}>No ceiling</SelectItem>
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
                  <SelectItem value="teams">Specific teams</SelectItem>
                  <SelectItem value="admins">Admins only</SelectItem>
                </SelectContent>
              </Select>
            </Field>
          </div>

          {maAudienceMode === "teams" && (
            <AllowedTeamsEditor value={maTeamsText} onChange={setMaTeamsText} teams={teams} />
          )}

          {teams.length > 0 && (
            <div className="space-y-2">
              <div className="text-sm font-medium text-muted-foreground">Required for team onboarding (optional)</div>
              <div className="flex flex-wrap gap-2">
                {teams.map((t) => (
                  <label
                    key={t.id}
                    className="inline-flex cursor-pointer items-center gap-1.5 rounded border border-border px-2.5 py-1 text-sm"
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
        </section>
      ) : (
        <section className="space-y-5">
          <h2 className="text-sm font-semibold text-foreground">Shared credentials &amp; initial access</h2>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Shared tool ceiling">
              <Select
                value={ceilingToSelectValue(sharedCeiling)}
                onValueChange={(v) => setSharedCeiling(ceilingFromSelectValue(v))}
              >
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={CEILING_NONE}>No ceiling</SelectItem>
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
                  <SelectItem value="teams">Specific teams</SelectItem>
                  <SelectItem value="admins">Admins only</SelectItem>
                </SelectContent>
              </Select>
            </Field>
          </div>

          {sharedAudience === "teams" && (
            <AllowedTeamsEditor value={sharedTeamsText} onChange={setSharedTeamsText} teams={teams} />
          )}

          <label className="flex items-center gap-2 text-sm text-foreground">
            <input type="checkbox" checked={sharedAutonomous} onChange={(e) => setSharedAutonomous(e.target.checked)} />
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
        </section>
      )}

      <div className="flex items-center justify-end gap-2 border-t border-border pt-5">
        <Button variant="ghost" size="sm" onClick={onCancel} disabled={saving}>
          Cancel
        </Button>
        <Button size="sm" onClick={() => void submit()} disabled={saving}>
          {saving ? "Installing…" : "Install & save"}
        </Button>
      </div>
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
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border pb-5">
        <div>
          <h1 className="text-lg font-semibold tracking-tight text-foreground">Member access matrix</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            Effective tools reachable per member from Guild team memberships and personal connection status.
          </p>
        </div>
        <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
          <Icon icon={RefreshIcon} className={`size-3.5 ${loading ? "animate-spin" : ""}`} /> Refresh
        </Button>
      </div>

      <div className="relative max-w-md">
        <Icon
          icon={Search01Icon}
          className="pointer-events-none absolute left-2.5 top-2 size-3.5 text-muted-foreground"
        />
        <Input
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          placeholder="Filter by member, team, or tool…"
          className="h-8 pl-8 text-sm"
        />
      </div>

      {loading && members === null ? (
        <SkeletonRows rows={5} />
      ) : filtered.length === 0 ? (
        <p className="py-8 text-center text-sm text-muted-foreground">No matching members.</p>
      ) : (
        <ul className="divide-y divide-border border-y border-border">
          {filtered.map((m) => (
            <li key={m.user_id} className="space-y-2 py-4 text-sm">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-2">
                  <UserIdentity name={m.display_name} email={m.email} avatarUrl={m.avatar_url} size="sm" />
                  <span className="text-muted-foreground">· {m.role}</span>
                  {m.teams.length > 0 && <span className="text-muted-foreground">· {m.teams.join(", ")}</span>}
                </div>
                <span className="text-muted-foreground tabular-nums">
                  {m.tools.length} {m.tools.length === 1 ? "tool" : "tools"}
                </span>
              </div>
              {m.missing_required.length > 0 && (
                <p className="flex items-center gap-1.5 text-amber-600 dark:text-amber-400">
                  <Icon icon={AlertCircleIcon} className="size-3.5 shrink-0" />
                  <span>Missing required personal connections: {m.missing_required.join(", ")}</span>
                </p>
              )}
              {m.tools.length > 0 && (
                <p className="font-mono text-sm text-muted-foreground">
                  {m.tools
                    .slice(0, 12)
                    .map((tl) => `${tl.integration}_${tl.tool}`)
                    .join(" · ")}
                  {m.tools.length > 12 ? ` · +${m.tools.length - 12} more` : ""}
                </p>
              )}
              {m.tools.length === 0 && (
                <p className="flex items-center gap-1.5 text-muted-foreground">
                  <Icon icon={CheckmarkCircle02Icon} className="size-3.5 shrink-0 opacity-60" /> No integration tools
                  currently reachable.
                </p>
              )}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}
