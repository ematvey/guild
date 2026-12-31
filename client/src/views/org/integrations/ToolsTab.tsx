// Surface-level Tools & per-tool policy tab:
// searchable tool catalog with inline 30d call volume, read/write/admin
// classification, always-ask confirmation gates, App-safety indicator, and
// per-tool enable switches.

import { useEffect, useMemo, useState } from "react";
import { RefreshIcon, Search01Icon, Wrench01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import {
  toMemberAuthInput,
  upsertIntegration,
  type IntegrationRow,
  type IntegrationUsageResponse,
  type ToolClass,
  type ToolCuration,
} from "./gateway-api";

type ToolFilter = "all" | "read" | "write" | "admin" | "always_ask" | "disabled";

function compactCalls(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 10_000) return `${(n / 1_000).toFixed(1)}k`;
  return n.toLocaleString();
}

function formatSyncedAgo(iso?: string | null): string {
  if (!iso) return "Not synced yet";
  const ms = Date.now() - Date.parse(iso);
  if (!Number.isFinite(ms) || ms < 0) return "Synced just now";
  const mins = Math.floor(ms / 60_000);
  if (mins < 1) return "Synced just now";
  if (mins < 60) return `Synced ${mins}m ago`;
  const hrs = Math.floor(mins / 60);
  if (hrs < 24) return `Synced ${hrs}h ago`;
  const days = Math.floor(hrs / 24);
  return `Synced ${days}d ago`;
}

export function ToolsTab({
  row,
  usage,
  onChanged,
  onRefresh,
  refreshing,
}: {
  row: IntegrationRow;
  usage: IntegrationUsageResponse | null;
  onChanged: () => Promise<void>;
  onRefresh: () => Promise<void>;
  refreshing: boolean;
}) {
  const [curation, setCuration] = useState<Record<string, ToolCuration>>(row.tool_curation ?? {});
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [filter, setFilter] = useState<ToolFilter>("all");
  const [query, setQuery] = useState("");

  useEffect(() => {
    setCuration(row.tool_curation ?? {});
    setDirty(false);
    setFilter("all");
    setQuery("");
  }, [row.name]);

  useEffect(() => {
    if (!dirty) {
      setCuration(row.tool_curation ?? {});
    }
  }, [row.tool_curation, dirty]);

  const callsByTool = useMemo(() => {
    const m = new Map<string, number>();
    for (const t of usage?.by_tool ?? []) {
      m.set(t.tool, t.calls);
    }
    return m;
  }, [usage]);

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
      toast.success("Tool policy saved");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  const discovered = row.discovered_tools ?? [];

  const counts = useMemo(() => {
    let read = 0;
    let write = 0;
    let admin = 0;
    let alwaysAsk = 0;
    let disabled = 0;
    for (const tl of discovered) {
      const cur = curation[tl.name] ?? {};
      const enabled = cur.enabled ?? true;
      const effClass = cur.class ?? tl.class;
      if (effClass === "read") read++;
      else if (effClass === "write") write++;
      else admin++;
      if (cur.always_ask) alwaysAsk++;
      if (!enabled) disabled++;
    }
    return { all: discovered.length, read, write, admin, always_ask: alwaysAsk, disabled };
  }, [discovered, curation]);

  const filteredTools = useMemo(() => {
    const q = query.trim().toLowerCase();
    return discovered.filter((tl) => {
      const cur = curation[tl.name] ?? {};
      const enabled = cur.enabled ?? true;
      const effClass = cur.class ?? tl.class;
      const alwaysAsk = Boolean(cur.always_ask);
      if (filter === "read" && effClass !== "read") return false;
      if (filter === "write" && effClass !== "write") return false;
      if (filter === "admin" && effClass !== "admin") return false;
      if (filter === "always_ask" && !alwaysAsk) return false;
      if (filter === "disabled" && enabled) return false;
      if (!q) return true;
      return `${tl.name} ${tl.description ?? ""}`.toLowerCase().includes(q);
    });
  }, [discovered, curation, filter, query]);

  if (discovered.length === 0) {
    return (
      <EmptyState
        icon={Wrench01Icon}
        title="No tools synced yet"
        hint={
          row.enabled
            ? "Tools sync automatically from the upstream MCP server once connected."
            : "Enable this integration to sync its tool catalog automatically."
        }
        action={
          row.enabled ? (
            <Button size="sm" variant="outline" onClick={() => void onRefresh()} disabled={refreshing}>
              <Icon icon={RefreshIcon} className={`size-3.5 ${refreshing ? "animate-spin" : ""}`} /> Refresh now
            </Button>
          ) : undefined
        }
      />
    );
  }

  const filters: [ToolFilter, string][] = [
    ["all", `All (${counts.all})`],
    ["read", `Read (${counts.read})`],
    ["write", `Write (${counts.write})`],
    ["admin", `Admin (${counts.admin})`],
    ["always_ask", `Always ask (${counts.always_ask})`],
    ["disabled", `Disabled (${counts.disabled})`],
  ];

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-2.5">
            <h2 className="text-sm font-semibold text-foreground">Tool catalog &amp; per-tool policy</h2>
            <span className="text-sm text-muted-foreground">· {formatSyncedAgo(row.last_probed_at)}</span>
            {row.enabled && (
              <button
                type="button"
                onClick={() => void onRefresh()}
                disabled={refreshing}
                title="Refresh tool catalog now"
                aria-label="Refresh tool catalog now"
                className="inline-flex items-center gap-1 text-sm text-muted-foreground transition-colors hover:text-foreground disabled:opacity-50"
              >
                <Icon icon={RefreshIcon} className={`size-3.5 ${refreshing ? "animate-spin" : ""}`} />
                <span>Refresh</span>
              </button>
            )}
          </div>
          <p className="max-w-2xl text-sm text-muted-foreground">
            Control which tools are exposed, classify read vs. write vs. admin, and require confirmation before risky
            actions. Enabled read tools without confirmation are automatically safe for Guild Apps.
          </p>
        </div>
        <Button size="sm" onClick={() => void save()} disabled={saving || !dirty}>
          {saving ? "Saving…" : "Save tool policy"}
        </Button>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border pb-3">
        <div className="flex flex-wrap items-center gap-4 text-sm">
          {filters.map(([id, label]) => (
            <button
              key={id}
              type="button"
              onClick={() => setFilter(id)}
              className={`transition-colors ${
                filter === id ? "font-medium text-foreground" : "text-muted-foreground hover:text-foreground"
              }`}
            >
              {label}
            </button>
          ))}
        </div>
        <div className="relative w-56">
          <Icon
            icon={Search01Icon}
            className="pointer-events-none absolute left-2.5 top-2 size-3.5 text-muted-foreground"
          />
          <Input
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="Filter tools…"
            aria-label="Filter tools"
            className="h-8 pl-8 text-sm"
          />
        </div>
      </div>

      {filteredTools.length === 0 ? (
        <p className="py-8 text-center text-sm text-muted-foreground">No tools match the current filter.</p>
      ) : (
        <div data-scrollable className="overflow-x-auto">
          <table className="w-full border-collapse text-left text-sm">
            <thead>
              <tr className="border-b border-border text-muted-foreground">
                <th className="py-2 pr-4 font-medium">Tool</th>
                <th className="px-3 py-2 text-right font-medium">30d calls</th>
                <th className="px-3 py-2 font-medium">Class</th>
                <th className="px-3 py-2 text-center font-medium">Always ask</th>
                <th className="px-3 py-2 font-medium">Policy</th>
                <th className="py-2 pl-3 text-right font-medium">Enabled</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-border/60">
              {filteredTools.map((tl) => {
                const cur = curation[tl.name] ?? {};
                const enabled = cur.enabled ?? true;
                const effClass = cur.class ?? tl.class;
                const alwaysAsk = Boolean(cur.always_ask);
                const calls = callsByTool.get(tl.name) ?? 0;

                const policy = !enabled
                  ? { label: "Disabled", tone: "text-muted-foreground" }
                  : alwaysAsk
                    ? { label: "Ask first", tone: "text-amber-600 dark:text-amber-400" }
                    : effClass === "read"
                      ? { label: "App-safe", tone: "text-emerald-600 dark:text-emerald-400" }
                      : { label: "Interactive", tone: "text-muted-foreground" };

                const classTone =
                  effClass === "admin"
                    ? "text-destructive"
                    : effClass === "write"
                      ? "text-amber-600 dark:text-amber-400"
                      : "text-foreground";

                return (
                  <tr key={tl.name} className={!enabled ? "opacity-55" : undefined}>
                    <td className="py-3 pr-4">
                      <div className="font-mono font-medium text-foreground [overflow-wrap:anywhere]">{tl.name}</div>
                      {tl.description && (
                        <p className="mt-0.5 max-w-xl text-sm text-muted-foreground [overflow-wrap:anywhere]">
                          {stripMarkdown(tl.description)}
                        </p>
                      )}
                    </td>
                    <td className="whitespace-nowrap px-3 py-3 text-right tabular-nums text-muted-foreground">
                      {usage ? compactCalls(calls) : "—"}
                    </td>
                    <td className="px-3 py-3">
                      <Select value={effClass} onValueChange={(v) => patchTool(tl.name, { class: v as ToolClass })}>
                        <SelectTrigger className={`h-7 w-24 text-sm ${classTone}`}>
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="read">read</SelectItem>
                          <SelectItem value="write">write</SelectItem>
                          <SelectItem value="admin">admin</SelectItem>
                        </SelectContent>
                      </Select>
                    </td>
                    <td className="px-3 py-3 text-center">
                      <input
                        type="checkbox"
                        aria-label={`Always ask before calling ${tl.name}`}
                        checked={alwaysAsk}
                        onChange={(e) => patchTool(tl.name, { always_ask: e.target.checked })}
                        className="size-4 accent-foreground"
                      />
                    </td>
                    <td className={`whitespace-nowrap px-3 py-3 ${policy.tone}`}>{policy.label}</td>
                    <td className="py-3 pl-3 text-right">
                      <button
                        type="button"
                        role="switch"
                        aria-checked={enabled}
                        aria-label={`Enable ${tl.name}`}
                        onClick={() => patchTool(tl.name, { enabled: !enabled })}
                        className={`relative inline-flex h-4 w-7 shrink-0 items-center rounded-full transition-colors ${
                          enabled ? "bg-foreground" : "bg-muted-foreground/30"
                        }`}
                      >
                        <span
                          className={`inline-block size-3 rounded-full bg-background shadow-xs transition-transform ${
                            enabled ? "translate-x-3.5" : "translate-x-0.5"
                          }`}
                        />
                      </button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
