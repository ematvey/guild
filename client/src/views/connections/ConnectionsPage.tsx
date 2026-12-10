import { useCallback, useEffect, useState } from "react";
import { AlertCircle, CheckCircle2, ExternalLink, KeyRound, Plug, RefreshCw, Unplug } from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@guild/ui/components/badge";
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

function StatusBadge({ conn }: { conn: MemberConnection }) {
  switch (conn.status) {
    case "connected":
      return (
        <span className="inline-flex items-center gap-1 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 text-xs font-medium text-emerald-700 dark:text-emerald-400">
          <CheckCircle2 className="size-3" /> Connected
        </span>
      );
    case "org_managed":
      return <Badge variant="secondary">Org-managed</Badge>;
    case "expired":
      return <Badge variant="destructive">Expired · Reconnect</Badge>;
    case "error":
      return <Badge variant="destructive">Error</Badge>;
    default:
      return (
        <Badge variant={conn.required ? "destructive" : "outline"}>
          {conn.required ? "Required · Not connected" : "Not connected"}
        </Badge>
      );
  }
}

function ConnectionCard({ conn, onChanged }: { conn: MemberConnection; onChanged: () => Promise<void> }) {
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

  return (
    <div className="space-y-3 rounded-lg border border-border bg-card p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium text-sm text-foreground">{conn.label}</span>
            <StatusBadge conn={conn} />
            {conn.required && conn.required_teams && conn.required_teams.length > 0 && (
              <span className="text-xs text-muted-foreground">Required for {conn.required_teams.join(", ")}</span>
            )}
          </div>
          {conn.description && <p className="text-xs text-muted-foreground">{conn.description}</p>}
          <div className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
            <span>{conn.tool_count} tools</span>
            <span>Access: {conn.ceiling}</span>
            {conn.account_label && <span>Account: {conn.account_label}</span>}
          </div>
          {conn.last_error && (
            <p role="alert" className="flex items-center gap-1.5 text-xs text-destructive">
              <AlertCircle className="size-3.5 shrink-0" /> {conn.last_error}
            </p>
          )}
        </div>

        {conn.mode === "per_user_oauth" && (
          <div className="flex shrink-0 flex-wrap items-center gap-2">
            {conn.oauth_configured && (
              <Button
                size="sm"
                variant={conn.status === "connected" ? "outline" : "default"}
                disabled={busy}
                onClick={() => void startOAuth()}
              >
                <ExternalLink className="size-3.5" />
                {conn.status === "connected" ? "Reconnect" : "Connect"}
              </Button>
            )}
            <Button size="sm" variant="ghost" disabled={busy} onClick={() => setShowManual((v) => !v)}>
              <KeyRound className="size-3.5" /> Token
            </Button>
            {conn.status === "connected" && (
              <Button
                size="sm"
                variant="ghost"
                className="text-destructive"
                disabled={busy}
                onClick={() => void disconnect()}
              >
                <Unplug className="size-3.5" /> Disconnect
              </Button>
            )}
          </div>
        )}
      </div>

      {showManual && (
        <div className="grid gap-2 border-t border-border pt-3 sm:grid-cols-3">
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
            Save personal token
          </Button>
        </div>
      )}
    </div>
  );
}

export function ConnectionsPage() {
  const { requiredMissingCount, connections, loaded } = useMemberConnections();
  const [refreshing, setRefreshing] = useState(false);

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

  const required = connections.filter((c) => c.mode === "per_user_oauth" && c.required);
  const optional = connections.filter((c) => c.mode === "per_user_oauth" && !c.required);
  const shared = connections.filter((c) => c.mode === "shared");

  return (
    <div className="min-h-0 flex-1 overflow-y-auto">
      <div className="work-page-content space-y-6 py-6">
        <PageHeader
          variant="work"
          title="Connections"
          description="Connect your personal accounts for the integrations assigned to your Keycloak teams. Your tokens stay encrypted in Guild Gateway and are used only on your behalf."
          actions={
            <Button variant="outline" size="sm" onClick={() => void refresh()} disabled={refreshing}>
              <RefreshCw className={`size-3.5 ${refreshing ? "animate-spin" : ""}`} /> Refresh
            </Button>
          }
        />

        {requiredMissingCount > 0 && (
          <div className="flex items-center justify-between gap-3 rounded-lg border border-amber-500/40 bg-amber-500/10 px-4 py-3 text-sm text-amber-900 dark:text-amber-200">
            <div className="flex items-center gap-2">
              <AlertCircle className="size-4 shrink-0" />
              <span>
                You have <strong>{requiredMissingCount}</strong> required team{" "}
                {requiredMissingCount === 1 ? "integration" : "integrations"} waiting to be connected.
              </span>
            </div>
          </div>
        )}

        {!loaded && connections.length === 0 ? (
          <SkeletonRows rows={4} />
        ) : connections.length === 0 ? (
          <EmptyState
            icon={Plug}
            title="No integrations assigned yet"
            hint="Your organization admin configures available integrations and team requirements in the Control Center."
          />
        ) : (
          <div className="space-y-6">
            {required.length > 0 && (
              <section className="space-y-3">
                <h2 className="text-sm font-medium text-foreground">Required for your teams</h2>
                <div className="space-y-2.5">
                  {required.map((c) => (
                    <ConnectionCard key={c.integration} conn={c} onChanged={refresh} />
                  ))}
                </div>
              </section>
            )}

            {optional.length > 0 && (
              <section className="space-y-3">
                <h2 className="text-sm font-medium text-foreground">Optional personal integrations</h2>
                <div className="space-y-2.5">
                  {optional.map((c) => (
                    <ConnectionCard key={c.integration} conn={c} onChanged={refresh} />
                  ))}
                </div>
              </section>
            )}

            {shared.length > 0 && (
              <section className="space-y-3">
                <h2 className="text-sm font-medium text-foreground">Organization-managed integrations</h2>
                <div className="space-y-2.5">
                  {shared.map((c) => (
                    <ConnectionCard key={c.integration} conn={c} onChanged={refresh} />
                  ))}
                </div>
              </section>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
