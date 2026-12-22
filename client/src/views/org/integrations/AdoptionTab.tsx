// Connection Compliance & Adoption analytics:
// - AdoptionTab: per-integration view surfacing required active vs all users,
//   per-team compliance bars, and non-connecting/expired members first.
// - OrgComplianceView: org-wide compliance view across all required personal
//   integrations.

import { useCallback, useEffect, useMemo, useState } from "react";
import { ArrowsClockwise, Check, Link, MagnifyingGlass, WarningCircle } from "@phosphor-icons/react";
import { toast } from "sonner";
import { UserIdentity } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import {
  getIntegrationAdoption,
  getOrgCompliance,
  type AdoptionMemberRow,
  type IntegrationAdoptionResponse,
  type OrgComplianceResponse,
} from "./gateway-api";

type AdoptionFilter = "required" | "needs_action" | "connected" | "optional";

function pct(part: number, total: number): string {
  if (total === 0) return "—";
  return `${Math.round((part / total) * 100)}%`;
}

function relativeLastActive(iso?: string | null): string {
  if (!iso) return "No recent activity";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return iso;
  const diffMin = Math.max(0, Math.round((Date.now() - ts) / 60_000));
  if (diffMin < 60) return `Active ${diffMin}m ago`;
  const diffHr = Math.round(diffMin / 60);
  if (diffHr < 48) return `Active ${diffHr}h ago`;
  const diffDays = Math.round(diffHr / 24);
  return diffDays <= 14 ? `Active ${diffDays}d ago` : `Inactive (${diffDays}d ago)`;
}

function statusMeta(status: string): { label: string; dot: string; tone: string } {
  switch (status) {
    case "connected":
      return { label: "Connected", dot: "bg-emerald-500", tone: "text-emerald-600 dark:text-emerald-400" };
    case "expired":
      return { label: "Token expired", dot: "bg-destructive", tone: "text-destructive" };
    case "error":
      return { label: "Error", dot: "bg-destructive", tone: "text-destructive" };
    default:
      return { label: "Not connected", dot: "bg-amber-500", tone: "text-amber-600 dark:text-amber-400" };
  }
}

function CopyConnectLinkButton({ slug, label }: { slug: string; label?: string }) {
  const [copied, setCopied] = useState(false);
  const copy = async () => {
    const url = `${window.location.origin}/connections?connect=${encodeURIComponent(slug)}`;
    try {
      await navigator.clipboard.writeText(url);
      setCopied(true);
      toast.success("Copied member connect link");
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      toast.error("Could not copy link");
    }
  };
  return (
    <Button type="button" variant="outline" size="sm" className="h-7 px-2.5 text-sm" onClick={() => void copy()}>
      {copied ? <Check className="size-3.5 text-emerald-500" /> : <Link className="size-3.5" />}
      {copied ? "Copied" : label || "Copy connect link"}
    </Button>
  );
}

function MemberAdoptionRow({ m, slug }: { m: AdoptionMemberRow; slug: string }) {
  const st = statusMeta(m.status);
  const teamLabel =
    m.required && m.required_teams?.length
      ? `${m.required_teams.join(", ")} · Required`
      : m.teams.length > 0
        ? `${m.teams.join(", ")} · Optional`
        : "Org";

  return (
    <tr>
      <td className="py-2.5 pr-4">
        <UserIdentity name={m.display_name} email={m.email} avatarUrl={m.avatar_url} size="sm" />
      </td>
      <td className="px-3 py-2.5 text-muted-foreground">{teamLabel}</td>
      <td className="whitespace-nowrap px-3 py-2.5">
        <span className={`inline-flex items-center gap-1.5 ${st.tone}`}>
          <span className={`size-1.5 rounded-full ${st.dot}`} aria-hidden="true" />
          {st.label}
        </span>
      </td>
      <td
        className={`whitespace-nowrap px-3 py-2.5 ${m.is_active ? "font-medium text-foreground" : "text-muted-foreground"}`}
      >
        {relativeLastActive(m.last_active_at)}
      </td>
      <td className="px-3 py-2.5 text-muted-foreground tabular-nums">
        {m.status === "connected" ? (
          `${m.calls_30d.toLocaleString()} calls (30d)`
        ) : m.failed_calls_30d > 0 ? (
          <span className="text-destructive">{m.failed_calls_30d} failed calls (30d)</span>
        ) : m.last_error ? (
          <span className="text-destructive">{m.last_error}</span>
        ) : (
          "Waiting on member"
        )}
      </td>
      <td className="py-2.5 pl-3 text-right">
        {m.status !== "connected" ? (
          <CopyConnectLinkButton
            slug={slug}
            label={m.status === "expired" || m.status === "error" ? "Copy reconnect link" : "Copy connect link"}
          />
        ) : (
          <span className="text-muted-foreground">Healthy</span>
        )}
      </td>
    </tr>
  );
}

export function AdoptionTab({
  slug,
  initialAdoption,
  onOpenAccess,
}: {
  slug: string;
  initialAdoption?: IntegrationAdoptionResponse | null;
  onOpenAccess: () => void;
}) {
  const [data, setData] = useState<IntegrationAdoptionResponse | null>(initialAdoption ?? null);
  const [loading, setLoading] = useState(!initialAdoption);
  const [error, setError] = useState<string | null>(null);
  const [filter, setFilter] = useState<AdoptionFilter>("required");
  const [activeFirst, setActiveFirst] = useState(true);
  const [query, setQuery] = useState("");

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await getIntegrationAdoption(slug, 14);
      setData(res);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, [slug]);

  useEffect(() => {
    if (initialAdoption && initialAdoption.integration === slug) {
      setData(initialAdoption);
      setLoading(false);
      return;
    }
    void load();
  }, [slug, initialAdoption, load]);

  const members = data?.members ?? [];

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    const list = members.filter((m) => {
      if (filter === "required" && !m.required) return false;
      if (filter === "needs_action" && (!m.required || m.status === "connected")) return false;
      if (filter === "connected" && m.status !== "connected") return false;
      if (filter === "optional" && m.required) return false;
      if (!q) return true;
      return `${m.display_name ?? ""} ${m.email} ${m.teams.join(" ")}`.toLowerCase().includes(q);
    });
    if (!activeFirst) {
      return [...list].sort((a, b) => a.email.localeCompare(b.email));
    }
    return list;
  }, [members, filter, activeFirst, query]);

  const needingAction = useMemo(() => filtered.filter((m) => m.required && m.status !== "connected"), [filtered]);
  const otherRows = useMemo(() => filtered.filter((m) => !(m.required && m.status !== "connected")), [filtered]);

  if (loading && !data) return <SkeletonRows rows={5} />;
  if (error) {
    return (
      <div role="alert" className="flex items-center gap-2 text-sm text-destructive">
        <WarningCircle className="size-4 shrink-0" />
        <span>{error}</span>
      </div>
    );
  }
  if (!data?.member_auth_enabled) {
    return (
      <EmptyState
        title="Member adoption applies to Personal integrations"
        hint="Enable Member Auth or configure required onboarding teams to track member connection compliance."
        action={
          <Button size="sm" variant="outline" onClick={onOpenAccess}>
            Open Access &amp; Teams
          </Button>
        }
      />
    );
  }

  const totalNeeding = data.required_all_missing + data.required_all_expired;
  const totalConnected = members.filter((m) => m.status === "connected").length;
  const totalOptional = members.filter((m) => !m.required).length;

  const filters: [AdoptionFilter, string, boolean?][] = [
    ["required", `All required (${data.required_all_total})`],
    ["needs_action", `Needs action (${totalNeeding})`, totalNeeding > 0],
    ["connected", `Connected (${totalConnected})`],
    ["optional", `Optional teams (${totalOptional})`],
  ];

  return (
    <div className="space-y-6">
      {/* KPI strip: Active vs All Required */}
      <dl className="grid grid-cols-2 gap-x-8 gap-y-4 border-b border-border pb-6 sm:grid-cols-5">
        <div>
          <dt className="text-sm text-muted-foreground">Required · Active users</dt>
          <dd className="mt-1 flex items-baseline gap-2 tabular-nums">
            <span className="text-lg font-semibold text-foreground">
              {pct(data.required_active_connected, data.required_active_total)}
            </span>
            <span className="text-sm text-muted-foreground">
              {data.required_active_connected} / {data.required_active_total}
            </span>
          </dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">Active in Guild last {data.active_days}d</dd>
        </div>

        <div>
          <dt className="text-sm text-muted-foreground">Required · All users</dt>
          <dd className="mt-1 flex items-baseline gap-2 tabular-nums">
            <span className="text-lg font-semibold text-foreground">
              {pct(data.required_all_connected, data.required_all_total)}
            </span>
            <span className="text-sm text-muted-foreground">
              {data.required_all_connected} / {data.required_all_total}
            </span>
          </dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">
            Includes {Math.max(0, data.required_all_total - data.required_active_total)} inactive
          </dd>
        </div>

        <div>
          <dt className="text-sm text-muted-foreground">Not connected</dt>
          <dd
            className={`mt-1 text-lg font-semibold tabular-nums ${
              data.required_all_missing > 0 ? "text-amber-600 dark:text-amber-400" : "text-foreground"
            }`}
          >
            {data.required_all_missing}
          </dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">
            {data.required_active_missing} active ·{" "}
            {Math.max(0, data.required_all_missing - data.required_active_missing)} inactive
          </dd>
        </div>

        <div>
          <dt className="text-sm text-muted-foreground">Needs reconnect</dt>
          <dd
            className={`mt-1 text-lg font-semibold tabular-nums ${
              data.required_all_expired > 0 ? "text-destructive" : "text-foreground"
            }`}
          >
            {data.required_all_expired}
          </dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">
            {data.required_active_expired} active expired/errored
          </dd>
        </div>

        <div>
          <dt className="text-sm text-muted-foreground">Optional teams</dt>
          <dd className="mt-1 flex items-baseline gap-2 tabular-nums">
            <span className="text-lg font-semibold text-foreground">
              {pct(data.optional_active_connected, data.optional_active_total)}
            </span>
            <span className="text-sm text-muted-foreground">
              {data.optional_active_connected} / {data.optional_active_total}
            </span>
          </dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">Active optional members</dd>
        </div>
      </dl>

      {/* Per-team active vs all progress bars */}
      {data.teams.length > 0 && (
        <div className="grid gap-8 border-b border-border pb-6 md:grid-cols-2">
          {data.teams.map((t) => {
            const actOkPct = t.active_total > 0 ? (t.active_connected / t.active_total) * 100 : 0;
            const actExpPct = t.active_total > 0 ? (t.active_expired / t.active_total) * 100 : 0;
            const allOkPct = t.all_total > 0 ? (t.all_connected / t.all_total) * 100 : 0;
            const allExpPct = t.all_total > 0 ? (t.all_expired / t.all_total) * 100 : 0;
            return (
              <div key={t.team} className="space-y-2.5 text-sm">
                <div className="flex items-baseline justify-between gap-2">
                  <span className="font-semibold text-foreground">{t.team}</span>
                  <span className={t.required ? "text-amber-600 dark:text-amber-400" : "text-muted-foreground"}>
                    {t.required ? "Required at onboarding" : "Optional"}
                  </span>
                </div>
                <div className="grid grid-cols-[8.5rem_1fr_5.5rem] items-center gap-3">
                  <span className="text-muted-foreground">Active users ({t.active_total})</span>
                  <div className="flex h-1.5 overflow-hidden rounded-full bg-muted">
                    <div className="h-full bg-emerald-500" style={{ width: `${actOkPct}%` }} />
                    <div className="h-full bg-amber-500" style={{ width: `${actExpPct}%` }} />
                  </div>
                  <span className="text-right tabular-nums text-foreground">
                    {t.active_connected}/{t.active_total}
                    {t.active_expired > 0 ? ` · ${t.active_expired} exp` : ""}
                  </span>
                </div>
                <div className="grid grid-cols-[8.5rem_1fr_5.5rem] items-center gap-3">
                  <span className="text-muted-foreground">All members ({t.all_total})</span>
                  <div className="flex h-1.5 overflow-hidden rounded-full bg-muted">
                    <div className="h-full bg-emerald-500" style={{ width: `${allOkPct}%` }} />
                    <div className="h-full bg-amber-500" style={{ width: `${allExpPct}%` }} />
                  </div>
                  <span className="text-right tabular-nums text-muted-foreground">
                    {t.all_connected}/{t.all_total}
                    {t.all_expired > 0 ? ` · ${t.all_expired} exp` : ""}
                  </span>
                </div>
              </div>
            );
          })}
        </div>
      )}

      {/* Filter & sort bar */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-4 text-sm">
          {filters.map(([id, label, warn]) => (
            <button
              key={id}
              type="button"
              onClick={() => setFilter(id)}
              className={`transition-colors ${
                filter === id
                  ? "font-medium text-foreground"
                  : warn
                    ? "text-amber-600 hover:text-amber-500 dark:text-amber-400"
                    : "text-muted-foreground hover:text-foreground"
              }`}
            >
              {label}
            </button>
          ))}
        </div>

        <div className="flex flex-wrap items-center gap-3">
          <label className="flex cursor-pointer items-center gap-2 text-sm text-foreground">
            <button
              type="button"
              role="switch"
              aria-checked={activeFirst}
              onClick={() => setActiveFirst((v) => !v)}
              className={`relative inline-flex h-4 w-7 shrink-0 items-center rounded-full transition-colors ${
                activeFirst ? "bg-foreground" : "bg-muted-foreground/30"
              }`}
            >
              <span
                className={`inline-block size-3 rounded-full bg-background shadow-xs transition-transform ${
                  activeFirst ? "translate-x-3.5" : "translate-x-0.5"
                }`}
              />
            </button>
            <span>Active Guild users first</span>
          </label>
          <div className="relative w-48">
            <MagnifyingGlass className="pointer-events-none absolute left-2.5 top-2 size-3.5 text-muted-foreground" />
            <Input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="Filter people…"
              aria-label="Filter people"
              className="h-8 pl-8 text-sm"
            />
          </div>
          <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
            <ArrowsClockwise className={`size-3.5 ${loading ? "animate-spin" : ""}`} /> Refresh
          </Button>
        </div>
      </div>

      {/* Priority table: Not connected or expired required members */}
      {needingAction.length > 0 && (
        <section className="space-y-2">
          <h3 className="text-sm font-semibold text-amber-600 dark:text-amber-400">
            Not connected or expired · required members ({needingAction.length})
          </h3>
          <div className="overflow-x-auto">
            <table className="w-full border-collapse text-left text-sm">
              <thead>
                <tr className="border-b border-border text-muted-foreground">
                  <th className="py-2 pr-4 font-medium">Member</th>
                  <th className="px-3 py-2 font-medium">Team</th>
                  <th className="px-3 py-2 font-medium">Connection</th>
                  <th className="px-3 py-2 font-medium">Guild activity</th>
                  <th className="px-3 py-2 font-medium">Details</th>
                  <th className="py-2 pl-3 text-right font-medium">Action</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border/60">
                {needingAction.map((m) => (
                  <MemberAdoptionRow key={m.user_id} m={m} slug={slug} />
                ))}
              </tbody>
            </table>
          </div>
        </section>
      )}

      {/* Remaining members */}
      {otherRows.length > 0 && (
        <section className="space-y-2">
          <h3 className="text-sm font-semibold text-muted-foreground">
            {filter === "optional"
              ? `Optional team members (${otherRows.length})`
              : `Connected members (${otherRows.length})`}
          </h3>
          <div className="overflow-x-auto">
            <table className="w-full border-collapse text-left text-sm">
              {needingAction.length === 0 && (
                <thead>
                  <tr className="border-b border-border text-muted-foreground">
                    <th className="py-2 pr-4 font-medium">Member</th>
                    <th className="px-3 py-2 font-medium">Team</th>
                    <th className="px-3 py-2 font-medium">Connection</th>
                    <th className="px-3 py-2 font-medium">Guild activity</th>
                    <th className="px-3 py-2 font-medium">Details</th>
                    <th className="py-2 pl-3 text-right font-medium">Status</th>
                  </tr>
                </thead>
              )}
              <tbody className="divide-y divide-border/60">
                {otherRows.map((m) => (
                  <MemberAdoptionRow key={m.user_id} m={m} slug={slug} />
                ))}
              </tbody>
            </table>
          </div>
        </section>
      )}

      {filtered.length === 0 && (
        <p className="py-8 text-center text-sm text-muted-foreground">
          {data.required_all_total === 0 && filter === "required"
            ? "No teams are marked required for onboarding yet. Set required teams in Access & Teams."
            : "No members match the current filter."}
        </p>
      )}
    </div>
  );
}

/* ---------- Org-wide Required Connection Compliance View ---------- */

export function OrgComplianceView({
  onOpenIntegration,
}: {
  onOpenIntegration: (slug: string, tab: "adoption" | "overview") => void;
}) {
  const [data, setData] = useState<OrgComplianceResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [onlyActive, setOnlyActive] = useState(true);
  const [query, setQuery] = useState("");

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await getOrgCompliance(14);
      setData(res);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const filteredMembers = useMemo(() => {
    const q = query.trim().toLowerCase();
    return (data?.members ?? []).filter((m) => {
      if (onlyActive && !m.is_active) return false;
      if (!q) return true;
      return `${m.display_name ?? ""} ${m.email} ${m.teams.join(" ")} ${m.issues.map((i) => i.integration_label).join(" ")}`
        .toLowerCase()
        .includes(q);
    });
  }, [data, onlyActive, query]);

  if (loading && !data) return <SkeletonRows rows={5} />;
  if (error) {
    return (
      <div role="alert" className="flex items-center gap-2 text-sm text-destructive">
        <WarningCircle className="size-4 shrink-0" />
        <span>{error}</span>
      </div>
    );
  }
  if (!data || data.integrations.length === 0) {
    return (
      <EmptyState
        title="No required personal integrations configured"
        hint="Mark one or more teams as Required under an integration's Access & Teams tab to track member compliance here."
      />
    );
  }

  return (
    <div className="space-y-8">
      <div className="flex flex-wrap items-start justify-between gap-4 border-b border-border pb-5">
        <div>
          <h1 className="text-lg font-semibold tracking-tight text-foreground">Connection compliance</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            Track who has connected required personal integrations across active Guild users and all org members.
          </p>
        </div>
        <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
          <ArrowsClockwise className={`size-3.5 ${loading ? "animate-spin" : ""}`} /> Refresh
        </Button>
      </div>

      <dl className="grid grid-cols-2 gap-x-8 gap-y-4 border-b border-border pb-6 sm:grid-cols-4">
        <div>
          <dt className="text-sm text-muted-foreground">Active users compliance</dt>
          <dd className="mt-1 flex items-baseline gap-2 tabular-nums">
            <span className="text-lg font-semibold text-foreground">
              {pct(data.connected_required_active, data.total_required_active)}
            </span>
            <span className="text-sm text-muted-foreground">
              {data.connected_required_active} / {data.total_required_active}
            </span>
          </dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">Active in Guild last {data.active_days}d</dd>
        </div>
        <div>
          <dt className="text-sm text-muted-foreground">All members compliance</dt>
          <dd className="mt-1 flex items-baseline gap-2 tabular-nums">
            <span className="text-lg font-semibold text-foreground">
              {pct(data.connected_required_all, data.total_required_all)}
            </span>
            <span className="text-sm text-muted-foreground">
              {data.connected_required_all} / {data.total_required_all}
            </span>
          </dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">Across all active org accounts</dd>
        </div>
        <div>
          <dt className="text-sm text-muted-foreground">Active people missing</dt>
          <dd
            className={`mt-1 text-lg font-semibold tabular-nums ${
              data.active_members_needing > 0
                ? "text-amber-600 dark:text-amber-400"
                : "text-emerald-600 dark:text-emerald-400"
            }`}
          >
            {data.active_members_needing}
          </dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">Using Guild without required tools</dd>
        </div>
        <div>
          <dt className="text-sm text-muted-foreground">All people missing</dt>
          <dd className="mt-1 text-lg font-semibold tabular-nums text-foreground">{data.all_members_needing}</dd>
          <dd className="mt-0.5 text-sm text-muted-foreground">Including inactive accounts</dd>
        </div>
      </dl>

      {/* By integration breakdown */}
      <section className="space-y-3">
        <h2 className="text-sm font-semibold text-foreground">By required integration</h2>
        <div className="overflow-x-auto">
          <table className="w-full border-collapse text-left text-sm">
            <thead>
              <tr className="border-b border-border text-muted-foreground">
                <th className="py-2 pr-4 font-medium">Integration</th>
                <th className="px-3 py-2 font-medium">Required teams</th>
                <th className="px-3 py-2 text-right font-medium">Active users</th>
                <th className="px-3 py-2 text-right font-medium">All members</th>
                <th className="py-2 pl-3 text-right font-medium">Action</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-border/60">
              {data.integrations.map((it) => {
                const actGap = it.required_active_missing + it.required_active_expired;
                return (
                  <tr key={it.slug}>
                    <td className="py-2.5 pr-4 font-medium text-foreground">{it.label || it.slug}</td>
                    <td className="px-3 py-2.5 text-muted-foreground">{it.required_teams.join(", ")}</td>
                    <td
                      className={`px-3 py-2.5 text-right tabular-nums ${
                        actGap > 0 ? "text-amber-600 dark:text-amber-400" : "text-emerald-600 dark:text-emerald-400"
                      }`}
                    >
                      {it.required_active_connected}/{it.required_active_total} (
                      {pct(it.required_active_connected, it.required_active_total)})
                    </td>
                    <td className="px-3 py-2.5 text-right tabular-nums text-muted-foreground">
                      {it.required_all_connected}/{it.required_all_total} (
                      {pct(it.required_all_connected, it.required_all_total)})
                    </td>
                    <td className="py-2.5 pl-3 text-right">
                      <button
                        type="button"
                        onClick={() => onOpenIntegration(it.slug, "adoption")}
                        className="text-foreground underline-offset-2 hover:underline"
                      >
                        Inspect →
                      </button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </section>

      {/* Non-compliant members */}
      <section className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h2 className="text-sm font-semibold text-foreground">People not connected ({filteredMembers.length})</h2>
          <div className="flex flex-wrap items-center gap-3">
            <label className="flex cursor-pointer items-center gap-2 text-sm text-foreground">
              <button
                type="button"
                role="switch"
                aria-checked={onlyActive}
                onClick={() => setOnlyActive((v) => !v)}
                className={`relative inline-flex h-4 w-7 shrink-0 items-center rounded-full transition-colors ${
                  onlyActive ? "bg-foreground" : "bg-muted-foreground/30"
                }`}
              >
                <span
                  className={`inline-block size-3 rounded-full bg-background shadow-xs transition-transform ${
                    onlyActive ? "translate-x-3.5" : "translate-x-0.5"
                  }`}
                />
              </button>
              <span>Active Guild users only</span>
            </label>
            <div className="relative w-52">
              <MagnifyingGlass className="pointer-events-none absolute left-2.5 top-2 size-3.5 text-muted-foreground" />
              <Input
                value={query}
                onChange={(e) => setQuery(e.target.value)}
                placeholder="Filter people or tools…"
                className="h-8 pl-8 text-sm"
              />
            </div>
          </div>
        </div>

        {filteredMembers.length === 0 ? (
          <p className="py-6 text-sm text-emerald-600 dark:text-emerald-400">
            {onlyActive
              ? "Every active member has connected all required integrations."
              : "All required integrations are connected."}
          </p>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full border-collapse text-left text-sm">
              <thead>
                <tr className="border-b border-border text-muted-foreground">
                  <th className="py-2 pr-4 font-medium">Member</th>
                  <th className="px-3 py-2 font-medium">Teams</th>
                  <th className="px-3 py-2 font-medium">Guild activity</th>
                  <th className="py-2 pl-3 font-medium">Missing or expired integrations</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border/60">
                {filteredMembers.map((m) => (
                  <tr key={m.user_id}>
                    <td className="py-2.5 pr-4">
                      <UserIdentity name={m.display_name} email={m.email} avatarUrl={m.avatar_url} size="sm" />
                    </td>
                    <td className="px-3 py-2.5 text-muted-foreground">{m.teams.join(", ") || "—"}</td>
                    <td
                      className={`whitespace-nowrap px-3 py-2.5 ${m.is_active ? "font-medium text-foreground" : "text-muted-foreground"}`}
                    >
                      {relativeLastActive(m.last_active_at)}
                    </td>
                    <td className="py-2.5 pl-3">
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                        {m.issues.map((iss) => {
                          const st = statusMeta(iss.status);
                          return (
                            <button
                              key={iss.integration}
                              type="button"
                              onClick={() => onOpenIntegration(iss.integration, "adoption")}
                              className="inline-flex items-center gap-1.5 text-left underline-offset-2 hover:underline"
                            >
                              <span className={`size-1.5 rounded-full ${st.dot}`} aria-hidden="true" />
                              <span className="font-medium text-foreground">
                                {iss.integration_label || iss.integration}
                              </span>
                              <span className={st.tone}>({st.label.toLowerCase()})</span>
                            </button>
                          );
                        })}
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </div>
  );
}
