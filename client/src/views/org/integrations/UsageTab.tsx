// Restored v0.7-style Tool Usage & Reliability analytics tab + reusable
// UsageStats, CallsChart, and Sparkline components. Windowed analytics read
// on open and Refresh, with an inline toggle to inspect raw audit events.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { AlertCircleIcon, RefreshIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Bar, BarChart, XAxis } from "recharts";
import { UserIdentity } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { ChartContainer, ChartTooltip, ChartTooltipContent } from "@guild/ui/components/chart";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import {
  getIntegrationUsage,
  listAudit,
  type AuditEventRow,
  type IntegrationUsageDay,
  type IntegrationUsageResponse,
  type IntegrationUsageTotals,
} from "./gateway-api";

export function compactCount(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 10_000) return `${(n / 1_000).toFixed(1)}k`;
  return n.toLocaleString();
}

export function formatErrorRate(errors: number, calls: number): string {
  if (calls === 0) return "—";
  const pct = (errors / calls) * 100;
  return `${pct.toFixed(pct > 0 && pct < 10 ? 1 : 0)}%`;
}

export function formatLatency(ms: number | null): string {
  if (ms === null || ms === undefined) return "—";
  return ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`;
}

function formatWhen(iso: string | null | undefined): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
}

export function dailySeries(
  byDay: IntegrationUsageDay[],
  days: number,
  today = new Date(),
): { day: string; ok: number; failed: number }[] {
  const map = new Map(byDay.map((d) => [d.day, d]));
  const out: { day: string; ok: number; failed: number }[] = [];
  for (let i = days - 1; i >= 0; i--) {
    const d = new Date(Date.UTC(today.getUTCFullYear(), today.getUTCMonth(), today.getUTCDate() - i));
    const key = d.toISOString().slice(0, 10);
    const row = map.get(key);
    const ok = row ? Math.max(0, row.calls - row.errors) : 0;
    const failed = row?.errors ?? 0;
    out.push({ day: key, ok, failed });
  }
  return out;
}

export function Sparkline({
  byDay,
  days = 14,
  warn = false,
}: {
  byDay?: IntegrationUsageDay[];
  days?: number;
  warn?: boolean;
}) {
  const series = useMemo(() => dailySeries(byDay ?? [], days), [byDay, days]);
  const values = series.map((s) => s.ok + s.failed);
  const mx = Math.max(...values, 1);
  const width = 56;
  const height = 16;
  const step = width / Math.max(values.length - 1, 1);
  const points = values
    .map((v, i) => {
      const x = (i * step).toFixed(1);
      const y = (height - 2 - (v / mx) * (height - 4)).toFixed(1);
      return `${x},${y}`;
    })
    .join(" ");

  return (
    <svg
      width={width}
      height={height}
      viewBox={`0 0 ${width} ${height}`}
      aria-hidden="true"
      className={`shrink-0 ${warn ? "text-amber-500" : "text-muted-foreground/70"}`}
    >
      <polyline
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
        strokeLinejoin="round"
        points={points}
      />
    </svg>
  );
}

export function UsageStats({ totals }: { totals: IntegrationUsageTotals }) {
  const stats: [string, string, string?][] = [
    ["Calls", compactCount(totals.calls)],
    ["Failed", formatErrorRate(totals.errors, totals.calls), totals.errors > 0 ? `${totals.errors} failed` : undefined],
    ["Typical latency", formatLatency(totals.p50_ms), "median (p50)"],
    ["Slowest 5%", formatLatency(totals.p95_ms), "p95 response"],
    ["People", String(totals.people), "active callers"],
  ];
  return (
    <dl className="grid grid-cols-2 gap-x-8 gap-y-4 sm:grid-cols-5">
      {stats.map(([label, value, sub]) => (
        <div key={label} className="min-w-0">
          <dt className="text-sm text-muted-foreground">{label}</dt>
          <dd className="mt-1 text-lg font-semibold tabular-nums text-foreground">{value}</dd>
          {sub && <dd className="mt-0.5 text-sm text-muted-foreground">{sub}</dd>}
        </div>
      ))}
    </dl>
  );
}

export function CallsChart({
  byDay,
  days,
  height = 160,
}: {
  byDay: IntegrationUsageDay[];
  days: number;
  height?: number;
}) {
  const series = useMemo(() => dailySeries(byDay, days), [byDay, days]);
  return (
    <ChartContainer
      config={{
        ok: { label: "Succeeded", color: "var(--foreground)" },
        failed: { label: "Failed", color: "var(--destructive)" },
      }}
      className="aspect-auto w-full"
      style={{ height }}
    >
      <BarChart data={series} margin={{ left: 0, right: 0, top: 4, bottom: 0 }} barCategoryGap={2}>
        <XAxis
          dataKey="day"
          tickLine={false}
          axisLine={false}
          interval="preserveStartEnd"
          minTickGap={48}
          tickFormatter={(d: string) =>
            new Date(`${d}T00:00:00Z`).toLocaleDateString(undefined, {
              month: "short",
              day: "numeric",
              timeZone: "UTC",
            })
          }
        />
        <ChartTooltip cursor={false} content={<ChartTooltipContent />} />
        <Bar dataKey="ok" stackId="calls" fill="var(--color-ok)" fillOpacity={0.72} radius={[0, 0, 2, 2]} />
        <Bar dataKey="failed" stackId="calls" fill="var(--color-failed)" radius={[2, 2, 0, 0]} />
      </BarChart>
    </ChartContainer>
  );
}

function AuditLogTable({
  slug,
  refreshKey,
  onLoadingChange,
}: {
  slug: string;
  refreshKey: number;
  onLoadingChange?: (loading: boolean) => void;
}) {
  const [events, setEvents] = useState<AuditEventRow[] | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const reqIdRef = useRef(0);

  const load = useCallback(async () => {
    const reqId = ++reqIdRef.current;
    setLoading(true);
    onLoadingChange?.(true);
    setError(null);
    try {
      const res = await listAudit(slug, 100);
      if (reqId !== reqIdRef.current) return;
      setEvents(res.events ?? []);
    } catch (e) {
      if (reqId !== reqIdRef.current) return;
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      if (reqId === reqIdRef.current) {
        setLoading(false);
        onLoadingChange?.(false);
      }
    }
  }, [slug, onLoadingChange]);

  useEffect(() => {
    void refreshKey;
    void load();
  }, [load, refreshKey]);

  if (loading && events === null) return <SkeletonRows rows={5} />;
  if (error) {
    return (
      <div role="alert" className="flex items-center gap-2 text-sm text-destructive">
        <Icon icon={AlertCircleIcon} className="size-4 shrink-0" />
        <span>{error}</span>
      </div>
    );
  }
  if (!events || events.length === 0) {
    return <p className="py-6 text-sm text-muted-foreground">No tool calls recorded yet.</p>;
  }

  return (
    <div data-scrollable className="overflow-x-auto">
      <table className="w-full border-collapse text-left text-sm">
        <thead>
          <tr className="border-b border-border text-muted-foreground">
            <th className="py-2 pr-3 font-medium">When</th>
            <th className="px-3 py-2 font-medium">Caller</th>
            <th className="px-3 py-2 font-medium">Tool</th>
            <th className="px-3 py-2 font-medium">Connection</th>
            <th className="px-3 py-2 font-medium">Outcome</th>
            <th className="py-2 pl-3 text-right font-medium">Latency</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-border/60">
          {events.map((ev) => (
            <tr key={ev.id}>
              <td className="whitespace-nowrap py-2.5 pr-3 tabular-nums text-muted-foreground">
                {formatWhen(ev.created_at)}
              </td>
              <td className="px-3 py-2.5 text-foreground">{ev.user_email || "Autonomous"}</td>
              <td className="px-3 py-2.5 font-mono text-foreground">{ev.tool_name}</td>
              <td className="px-3 py-2.5 font-mono text-muted-foreground">{ev.connection_name || "—"}</td>
              <td className="px-3 py-2.5">
                <span className={ev.outcome === "ok" ? "text-emerald-600 dark:text-emerald-400" : "text-destructive"}>
                  {ev.outcome}
                </span>
                {ev.error_text && (
                  <p className="mt-0.5 max-w-md break-words text-sm text-destructive">{ev.error_text}</p>
                )}
              </td>
              <td className="whitespace-nowrap py-2.5 pl-3 text-right tabular-nums text-muted-foreground">
                {ev.latency_ms} ms
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

const PERIODS = [7, 30, 90] as const;

export function UsageTab({
  slug,
  initialUsage,
  view = "analytics",
  onViewChange,
}: {
  slug: string;
  initialUsage?: IntegrationUsageResponse | null;
  view?: "analytics" | "audit";
  onViewChange?: (next: "analytics" | "audit") => void;
}) {
  const [days, setDays] = useState<(typeof PERIODS)[number]>(30);
  const [localView, setLocalView] = useState<"analytics" | "audit">(view);
  const effectiveView = onViewChange ? view : localView;
  const setView = (next: "analytics" | "audit") => {
    if (onViewChange) onViewChange(next);
    else setLocalView(next);
  };
  const [usage, setUsage] = useState<IntegrationUsageResponse | null>(initialUsage ?? null);
  const [loading, setLoading] = useState(!initialUsage);
  const [error, setError] = useState<string | null>(null);
  const [auditRefreshKey, setAuditRefreshKey] = useState(0);
  const [auditLoading, setAuditLoading] = useState(false);
  const reqIdRef = useRef(0);

  const load = useCallback(
    async (targetDays: number) => {
      const reqId = ++reqIdRef.current;
      setLoading(true);
      setError(null);
      try {
        const res = await getIntegrationUsage(slug, targetDays);
        if (reqId !== reqIdRef.current) return;
        setUsage(res);
      } catch (e) {
        if (reqId !== reqIdRef.current) return;
        setError(e instanceof Error ? e.message : String(e));
      } finally {
        if (reqId === reqIdRef.current) {
          setLoading(false);
        }
      }
    },
    [slug],
  );

  useEffect(() => {
    if (days === 30 && initialUsage && initialUsage.integration === slug) {
      reqIdRef.current += 1;
      setUsage(initialUsage);
      setError(null);
      setLoading(false);
      return;
    }
    void load(days);
  }, [slug, days, initialUsage, load]);

  const handleRefresh = () => {
    if (effectiveView === "audit") {
      setAuditRefreshKey((k) => k + 1);
    } else {
      void load(days);
    }
  };
  const activeLoading = effectiveView === "audit" ? auditLoading : loading;

  const maxToolCalls = useMemo(() => Math.max(...(usage?.by_tool ?? []).map((t) => t.calls), 1), [usage]);

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="inline-flex rounded-md border border-border bg-muted/40 p-0.5 text-sm">
          {PERIODS.map((p) => (
            <button
              key={p}
              type="button"
              onClick={() => setDays(p)}
              className={`rounded px-2.5 py-1 transition-colors ${
                days === p
                  ? "bg-background font-medium text-foreground shadow-xs"
                  : "text-muted-foreground hover:text-foreground"
              }`}
            >
              {p} days
            </button>
          ))}
        </div>

        <div className="flex items-center gap-3 text-sm">
          <button
            type="button"
            onClick={() => setView("analytics")}
            className={
              effectiveView === "analytics"
                ? "font-medium text-foreground"
                : "text-muted-foreground hover:text-foreground"
            }
          >
            Analytics
          </button>
          <span className="text-muted-foreground/50" aria-hidden="true">
            ·
          </span>
          <button
            type="button"
            onClick={() => setView("audit")}
            className={
              effectiveView === "audit" ? "font-medium text-foreground" : "text-muted-foreground hover:text-foreground"
            }
          >
            Raw audit log{usage ? ` (${compactCount(usage.totals.calls)})` : ""}
          </button>
          <Button variant="outline" size="sm" onClick={handleRefresh} disabled={activeLoading}>
            <Icon icon={RefreshIcon} className={`size-3.5 ${activeLoading ? "animate-spin" : ""}`} /> Refresh
          </Button>
        </div>
      </div>

      {effectiveView === "audit" ? (
        <AuditLogTable slug={slug} refreshKey={auditRefreshKey} onLoadingChange={setAuditLoading} />
      ) : error ? (
        <div role="alert" className="flex items-center gap-2 text-sm text-destructive">
          <Icon icon={AlertCircleIcon} className="size-4 shrink-0" />
          <span>{error}</span>
        </div>
      ) : loading && !usage ? (
        <SkeletonRows rows={5} />
      ) : !usage || usage.totals.calls === 0 ? (
        <p className="py-8 text-sm text-muted-foreground">
          No tool calls in the last {days} days. Usage appears here once a member or agent calls a tool.
        </p>
      ) : (
        <div className="space-y-8">
          <UsageStats totals={usage.totals} />

          <div className="space-y-2">
            <div className="flex flex-wrap items-center justify-between gap-2 text-sm text-muted-foreground">
              <span>Daily tool calls (last {usage.days} days)</span>
              <span className="flex items-center gap-4">
                <span className="inline-flex items-center gap-1.5">
                  <span className="inline-block size-2 rounded-xs bg-foreground/75" aria-hidden="true" />
                  Succeeded
                </span>
                <span className="inline-flex items-center gap-1.5">
                  <span className="inline-block size-2 rounded-xs bg-destructive" aria-hidden="true" />
                  Failed
                </span>
              </span>
            </div>
            <CallsChart byDay={usage.by_day} days={usage.days} height={176} />
          </div>

          <div className="grid gap-10 xl:grid-cols-2">
            <section className="space-y-2">
              <div className="flex items-center justify-between">
                <h3 className="text-sm font-semibold text-foreground">By tool</h3>
                <span className="text-sm text-muted-foreground">{usage.by_tool.length} active</span>
              </div>
              <table className="w-full border-collapse text-sm">
                <thead>
                  <tr className="border-b border-border text-left text-muted-foreground">
                    <th className="py-2 pr-4 font-medium">Tool</th>
                    <th className="px-2 py-2 text-right font-medium">Calls</th>
                    <th className="px-2 py-2 text-right font-medium">Failed</th>
                    <th className="py-2 pl-2 text-right font-medium">p95</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/60">
                  {usage.by_tool.map((t) => (
                    <tr key={t.tool}>
                      <td className="py-2.5 pr-4">
                        <div className="font-mono text-foreground [overflow-wrap:anywhere]">{t.tool}</div>
                        <div className="mt-1.5 h-0.5 w-full overflow-hidden rounded-full bg-muted">
                          <div
                            className="h-full bg-muted-foreground/70"
                            style={{ width: `${Math.max(4, Math.round((t.calls / maxToolCalls) * 100))}%` }}
                          />
                        </div>
                      </td>
                      <td className="px-2 py-2.5 text-right tabular-nums text-foreground">{compactCount(t.calls)}</td>
                      <td
                        className={`px-2 py-2.5 text-right tabular-nums ${t.errors > 0 ? "text-destructive" : "text-muted-foreground"}`}
                      >
                        {t.errors === 0 ? "—" : t.errors}
                      </td>
                      <td className="py-2.5 pl-2 text-right tabular-nums text-muted-foreground">
                        {formatLatency(t.p95_ms)}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </section>

            <section className="space-y-2">
              <div className="flex items-center justify-between">
                <h3 className="text-sm font-semibold text-foreground">By person</h3>
                <span className="text-sm text-muted-foreground">{usage.by_person.length} callers</span>
              </div>
              <table className="w-full border-collapse text-sm">
                <thead>
                  <tr className="border-b border-border text-left text-muted-foreground">
                    <th className="py-2 pr-4 font-medium">Person</th>
                    <th className="px-2 py-2 text-right font-medium">Calls</th>
                    <th className="px-2 py-2 text-right font-medium">Failed</th>
                    <th className="py-2 pl-2 text-right font-medium">Last call</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/60">
                  {usage.by_person.map((p) => {
                    const expired = p.connection_status === "expired" || p.connection_status === "error";
                    return (
                      <tr key={p.user_id || p.email}>
                        <td className="py-2.5 pr-4">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <UserIdentity
                              name={p.display_name}
                              email={p.email}
                              avatarUrl={p.avatar_url}
                              size="xs"
                              inline
                            />
                            {expired && (
                              <span className="text-sm text-amber-600 dark:text-amber-400">
                                · {p.connection_status === "expired" ? "token expired" : "connection error"}
                              </span>
                            )}
                          </div>
                        </td>
                        <td className="px-2 py-2.5 text-right tabular-nums text-foreground">{compactCount(p.calls)}</td>
                        <td
                          className={`px-2 py-2.5 text-right tabular-nums ${p.errors > 0 ? "text-destructive" : "text-muted-foreground"}`}
                        >
                          {p.errors === 0 ? "—" : p.errors}
                        </td>
                        <td className="whitespace-nowrap py-2.5 pl-2 text-right tabular-nums text-muted-foreground">
                          {formatWhen(p.last_call_at)}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </section>
          </div>

          {usage.recent_failures.length > 0 && (
            <section className="space-y-2">
              <div className="flex items-center justify-between">
                <h3 className="text-sm font-semibold text-foreground">Recent failures</h3>
                <button
                  type="button"
                  onClick={() => setView("audit")}
                  className="text-sm text-muted-foreground hover:text-foreground"
                >
                  View all in audit log →
                </button>
              </div>
              <ul className="divide-y divide-border border-y border-border">
                {usage.recent_failures.map((f) => (
                  <li key={f.id} className="grid gap-1 py-3 text-sm sm:grid-cols-[12rem_12rem_minmax(0,1fr)] sm:gap-4">
                    <div className="text-muted-foreground">
                      <div className="tabular-nums">{formatWhen(f.at)}</div>
                      <div>{f.display_name || f.user_email || "Autonomous"}</div>
                    </div>
                    <div className="font-mono text-foreground [overflow-wrap:anywhere]">{f.tool}</div>
                    <div className="break-words text-destructive">{f.error}</div>
                  </li>
                ))}
              </ul>
            </section>
          )}
        </div>
      )}
    </div>
  );
}
