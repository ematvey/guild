import { useCallback, useEffect, useMemo, useState } from "react";
import { AlertCircle, ExternalLink, KeyRound, Plug, RefreshCw, Unplug } from "lucide-react";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import type { MemberConnection } from "@guild/wire/rest";
import { PageHeader } from "../../components/page-header";
import {
  disconnectConnection,
  getMemberConnections,
  saveConnectionToken,
  startConnectionOAuth,
} from "./connections-api";
import { applyMemberConnections, useMemberConnections } from "./connections-store";

function IntegrationIcon({ conn }: { conn: MemberConnection }) {
  const [imgErr, setImgErr] = useState(false);
  if (conn.icon_url && !imgErr) {
    return (
      <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center overflow-hidden rounded-md border border-border bg-background">
        <img src={conn.icon_url} alt="" className="size-5 object-contain" onError={() => setImgErr(true)} />
      </span>
    );
  }
  const initial = (conn.label || conn.integration || "?").slice(0, 1).toUpperCase();
  return (
    <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-background text-xs font-semibold text-muted-foreground">
      {initial}
    </span>
  );
}

function StatusIndicator({ conn }: { conn: MemberConnection }) {
  const cfg =
    conn.status === "connected"
      ? { dot: "bg-emerald-500", text: "Connected", tone: "text-emerald-700 dark:text-emerald-400" }
      : conn.status === "org_managed"
        ? { dot: "bg-emerald-500/70", text: "Org-managed", tone: "text-muted-foreground" }
        : conn.status === "expired"
          ? { dot: "bg-destructive", text: "Expired", tone: "text-destructive" }
          : conn.status === "error"
            ? { dot: "bg-destructive", text: "Error", tone: "text-destructive" }
            : conn.required
              ? { dot: "bg-amber-500", text: "Required", tone: "text-amber-700 dark:text-amber-400" }
              : { dot: "bg-muted-foreground/40", text: "Not connected", tone: "text-muted-foreground" };

  return (
    <span className={`inline-flex shrink-0 items-center gap-1.5 text-xs ${cfg.tone}`}>
      <span className={`size-1.5 rounded-full ${cfg.dot}`} aria-hidden="true" />
      <span>{cfg.text}</span>
    </span>
  );
}

function isPersonalCapable(conn: MemberConnection): boolean {
  return (
    conn.mode === "per_user_oauth" ||
    (conn.mode as string) === "both" ||
    (conn.auth_method !== undefined && conn.auth_method !== "shared")
  );
}

function ConnectionRow({ conn, onChanged }: { conn: MemberConnection; onChanged: () => Promise<void> }) {
  const [busy, setBusy] = useState(false);
  const [showManual, setShowManual] = useState(false);
  const [token, setToken] = useState("");
  const [accountLabel, setAccountLabel] = useState("");

  const startOAuth = async () => {
    setBusy(true);
    try {
      const { authorize_url } = await startConnectionOAuth(conn.integration, "/connections");
      window.location.assign(authorize_url);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
      setBusy(false);
    }
  };

  const saveToken = async () => {
    if (!token.trim()) {
      toast.error("Paste an access token first");
      return;
    }
    setBusy(true);
    try {
      await saveConnectionToken(conn.integration, token.trim(), accountLabel.trim() || undefined);
      setToken("");
      setAccountLabel("");
      setShowManual(false);
      toast.success(`Connected ${conn.label}`);
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const disconnect = async () => {
    setBusy(true);
    try {
      await disconnectConnection(conn.integration);
      toast.success(`Disconnected ${conn.label}`);
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const metaParts = [
    `${conn.tool_count} ${conn.tool_count === 1 ? "tool" : "tools"}`,
    conn.ceiling,
    conn.account_label ? conn.account_label : null,
    conn.required && conn.required_teams?.length ? `for ${conn.required_teams.join(", ")}` : null,
  ].filter(Boolean);

  const personalCapable = isPersonalCapable(conn);
  const isPersonalTokenOnly = conn.auth_method === "personal_token";

  return (
    <li className="py-3">
      <div className="flex items-start gap-3">
        <IntegrationIcon conn={conn} />
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <span className="truncate text-sm font-medium text-foreground">{conn.label}</span>
              <StatusIndicator conn={conn} />
            </div>
            {personalCapable && (
              <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                {isPersonalTokenOnly ? (
                  <Button
                    size="sm"
                    variant={conn.status === "connected" ? "outline" : "default"}
                    className="h-7 px-2.5 text-xs"
                    disabled={busy}
                    onClick={() => setShowManual((v) => !v)}
                  >
                    <KeyRound className="size-3" />
                    {conn.status === "connected" ? "Update token" : "Add token"}
                  </Button>
                ) : (
                  <>
                    {conn.oauth_configured && (
                      <Button
                        size="sm"
                        variant={conn.status === "connected" ? "outline" : "default"}
                        className="h-7 px-2.5 text-xs"
                        disabled={busy}
                        onClick={() => void startOAuth()}
                      >
                        <ExternalLink className="size-3" />
                        {conn.status === "connected" ? "Reconnect" : "Connect"}
                      </Button>
                    )}
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-7 px-2 text-xs text-muted-foreground"
                      disabled={busy}
                      onClick={() => setShowManual((v) => !v)}
                    >
                      <KeyRound className="size-3" /> Token
                    </Button>
                  </>
                )}
                {conn.status === "connected" && (
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-7 px-2 text-xs text-destructive hover:text-destructive"
                    disabled={busy}
                    onClick={() => void disconnect()}
                  >
                    <Unplug className="size-3" /> Disconnect
                  </Button>
                )}
              </div>
            )}
          </div>
          {conn.description && <p className="text-xs text-muted-foreground">{conn.description}</p>}
          <p className="text-xs text-muted-foreground/80">{metaParts.join(" · ")}</p>
          {conn.last_error && (
            <p role="alert" className="flex items-center gap-1.5 text-xs text-destructive">
              <AlertCircle className="size-3.5 shrink-0" /> {conn.last_error}
            </p>
          )}
        </div>
      </div>

      {showManual && (
        <div className="mt-3 ml-11 grid gap-2 sm:grid-cols-3">
          <Input
            type="password"
            value={token}
            onChange={(e) => setToken(e.target.value)}
            placeholder="Personal access token"
          />
          <Input
            value={accountLabel}
            onChange={(e) => setAccountLabel(e.target.value)}
            placeholder="Account label (optional)"
          />
          <Button size="sm" disabled={busy} onClick={() => void saveToken()}>
            Save token
          </Button>
        </div>
      )}
    </li>
  );
}

export function ConnectionsPage() {
  const { requiredMissingCount, connections, loaded } = useMemberConnections();
  const [refreshing, setRefreshing] = useState(false);
  const [query, setQuery] = useState("");

  const refresh = useCallback(async () => {
    setRefreshing(true);
    try {
      const sum = await getMemberConnections();
      applyMemberConnections(sum.required_missing_count, sum.connections ?? []);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setRefreshing(false);
    }
  }, []);

  useEffect(() => {
    void refresh();
    const params = new URLSearchParams(window.location.search);
    const connected = params.get("connected");
    const oauthErr = params.get("oauth_error");
    if (connected) {
      toast.success(`Connected ${connected}`);
      window.history.replaceState(null, "", window.location.pathname);
    } else if (oauthErr) {
      toast.error(`Connection failed: ${oauthErr}`);
      window.history.replaceState(null, "", window.location.pathname);
    }
  }, [refresh]);

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return connections;
    return connections.filter((c) => `${c.label} ${c.integration} ${c.description ?? ""}`.toLowerCase().includes(q));
  }, [connections, query]);

  const groups = useMemo(
    () =>
      [
        {
          label: "Required for your teams",
          items: filtered.filter((c) => isPersonalCapable(c) && c.required),
        },
        {
          label: "Personal integrations",
          items: filtered.filter((c) => isPersonalCapable(c) && !c.required),
        },
        {
          label: "Shared by your organization",
          items: filtered.filter((c) => !isPersonalCapable(c)),
        },
      ].filter((g) => g.items.length > 0),
    [filtered],
  );

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <PageHeader
        variant="work"
        title="Connections"
        actions={
          <Button
            variant="ghost"
            size="icon"
            aria-label="Refresh connections"
            title="Refresh connections"
            onClick={() => void refresh()}
            disabled={refreshing}
          >
            <RefreshCw className={refreshing ? "animate-spin" : undefined} />
          </Button>
        }
      />

      <div className="work-page-content space-y-2 pb-2">
        <p className="text-sm text-muted-foreground">
          Connect your personal accounts for tools assigned to your teams. Tokens stay encrypted in Guild Gateway.
        </p>
        {connections.length > 3 && (
          <Input
            className="w-full sm:w-[280px]"
            type="search"
            aria-label="Search connections"
            placeholder="Search connections"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
          />
        )}
      </div>

      <div className="min-h-0 flex-1 overflow-auto">
        <div className="work-page-content space-y-6 pb-8 pt-2">
          {requiredMissingCount > 0 && (
            <div className="flex items-center gap-2 rounded-md border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-xs text-amber-800 dark:text-amber-300">
              <AlertCircle className="size-4 shrink-0" />
              <span>
                <strong>{requiredMissingCount}</strong> required team{" "}
                {requiredMissingCount === 1 ? "integration needs" : "integrations need"} your personal account.
              </span>
            </div>
          )}

          {!loaded && connections.length === 0 ? (
            <SkeletonRows rows={4} />
          ) : connections.length === 0 ? (
            <EmptyState
              icon={Plug}
              title="No integrations assigned yet"
              hint="Your workspace administrator configures integrations and team requirements in the Control Center."
            />
          ) : groups.length === 0 ? (
            <EmptyState icon={Plug} title="No matching connections" />
          ) : (
            groups.map(({ label, items }) => (
              <section key={label} className="space-y-2">
                <h2 className="text-sm font-semibold text-foreground">{label}</h2>
                <ul className="divide-y divide-border border-y border-border">
                  {items.map((conn) => (
                    <ConnectionRow key={conn.integration} conn={conn} onChanged={refresh} />
                  ))}
                </ul>
              </section>
            ))
          )}
        </div>
      </div>
    </div>
  );
}
