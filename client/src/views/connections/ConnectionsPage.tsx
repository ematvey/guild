import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Add01Icon,
  AlertCircleIcon,
  Delete02Icon,
  Key01Icon,
  LinkSquare02Icon,
  Loading02Icon,
  Plug01Icon,
  PlugSocketIcon,
  RefreshIcon,
  Shield01Icon,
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
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import type { MemberConnection, MemberConnectionDetail } from "@guild/wire/rest";
import { PageHeader } from "../../components/page-header";
import { openExternal } from "../../lib/open-external";
import { HAS_SHELL } from "../../lib/session";
import {
  completePersonalMcpOAuth,
  createPersonalMcpServer,
  deletePersonalMcpServer,
  disconnectConnection,
  getMemberConnectionDetail,
  getMemberConnections,
  listPersonalMcpServers,
  probePersonalMcpDraft,
  probePersonalMcpServer,
  saveConnectionToken,
  startConnectionOAuth,
  startPersonalMcpOAuth,
  updatePersonalMcpServer,
  type PersonalMcpProbeResult,
  type PersonalMcpServer,
} from "./connections-api";
import type { ConnectionDetailRef } from "../thread/route";
import { applyMemberConnections, useMemberConnections } from "./connections-store";
import { FadeText } from "@guild/ui/components/fade-text";

type MemberConnectionWithPolicy = MemberConnection & { allow_member_auth?: boolean };

const SERVER_NAME_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;

interface HeaderDraft {
  key: string;
  value: string;
}

function isPersonalCapable(conn: MemberConnectionWithPolicy): boolean {
  if (conn.allow_member_auth === false) return false;
  return (
    conn.mode === "per_user_oauth" ||
    (conn.mode as string) === "both" ||
    (conn.auth_method !== undefined && conn.auth_method !== "shared")
  );
}

function looksLikeAuthError(error?: string): boolean {
  if (!error) return false;
  return /\b401\b|\b403\b|unauthoriz|forbidden|oauth|auth(entication|orization)?\s+(required|expired|failed)/i.test(
    error,
  );
}

function validateServerName(raw: string): string | null {
  const name = raw.trim();
  if (name === "") return null;
  if (!SERVER_NAME_RE.test(name)) {
    return "Use lowercase letters, numbers, hyphens, or underscores (starting with a letter or number).";
  }
  if (name.startsWith("int_")) {
    return 'Names starting with "int_" are reserved.';
  }
  return null;
}

function normalizeHttpUrl(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== "https:" && parsed.protocol !== "http:") return null;
    return parsed.href;
  } catch {
    return null;
  }
}

function buildManualHeaders(accessToken: string, headerRows: HeaderDraft[]): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const row of headerRows) {
    const k = row.key.trim();
    if (k !== "" && row.value !== "") {
      out[k] = row.value;
    }
  }
  const token = accessToken.trim();
  if (token && !Object.keys(out).some((k) => k.toLowerCase() === "authorization")) {
    out.Authorization = token.toLowerCase().startsWith("bearer ") ? token : `Bearer ${token}`;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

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
    <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-background text-sm font-semibold text-muted-foreground">
      {initial}
    </span>
  );
}

function StatusIndicator({ conn }: { conn: MemberConnectionWithPolicy }) {
  const personal = isPersonalCapable(conn);
  const cfg =
    conn.status === "connected"
      ? { dot: "bg-emerald-500", text: "Connected", tone: "text-emerald-700 dark:text-emerald-400" }
      : conn.status === "org_managed"
        ? { dot: "bg-emerald-500/70", text: "Shared", tone: "text-muted-foreground" }
        : conn.status === "expired"
          ? { dot: "bg-destructive", text: "Expired", tone: "text-destructive" }
          : conn.status === "error"
            ? { dot: "bg-destructive", text: "Error", tone: "text-destructive" }
            : !personal
              ? { dot: "bg-emerald-500/70", text: "Shared", tone: "text-muted-foreground" }
              : conn.required
                ? { dot: "bg-amber-500", text: "Required", tone: "text-amber-700 dark:text-amber-400" }
                : { dot: "bg-muted-foreground/40", text: "Not connected", tone: "text-muted-foreground" };

  return (
    <span className={`inline-flex shrink-0 items-center gap-1.5 text-sm ${cfg.tone}`}>
      <span className={`size-1.5 rounded-full ${cfg.dot}`} aria-hidden="true" />
      <span>{cfg.text}</span>
    </span>
  );
}

function authMethodLabel(conn: MemberConnectionWithPolicy): string {
  if (!isPersonalCapable(conn) || conn.auth_method === "shared") return "Organization shared";
  if (conn.auth_method === "personal_token") return "Personal token";
  return "Personal OAuth";
}

function ConnectionRow({
  conn,
  onChanged,
  onInspect,
}: {
  conn: MemberConnectionWithPolicy;
  onChanged: () => Promise<void>;
  onInspect: (conn: MemberConnectionWithPolicy) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [showManual, setShowManual] = useState(false);
  const [token, setToken] = useState("");
  const [accountLabel, setAccountLabel] = useState("");

  const startSignIn = async () => {
    setBusy(true);
    try {
      const { authorize_url, browser_start_url } = await startConnectionOAuth(conn.integration, "/connections");
      // In the shell the system browser is a separate session. Its start page
      // uses the browser's Guild login to begin OAuth for that user.
      // In a web browser the start response already set the binding cookie.
      const target = HAS_SHELL ? (browser_start_url ?? authorize_url) : authorize_url;
      openExternal(target, { link: true });
      setBusy(false);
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

  const personalCapable = isPersonalCapable(conn);
  const isPersonalTokenOnly = conn.auth_method === "personal_token";
  const sharedConnTag =
    !personalCapable && (conn.connection_label || (conn.connection_name && conn.connection_name !== "default"))
      ? conn.connection_label || conn.connection_name
      : null;

  const trailingMetaParts = [
    conn.account_label ? conn.account_label : null,
    personalCapable && conn.required && conn.required_teams?.length ? `for ${conn.required_teams.join(", ")}` : null,
  ].filter(Boolean);

  return (
    <li className="py-3.5">
      <div className="flex items-start gap-3">
        <IntegrationIcon conn={conn} />
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <FadeText className="font-medium text-foreground">{conn.label}</FadeText>
              {sharedConnTag && (
                <>
                  <span aria-hidden="true" className="text-muted-foreground">
                    ·
                  </span>
                  <span className="text-sm text-muted-foreground">{sharedConnTag}</span>
                </>
              )}
              <StatusIndicator conn={conn} />
            </div>
            {personalCapable && (
              <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                {isPersonalTokenOnly ? (
                  <Button
                    size="sm"
                    variant={conn.status === "connected" ? "outline" : "default"}
                    className="h-7 px-2.5 text-sm"
                    disabled={busy}
                    onClick={() => setShowManual((v) => !v)}
                  >
                    <Icon icon={Key01Icon} className="size-3" />
                    {conn.status === "connected" ? "Update token" : "Add token"}
                  </Button>
                ) : conn.status === "connected" ? null : conn.oauth_configured ? (
                  <Button
                    size="sm"
                    variant="default"
                    className="h-7 px-2.5 text-sm"
                    disabled={busy}
                    onClick={() => void startSignIn()}
                  >
                    <Icon icon={LinkSquare02Icon} className="size-3" />
                    Connect
                  </Button>
                ) : (
                  <span className="text-sm text-muted-foreground">Waiting for admin setup</span>
                )}
                {conn.status === "connected" && (
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-7 px-2 text-sm text-destructive hover:text-destructive"
                    disabled={busy}
                    onClick={() => void disconnect()}
                  >
                    <Icon icon={PlugSocketIcon} className="size-3" /> Disconnect
                  </Button>
                )}
              </div>
            )}
          </div>
          {conn.description && <p className="text-sm text-muted-foreground">{conn.description}</p>}
          <p className="text-sm text-muted-foreground/80">
            <button
              type="button"
              className="cursor-pointer underline-offset-2 hover:underline focus-visible:underline focus-visible:outline-none"
              onClick={() => onInspect(conn)}
            >
              {conn.tool_count} {conn.tool_count === 1 ? "tool" : "tools"}
            </button>
            {trailingMetaParts.length > 0 && ` · ${trailingMetaParts.join(" · ")}`}
          </p>
          {conn.last_error && (
            <p role="alert" className="flex items-center gap-1.5 text-sm text-destructive">
              <Icon icon={AlertCircleIcon} className="size-3.5 shrink-0" /> {conn.last_error}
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

function ConnectionDetailsDialog({
  slug,
  scope,
  conn,
  revision,
  onClose,
}: {
  slug: string | null;
  scope?: string;
  conn: MemberConnectionWithPolicy | null;
  revision: number;
  onClose: () => void;
}) {
  const [detail, setDetail] = useState<MemberConnectionDetail | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [query, setQuery] = useState("");
  const reqSeqRef = useRef(0);

  const loadDetail = useCallback(async (targetSlug: string, targetScope?: string, opts?: { silent?: boolean }) => {
    const seq = ++reqSeqRef.current;
    if (!opts?.silent) setLoading(true);
    setError(null);
    try {
      const res = await getMemberConnectionDetail(targetSlug, targetScope);
      if (reqSeqRef.current !== seq) return;
      setDetail(res);
    } catch (e) {
      if (reqSeqRef.current !== seq) return;
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      if (reqSeqRef.current === seq) setLoading(false);
    }
  }, []);

  useEffect(() => {
    reqSeqRef.current += 1;
    setDetail(null);
    setError(null);
    setQuery("");
    if (slug) {
      void loadDetail(slug, scope);
    }
  }, [slug, scope, loadDetail]);

  const prevRevisionRef = useRef(revision);
  useEffect(() => {
    if (prevRevisionRef.current === revision) return;
    prevRevisionRef.current = revision;
    if (slug) {
      void loadDetail(slug, scope, { silent: true });
    }
  }, [revision, slug, scope, loadDetail]);

  const active = detail && conn ? { ...detail, ...conn } : (detail ?? conn);
  const tools = detail?.tools ?? [];
  const filteredTools = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return tools;
    return tools.filter((t) => t.name.toLowerCase().includes(q) || (t.description ?? "").toLowerCase().includes(q));
  }, [tools, query]);

  const connectedAtLabel = active?.connected_at
    ? (() => {
        const d = new Date(active.connected_at);
        return Number.isNaN(d.getTime()) ? active.connected_at : d.toLocaleString();
      })()
    : null;

  return (
    <Dialog open={slug !== null} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="flex max-h-[min(85dvh,42rem)] max-w-lg flex-col overflow-hidden">
        {active ? (
          <>
            <DialogHeader>
              <div className="flex items-start gap-3">
                <IntegrationIcon conn={active} />
                <div className="min-w-0 flex-1 space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <DialogTitle>{active.label}</DialogTitle>
                    <StatusIndicator conn={active} />
                  </div>
                  {active.description && <DialogDescription>{active.description}</DialogDescription>}
                </div>
              </div>
            </DialogHeader>

            <div
              data-scrollable
              className="-mx-1 min-h-0 min-w-0 flex-1 space-y-4 overflow-x-hidden overflow-y-auto overscroll-none px-1 py-1"
            >
              <dl className="grid grid-cols-2 gap-x-4 gap-y-2 rounded-md border border-border bg-muted/30 px-3 py-2.5 text-sm">
                <div>
                  <dt className="text-muted-foreground">Authentication</dt>
                  <dd className="font-medium text-foreground">{authMethodLabel(active)}</dd>
                </div>
                {active.ceiling && (
                  <div>
                    <dt className="text-muted-foreground">Access level</dt>
                    <dd className="font-medium text-foreground capitalize">{active.ceiling}</dd>
                  </div>
                )}
                {!isPersonalCapable(active) && (active.connection_label || active.connection_name) && (
                  <div className="col-span-2">
                    <dt className="text-muted-foreground">Connection</dt>
                    <FadeText as="dd" className="font-medium text-foreground">
                      {active.connection_label || active.connection_name}
                    </FadeText>
                  </div>
                )}
                {active.account_label && (
                  <div className="col-span-2">
                    <dt className="text-muted-foreground">Account</dt>
                    <FadeText as="dd" className="font-medium text-foreground">
                      {active.account_label}
                    </FadeText>
                  </div>
                )}
                {connectedAtLabel && (
                  <div className="col-span-2">
                    <dt className="text-muted-foreground">Connected</dt>
                    <dd className="font-medium text-foreground">{connectedAtLabel}</dd>
                  </div>
                )}
                {isPersonalCapable(active) && active.required && active.required_teams?.length ? (
                  <div className="col-span-2">
                    <dt className="text-muted-foreground">Required for teams</dt>
                    <dd className="font-medium text-foreground">{active.required_teams.join(", ")}</dd>
                  </div>
                ) : null}
              </dl>

              {active.last_error && (
                <p
                  role="alert"
                  className="flex min-w-0 items-start gap-1.5 text-sm text-destructive [overflow-wrap:anywhere]"
                >
                  <Icon icon={AlertCircleIcon} className="mt-0.5 size-3.5 shrink-0" />{" "}
                  <span className="min-w-0">{active.last_error}</span>
                </p>
              )}

              <div className="space-y-2">
                <div className="flex items-center justify-between gap-2">
                  <h3 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                    Tools ({detail ? tools.length : active.tool_count})
                  </h3>
                </div>

                {tools.length > 8 && (
                  <Input
                    value={query}
                    onChange={(e) => setQuery(e.target.value)}
                    placeholder="Filter tools…"
                    aria-label="Filter tools"
                    className="h-8 text-sm"
                  />
                )}

                {loading ? (
                  <SkeletonRows rows={4} />
                ) : error ? (
                  <div className="flex items-center justify-between gap-2 rounded-md border border-destructive/30 bg-destructive/5 px-3 py-2 text-sm text-destructive">
                    <span className="flex items-center gap-1.5">
                      <Icon icon={AlertCircleIcon} className="size-3.5 shrink-0" /> {error}
                    </span>
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      className="h-6 px-2 text-sm"
                      onClick={() => void loadDetail(active.integration, scope)}
                    >
                      Retry
                    </Button>
                  </div>
                ) : filteredTools.length === 0 ? (
                  <p className="rounded-md border border-dashed border-border px-3 py-4 text-center text-sm text-muted-foreground">
                    {tools.length > 0
                      ? "No tools match your filter."
                      : isPersonalCapable(active) && active.status !== "connected"
                        ? "Connect your account to discover available tools."
                        : "No tools discovered yet."}
                  </p>
                ) : (
                  <ul className="min-w-0 divide-y divide-border rounded-md border border-border">
                    {filteredTools.map((tool) => (
                      <li key={tool.name} className="min-w-0 space-y-1 px-3 py-2">
                        <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                          <code className="min-w-0 text-sm font-medium text-foreground [overflow-wrap:anywhere]">
                            {tool.name}
                          </code>
                          <div className="flex shrink-0 items-center gap-1.5 text-sm text-muted-foreground">
                            <span>{tool.class}</span>
                            {tool.always_ask && (
                              <>
                                <span aria-hidden="true">·</span>
                                <span className="text-amber-600 dark:text-amber-400">Approval required</span>
                              </>
                            )}
                          </div>
                        </div>
                        {tool.description && (
                          <p className="text-sm leading-relaxed text-muted-foreground [overflow-wrap:anywhere]">
                            {tool.description}
                          </p>
                        )}
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            </div>
          </>
        ) : (
          <>
            <DialogHeader>
              <DialogTitle>{slug ?? "Connection"}</DialogTitle>
            </DialogHeader>
            {loading ? (
              <SkeletonRows rows={4} />
            ) : (
              <p className="py-2 text-sm text-muted-foreground">{error ?? "Connection not found."}</p>
            )}
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}

function CustomServerStatus({ server, probe }: { server: PersonalMcpServer; probe?: PersonalMcpProbeResult }) {
  const cfg = !server.enabled
    ? { dot: "bg-muted-foreground/40", text: "Disabled", tone: "text-muted-foreground" }
    : probe && !probe.ok
      ? looksLikeAuthError(probe.error)
        ? { dot: "bg-amber-500", text: "Sign-in required", tone: "text-amber-700 dark:text-amber-400" }
        : { dot: "bg-destructive", text: "Error", tone: "text-destructive" }
      : probe?.ok || server.oauth
        ? { dot: "bg-emerald-500", text: "Connected", tone: "text-emerald-700 dark:text-emerald-400" }
        : { dot: "bg-emerald-500/75", text: "Enabled", tone: "text-muted-foreground" };

  return (
    <span className={`inline-flex shrink-0 items-center gap-1.5 text-sm ${cfg.tone}`}>
      <span className={`size-1.5 rounded-full ${cfg.dot}`} aria-hidden="true" />
      <span>{cfg.text}</span>
    </span>
  );
}

function customAuthSummary(server: PersonalMcpServer): string {
  if (server.oauth) return "Signed in";
  if (server.headers.length === 0) return "No auth";
  if (server.headers.length === 1 && server.headers[0]?.name.toLowerCase() === "authorization") {
    return "Token";
  }
  return `${server.headers.length} custom ${server.headers.length === 1 ? "header" : "headers"}`;
}

function CustomIntegrationRow({
  server,
  probe,
  onProbeResult,
  onStartSignIn,
  onInspect,
  onUpdated,
  onDeleted,
}: {
  server: PersonalMcpServer;
  probe?: PersonalMcpProbeResult;
  onProbeResult: (serverId: string, result: PersonalMcpProbeResult) => void;
  onStartSignIn: (server: PersonalMcpServer) => Promise<void>;
  onInspect: (server: PersonalMcpServer, probe: PersonalMcpProbeResult) => void;
  onUpdated: (server: PersonalMcpServer) => void;
  onDeleted: (serverId: string) => void;
}) {
  const [toggling, setToggling] = useState(false);
  const [probing, setProbing] = useState(false);
  const [startingSignIn, setStartingSignIn] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const toggleEnabled = async () => {
    setToggling(true);
    try {
      const { server: updated } = await updatePersonalMcpServer(server.id, { enabled: !server.enabled });
      onUpdated(updated);
      toast.success(updated.enabled ? `Enabled ${updated.name}` : `Disabled ${updated.name}`);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setToggling(false);
    }
  };

  const runProbe = async () => {
    setProbing(true);
    try {
      const res = await probePersonalMcpServer(server.id);
      onProbeResult(server.id, res);
      if (res.ok) {
        const count = res.tools?.length ?? 0;
        toast.success(`${server.name} connected`, {
          description: `${count} ${count === 1 ? "tool" : "tools"} available`,
        });
      } else {
        toast.error(`Connection test failed for ${server.name}`, {
          description: res.error || "Could not reach integration",
        });
      }
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      onProbeResult(server.id, { ok: false, error: msg });
      toast.error(msg);
    } finally {
      setProbing(false);
    }
  };

  const triggerSignIn = async () => {
    setStartingSignIn(true);
    try {
      await onStartSignIn(server);
    } finally {
      setStartingSignIn(false);
    }
  };

  const confirmDelete = async () => {
    setDeleting(true);
    try {
      await deletePersonalMcpServer(server.id);
      setDeleteOpen(false);
      onDeleted(server.id);
      toast.success(`Removed ${server.name}`);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setDeleting(false);
    }
  };

  const needsSignIn = !server.oauth && (looksLikeAuthError(probe?.error) || server.headers.length === 0);
  const showSignInButton = server.oauth || needsSignIn;
  const toolCount = probe?.ok ? probe.tools?.length : undefined;

  return (
    <li className="py-3.5">
      <div className="flex items-start gap-3">
        <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-background text-muted-foreground">
          <Icon icon={Plug01Icon} className="size-4" />
        </span>
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1.5">
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <FadeText className="font-medium text-foreground">{server.name}</FadeText>
              <CustomServerStatus server={server} probe={probe} />
            </div>
            <div className="flex shrink-0 flex-wrap items-center gap-1.5">
              <label className="mr-1 inline-flex cursor-pointer items-center gap-1.5 text-sm text-muted-foreground">
                <input
                  type="checkbox"
                  role="switch"
                  aria-label={`Enable ${server.name}`}
                  checked={server.enabled}
                  disabled={toggling}
                  onChange={() => void toggleEnabled()}
                  className="size-3.5 accent-primary"
                />
                <span>{server.enabled ? "On" : "Off"}</span>
              </label>
              <Button
                size="sm"
                variant="outline"
                className="h-7 px-2.5 text-sm"
                disabled={probing || !server.enabled}
                onClick={() => void runProbe()}
              >
                {probing ? (
                  <Icon icon={Loading02Icon} className="size-3 animate-spin" />
                ) : (
                  <Icon icon={Wrench01Icon} className="size-3" />
                )}
                Test
              </Button>
              {showSignInButton && (
                <Button
                  size="sm"
                  variant={looksLikeAuthError(probe?.error) ? "default" : "outline"}
                  className="h-7 px-2.5 text-sm"
                  disabled={startingSignIn}
                  onClick={() => void triggerSignIn()}
                >
                  {startingSignIn ? (
                    <Icon icon={Loading02Icon} className="size-3 animate-spin" />
                  ) : (
                    <Icon icon={LinkSquare02Icon} className="size-3" />
                  )}
                  {server.oauth ? "Reconnect" : "Sign in"}
                </Button>
              )}
              <Button
                size="sm"
                variant="ghost"
                aria-label={`Delete ${server.name}`}
                className="h-7 px-2 text-sm text-destructive hover:text-destructive"
                onClick={() => setDeleteOpen(true)}
              >
                <Icon icon={Delete02Icon} className="size-3" />
                Delete
              </Button>
            </div>
          </div>
          <FadeText as="p" className="font-mono text-sm text-muted-foreground" title={server.url}>
            {server.url}
          </FadeText>
          <p className="text-sm text-muted-foreground/80">
            {customAuthSummary(server)}
            {toolCount !== undefined && probe && (
              <>
                {" · "}
                <button
                  type="button"
                  className="cursor-pointer underline-offset-2 hover:underline focus-visible:underline focus-visible:outline-none"
                  onClick={() => onInspect(server, probe)}
                >
                  {toolCount} {toolCount === 1 ? "tool" : "tools"}
                </button>
              </>
            )}
          </p>
          {probe && !probe.ok && probe.error && (
            <p role="alert" className="flex items-center gap-1.5 text-sm text-destructive">
              <Icon icon={AlertCircleIcon} className="size-3.5 shrink-0" /> {probe.error}
            </p>
          )}
        </div>
      </div>

      <AlertDialog open={deleteOpen} onOpenChange={setDeleteOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete {server.name}?</AlertDialogTitle>
            <AlertDialogDescription>
              Its tools will no longer be available in your chats, and its saved credentials will be removed.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white hover:bg-destructive/90"
              disabled={deleting}
              onClick={() => void confirmDelete()}
            >
              {deleting ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </li>
  );
}

function AddCustomIntegrationDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: (server: PersonalMcpServer, probe?: PersonalMcpProbeResult) => void;
}) {
  const [url, setUrl] = useState("");
  const [manual, setManual] = useState(false);
  const [authPromptNote, setAuthPromptNote] = useState<string | null>(null);
  const [name, setName] = useState("");
  const [accessToken, setAccessToken] = useState("");
  const [showHeaders, setShowHeaders] = useState(false);
  const [headerRows, setHeaderRows] = useState<HeaderDraft[]>([{ key: "", value: "" }]);
  const [busy, setBusy] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  const [authorizationUrl, setAuthorizationUrl] = useState<string | null>(null);
  const [completionCode, setCompletionCode] = useState("");

  const reset = () => {
    setUrl("");
    setManual(false);
    setAuthPromptNote(null);
    setName("");
    setAccessToken("");
    setShowHeaders(false);
    setHeaderRows([{ key: "", value: "" }]);
    setBusy(false);
    setFormError(null);
    setAuthorizationUrl(null);
    setCompletionCode("");
  };

  const handleClose = (nextOpen: boolean) => {
    if (!nextOpen) reset();
    onOpenChange(nextOpen);
  };

  const handleSubmit = async () => {
    if (authorizationUrl !== null) {
      const code = completionCode.trim();
      if (!code) {
        setFormError("Paste the one-time code from your browser.");
        return;
      }
      setBusy(true);
      setFormError(null);
      try {
        const { server, probe } = await completePersonalMcpOAuth(code);
        toast.success(`Connected ${server.name}`);
        reset();
        onOpenChange(false);
        onCreated(server, probe);
      } catch (e) {
        setFormError(e instanceof Error ? e.message : String(e));
      } finally {
        setBusy(false);
      }
      return;
    }

    const normalizedUrl = normalizeHttpUrl(url);
    if (!normalizedUrl) {
      setFormError("Enter a valid https:// or http:// URL.");
      return;
    }
    const nameErr = manual ? validateServerName(name) : null;
    if (nameErr) {
      setFormError(nameErr);
      return;
    }

    setBusy(true);
    setFormError(null);
    try {
      if (!manual) {
        const parsed = new URL(normalizedUrl);
        if (parsed.protocol === "https:") {
          const oauthStart = await startPersonalMcpOAuth({ url: normalizedUrl });
          if (oauthStart.authorizationUrl !== null) {
            setAuthorizationUrl(oauthStart.authorizationUrl);
            openExternal(oauthStart.authorizationUrl, { link: true });
            return;
          }
        }
        const probe = await probePersonalMcpDraft({ url: normalizedUrl });
        if (!probe.ok) {
          if (looksLikeAuthError(probe.error)) {
            setManual(true);
            setAuthPromptNote("This integration requires credentials. Paste an API key or access token below.");
            return;
          }
          setFormError(probe.error || "Could not reach that URL.");
          return;
        }
        const { server, probe: savedProbe } = await createPersonalMcpServer({ url: normalizedUrl });
        toast.success(`Added ${server.name}`);
        reset();
        onOpenChange(false);
        onCreated(server, savedProbe ?? probe);
        return;
      }

      const headers = buildManualHeaders(accessToken, showHeaders ? headerRows : []);
      const { server, probe } = await createPersonalMcpServer({
        name: name.trim() || undefined,
        url: normalizedUrl,
        headers,
      });
      toast.success(`Added ${server.name}`);
      reset();
      onOpenChange(false);
      onCreated(server, probe);
    } catch (e) {
      setFormError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const authorizing = authorizationUrl !== null;

  return (
    <Dialog open={open} onOpenChange={handleClose}>
      <DialogContent className="flex max-h-[min(85dvh,42rem)] max-w-md flex-col overflow-hidden">
        <DialogHeader>
          <DialogTitle>{authorizing ? "Finish signing in" : "Add custom integration"}</DialogTitle>
          <DialogDescription>
            {authorizing
              ? "Complete sign-in in your browser, then paste the one-time code shown on the page."
              : "Paste a URL and Guild will detect how to sign in automatically."}
          </DialogDescription>
        </DialogHeader>

        <div data-scrollable className="-mx-1 min-h-0 flex-1 space-y-4 overflow-y-auto overscroll-none px-1 py-1">
          {!authorizing ? (
            <>
              <div className="space-y-1.5">
                <label htmlFor="custom-integration-url" className="text-sm font-medium text-foreground">
                  Integration URL
                </label>
                <Input
                  id="custom-integration-url"
                  type="url"
                  value={url}
                  onChange={(e) => {
                    setUrl(e.target.value);
                    setFormError(null);
                  }}
                  placeholder="https://tools.example.com"
                  autoComplete="off"
                />
              </div>

              <label className="flex cursor-pointer items-center gap-2 text-sm text-muted-foreground">
                <input
                  type="checkbox"
                  checked={manual}
                  onChange={(e) => {
                    setManual(e.target.checked);
                    if (!e.target.checked) setAuthPromptNote(null);
                    setFormError(null);
                  }}
                />
                Configure connection manually
              </label>

              {manual && (
                <div className="space-y-3 rounded-lg border border-border bg-muted/30 p-3">
                  {authPromptNote && (
                    <p role="status" className="text-sm text-amber-700 dark:text-amber-300">
                      {authPromptNote}
                    </p>
                  )}

                  <div className="space-y-1.5">
                    <label htmlFor="custom-integration-token" className="text-sm font-medium text-foreground">
                      API key or token <span className="font-normal text-muted-foreground">(optional)</span>
                    </label>
                    <Input
                      id="custom-integration-token"
                      type="password"
                      value={accessToken}
                      onChange={(e) => setAccessToken(e.target.value)}
                      placeholder="Paste access token or API key"
                      autoComplete="off"
                    />
                  </div>

                  <div className="space-y-1.5">
                    <label htmlFor="custom-integration-name" className="text-sm font-medium text-foreground">
                      Name <span className="font-normal text-muted-foreground">(optional)</span>
                    </label>
                    <Input
                      id="custom-integration-name"
                      value={name}
                      onChange={(e) => setName(e.target.value)}
                      placeholder="Auto-detected"
                      autoComplete="off"
                    />
                  </div>

                  <div className="space-y-2">
                    <button
                      type="button"
                      className="text-sm font-medium text-muted-foreground hover:text-foreground"
                      onClick={() => setShowHeaders((v) => !v)}
                    >
                      {showHeaders ? "Hide custom headers" : "+ Add custom headers"}
                    </button>
                    {showHeaders && (
                      <div className="space-y-2">
                        {headerRows.map((row, idx) => (
                          <div key={idx} className="flex items-center gap-2">
                            <Input
                              className="w-36"
                              aria-label={`Header name ${idx + 1}`}
                              placeholder="Header name"
                              value={row.key}
                              onChange={(e) => {
                                const val = e.target.value;
                                setHeaderRows((prev) => prev.map((r, j) => (j === idx ? { ...r, key: val } : r)));
                              }}
                            />
                            <Input
                              className="flex-1"
                              type="password"
                              aria-label={`Header value ${idx + 1}`}
                              placeholder="Header value"
                              value={row.value}
                              onChange={(e) => {
                                const val = e.target.value;
                                setHeaderRows((prev) => prev.map((r, j) => (j === idx ? { ...r, value: val } : r)));
                              }}
                            />
                            <Button
                              type="button"
                              variant="ghost"
                              size="icon"
                              aria-label={`Remove header ${idx + 1}`}
                              className="size-8 shrink-0 text-muted-foreground"
                              disabled={headerRows.length === 1}
                              onClick={() => setHeaderRows((prev) => prev.filter((_, j) => j !== idx))}
                            >
                              <Icon icon={Delete02Icon} className="size-3.5" />
                            </Button>
                          </div>
                        ))}
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setHeaderRows((prev) => [...prev, { key: "", value: "" }])}
                        >
                          <Icon icon={Add01Icon} className="size-3.5" /> Add header
                        </Button>
                      </div>
                    )}
                  </div>
                </div>
              )}
            </>
          ) : (
            <div className="space-y-3">
              <div className="flex items-center gap-2 rounded-md border border-border bg-muted/40 px-3 py-2 text-sm text-muted-foreground">
                <Icon icon={Shield01Icon} className="size-4 shrink-0 text-primary" />
                <span>A sign-in window was opened in your browser.</span>
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => openExternal(authorizationUrl, { link: true })}
              >
                <Icon icon={LinkSquare02Icon} className="size-3.5" /> Open sign-in page
              </Button>
              <div className="space-y-1.5">
                <label htmlFor="custom-integration-oauth-code" className="text-sm font-medium text-foreground">
                  One-time code
                </label>
                <Input
                  id="custom-integration-oauth-code"
                  value={completionCode}
                  onChange={(e) => setCompletionCode(e.target.value)}
                  placeholder="Paste code from browser"
                  autoComplete="off"
                />
              </div>
            </div>
          )}

          {formError && (
            <p role="alert" className="flex items-center gap-1.5 text-sm text-destructive">
              <Icon icon={AlertCircleIcon} className="size-3.5 shrink-0" /> {formError}
            </p>
          )}
        </div>

        <DialogFooter>
          {authorizing ? (
            <>
              <Button
                type="button"
                variant="ghost"
                disabled={busy}
                onClick={() => {
                  setAuthorizationUrl(null);
                  setCompletionCode("");
                  setFormError(null);
                }}
              >
                Back
              </Button>
              <Button type="button" disabled={busy || !completionCode.trim()} onClick={() => void handleSubmit()}>
                {busy && <Icon icon={Loading02Icon} className="size-3.5 animate-spin" />}
                Finish connecting
              </Button>
            </>
          ) : (
            <>
              <Button type="button" variant="ghost" disabled={busy} onClick={() => handleClose(false)}>
                Cancel
              </Button>
              <Button type="button" disabled={busy || !url.trim()} onClick={() => void handleSubmit()}>
                {busy && <Icon icon={Loading02Icon} className="size-3.5 animate-spin" />}
                Connect
              </Button>
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function ReconnectSignInDialog({
  target,
  onClose,
  onCompleted,
}: {
  target: { authorizationUrl: string; server: PersonalMcpServer } | null;
  onClose: () => void;
  onCompleted: (server: PersonalMcpServer, probe?: PersonalMcpProbeResult) => void;
}) {
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!target) {
      setCode("");
      setError(null);
      setBusy(false);
    }
  }, [target]);

  const finish = async () => {
    if (!target || !code.trim()) return;
    setBusy(true);
    setError(null);
    try {
      const { server: created, probe } = await completePersonalMcpOAuth(code.trim());
      let finalServer = created;
      try {
        await deletePersonalMcpServer(target.server.id);
        if (created.name !== target.server.name) {
          const renamed = await updatePersonalMcpServer(created.id, { name: target.server.name });
          finalServer = renamed.server;
        }
      } catch {
        // The newly authorized integration is already saved; keep it even if cleanup fails.
      }
      toast.success(`Connected ${finalServer.name}`);
      onCompleted(finalServer, probe);
      onClose();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog open={target !== null} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="flex max-h-[min(85dvh,42rem)] max-w-lg flex-col overflow-hidden">
        <DialogHeader>
          <DialogTitle>Connect {target?.server.name}</DialogTitle>
          <DialogDescription>
            Sign in in your browser, then paste the one-time code shown on the page.
          </DialogDescription>
        </DialogHeader>
        <div data-scrollable className="-mx-1 min-h-0 flex-1 space-y-3 overflow-y-auto overscroll-none px-1 py-1">
          {target && (
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => openExternal(target.authorizationUrl, { link: true })}
            >
              <Icon icon={LinkSquare02Icon} className="size-3.5" /> Open sign-in page
            </Button>
          )}
          <div className="space-y-1.5">
            <label htmlFor="reconnect-integration-code" className="text-sm font-medium text-foreground">
              One-time code
            </label>
            <Input
              id="reconnect-integration-code"
              value={code}
              onChange={(e) => setCode(e.target.value)}
              placeholder="Paste code from browser"
              autoComplete="off"
            />
          </div>
          {error && (
            <p role="alert" className="flex items-center gap-1.5 text-sm text-destructive">
              <Icon icon={AlertCircleIcon} className="size-3.5 shrink-0" /> {error}
            </p>
          )}
        </div>
        <DialogFooter>
          <Button type="button" variant="ghost" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button type="button" disabled={busy || !code.trim()} onClick={() => void finish()}>
            {busy && <Icon icon={Loading02Icon} className="size-3.5 animate-spin" />}
            Finish connecting
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function CustomIntegrationDetailsDialog({
  serverId,
  server,
  probe,
  loaded,
  onProbeResult,
  onClose,
}: {
  serverId: string | null;
  server: PersonalMcpServer | null;
  probe?: PersonalMcpProbeResult;
  loaded: boolean;
  onProbeResult: (serverId: string, result: PersonalMcpProbeResult) => void;
  onClose: () => void;
}) {
  const [query, setQuery] = useState("");
  const [probing, setProbing] = useState(false);

  useEffect(() => {
    setQuery("");
  }, [serverId]);

  useEffect(() => {
    if (!server || !server.enabled || probe !== undefined) return;
    let cancelled = false;
    setProbing(true);
    void probePersonalMcpServer(server.id)
      .then((res) => {
        if (!cancelled) onProbeResult(server.id, res);
      })
      .catch((e) => {
        if (!cancelled) onProbeResult(server.id, { ok: false, error: e instanceof Error ? e.message : String(e) });
      })
      .finally(() => {
        if (!cancelled) setProbing(false);
      });
    return () => {
      cancelled = true;
    };
  }, [server, probe, onProbeResult]);

  const tools = probe?.tools ?? [];
  const filteredTools = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return tools;
    return tools.filter((t) => t.name.toLowerCase().includes(q) || (t.description ?? "").toLowerCase().includes(q));
  }, [tools, query]);

  return (
    <Dialog open={serverId !== null} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="flex max-h-[min(85dvh,42rem)] max-w-lg flex-col overflow-hidden">
        {server ? (
          <>
            <DialogHeader>
              <div className="flex flex-wrap items-center gap-2">
                <DialogTitle>{server.name}</DialogTitle>
                <CustomServerStatus server={server} probe={probe} />
              </div>
              <DialogDescription className="font-mono text-sm">
                <FadeText as="span" className="block">
                  {server.url}
                </FadeText>
              </DialogDescription>
            </DialogHeader>
            <div
              data-scrollable
              className="-mx-1 min-h-0 min-w-0 flex-1 space-y-3 overflow-x-hidden overflow-y-auto overscroll-none px-1 py-1"
            >
              {probe && !probe.ok && probe.error && (
                <p
                  role="alert"
                  className="flex min-w-0 items-start gap-1.5 text-sm text-destructive [overflow-wrap:anywhere]"
                >
                  <Icon icon={AlertCircleIcon} className="mt-0.5 size-3.5 shrink-0" />{" "}
                  <span className="min-w-0">{probe.error}</span>
                </p>
              )}
              <div className="space-y-2">
                <h3 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                  Tools ({tools.length})
                </h3>
                {tools.length > 8 && (
                  <Input
                    value={query}
                    onChange={(e) => setQuery(e.target.value)}
                    placeholder="Filter tools…"
                    aria-label="Filter tools"
                    className="h-8 text-sm"
                  />
                )}
                {probing ? (
                  <SkeletonRows rows={4} />
                ) : filteredTools.length === 0 ? (
                  <p className="rounded-md border border-dashed border-border px-3 py-4 text-center text-sm text-muted-foreground">
                    {tools.length > 0 ? "No tools match your filter." : "No tools discovered."}
                  </p>
                ) : (
                  <ul className="min-w-0 divide-y divide-border rounded-md border border-border">
                    {filteredTools.map((tool) => (
                      <li key={tool.call_name || tool.name} className="min-w-0 space-y-1 px-3 py-2">
                        <code className="block min-w-0 text-sm font-medium text-foreground [overflow-wrap:anywhere]">
                          {tool.name}
                        </code>
                        {tool.description && (
                          <p className="text-sm leading-relaxed text-muted-foreground [overflow-wrap:anywhere]">
                            {tool.description}
                          </p>
                        )}
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            </div>
          </>
        ) : (
          <>
            <DialogHeader>
              <DialogTitle>Custom integration</DialogTitle>
            </DialogHeader>
            {!loaded ? (
              <SkeletonRows rows={3} />
            ) : (
              <p className="py-2 text-sm text-muted-foreground">Integration not found.</p>
            )}
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}

export function ConnectionsPage({
  selectedDetail,
  onSelectDetail,
}: {
  selectedDetail?: ConnectionDetailRef | null;
  onSelectDetail?: (detail: ConnectionDetailRef | null) => void;
} = {}) {
  const { requiredMissingCount, connections, loaded, revision } = useMemberConnections();
  const [refreshing, setRefreshing] = useState(false);
  const [customServers, setCustomServers] = useState<PersonalMcpServer[]>([]);
  const [customLoaded, setCustomLoaded] = useState(false);
  const [customError, setCustomError] = useState<string | null>(null);
  const [probes, setProbes] = useState<Record<string, PersonalMcpProbeResult>>({});
  const [addOpen, setAddOpen] = useState(false);
  const [localDetail, setLocalDetail] = useState<ConnectionDetailRef | null>(null);
  const [signInTarget, setSignInTarget] = useState<{ authorizationUrl: string; server: PersonalMcpServer } | null>(
    null,
  );

  const activeDetail = onSelectDetail ? (selectedDetail ?? null) : localDetail;
  const selectDetail = useCallback(
    (next: ConnectionDetailRef | null) => {
      if (onSelectDetail) onSelectDetail(next);
      else setLocalDetail(next);
    },
    [onSelectDetail],
  );
  const selectedIntegrationSlug = activeDetail?.kind === "integration" ? activeDetail.id : null;
  const selectedIntegrationScope = activeDetail?.kind === "integration" ? activeDetail.scope : undefined;
  const selectedIntegrationConn = useMemo(() => {
    if (!selectedIntegrationSlug) return null;
    const matches = connections.filter((c) => c.integration === selectedIntegrationSlug);
    if (matches.length === 0) return null;
    if (selectedIntegrationScope === "shared") {
      return matches.find((c) => !isPersonalCapable(c)) ?? null;
    }
    if (selectedIntegrationScope?.startsWith("shared:")) {
      const targetName = selectedIntegrationScope.slice("shared:".length);
      return (
        matches.find(
          (c) =>
            !isPersonalCapable(c) &&
            (c.connection_name === targetName || c.connection_source === selectedIntegrationScope),
        ) ?? null
      );
    }
    if (selectedIntegrationScope === "personal") {
      return matches.find((c) => isPersonalCapable(c)) ?? null;
    }
    return matches.find((c) => isPersonalCapable(c)) ?? matches[0] ?? null;
  }, [connections, selectedIntegrationSlug, selectedIntegrationScope]);
  const selectedCustomId = activeDetail?.kind === "custom" ? activeDetail.id : null;
  const selectedCustomServer = useMemo(
    () => (selectedCustomId ? (customServers.find((s) => s.id === selectedCustomId) ?? null) : null),
    [customServers, selectedCustomId],
  );

  const loadCustomServers = useCallback(async () => {
    try {
      const res = await listPersonalMcpServers();
      setCustomServers(Array.isArray(res?.servers) ? res.servers : []);
      setCustomError(null);
    } catch (e) {
      setCustomError(e instanceof Error ? e.message : String(e));
    } finally {
      setCustomLoaded(true);
    }
  }, []);

  const refresh = useCallback(async () => {
    setRefreshing(true);
    try {
      const [sumResult] = await Promise.allSettled([getMemberConnections(), loadCustomServers()]);
      if (sumResult.status === "fulfilled") {
        applyMemberConnections(sumResult.value.required_missing_count, sumResult.value.connections ?? []);
      } else {
        toast.error(sumResult.reason instanceof Error ? sumResult.reason.message : String(sumResult.reason));
      }
    } finally {
      setRefreshing(false);
    }
  }, [loadCustomServers]);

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

  const personalMissingCount = useMemo(
    () => connections.filter((c) => isPersonalCapable(c) && c.required && c.status !== "connected").length,
    [connections],
  );
  const effectiveMissingCount = loaded ? personalMissingCount : requiredMissingCount;

  const groups = useMemo(
    () =>
      [
        {
          label: "Required for your teams",
          items: connections.filter((c) => isPersonalCapable(c) && c.required),
        },
        {
          label: "Optional",
          items: connections.filter((c) => isPersonalCapable(c) && !c.required),
        },
        {
          label: "Shared by your organization",
          items: connections.filter((c) => !isPersonalCapable(c)),
        },
      ].filter((g) => g.items.length > 0),
    [connections],
  );

  const handleStartRowSignIn = async (server: PersonalMcpServer) => {
    try {
      const res = await startPersonalMcpOAuth({ url: server.url });
      if (!res.authorizationUrl) {
        toast.info(`${server.name} does not support automatic browser sign-in.`);
        return;
      }
      setSignInTarget({ authorizationUrl: res.authorizationUrl, server });
      openExternal(res.authorizationUrl, { link: true });
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    }
  };

  const handleCustomCreated = (server: PersonalMcpServer, probe?: PersonalMcpProbeResult) => {
    setCustomServers((prev) => [...prev.filter((s) => s.id !== server.id), server]);
    if (probe) {
      setProbes((prev) => ({ ...prev, [server.id]: probe }));
    } else if (server.enabled) {
      void probePersonalMcpServer(server.id)
        .then((res) => setProbes((prev) => ({ ...prev, [server.id]: res })))
        .catch(() => {});
    }
  };

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
        <PageHeader
          variant="work"
          title="Connections"
          actions={
            <>
              <Button
                variant="ghost"
                size="icon"
                aria-label="Add custom integration"
                title="Add custom integration"
                onClick={() => setAddOpen(true)}
              >
                <Icon icon={Add01Icon} />
              </Button>
              <Button
                variant="ghost"
                size="icon"
                aria-label="Refresh connections"
                title="Refresh connections"
                onClick={() => void refresh()}
                disabled={refreshing}
              >
                <Icon icon={RefreshIcon} className={refreshing ? "animate-spin" : undefined} />
              </Button>
            </>
          }
        />

        <div className="work-page-content space-y-8 pb-10 pt-2">
          {customServers.length > 0 && (
            <section aria-label="Custom integrations" className="space-y-2">
              <div className="space-y-0.5">
                <h2 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                  Custom integrations
                </h2>
                <p className="text-sm text-muted-foreground">
                  Personal integrations you add by URL, visible only to you.
                </p>
              </div>
              {customError && (
                <p role="alert" className="flex items-center gap-1.5 text-sm text-destructive">
                  <Icon icon={AlertCircleIcon} className="size-3.5 shrink-0" /> {customError}
                </p>
              )}
              <ul className="divide-y divide-border border-y border-border">
                {customServers.map((server) => (
                  <CustomIntegrationRow
                    key={server.id}
                    server={server}
                    probe={probes[server.id]}
                    onProbeResult={(id, res) => setProbes((prev) => ({ ...prev, [id]: res }))}
                    onStartSignIn={handleStartRowSignIn}
                    onInspect={(srv) => selectDetail({ kind: "custom", id: srv.id })}
                    onUpdated={(updated) =>
                      setCustomServers((prev) => prev.map((s) => (s.id === updated.id ? updated : s)))
                    }
                    onDeleted={(id) => {
                      setCustomServers((prev) => prev.filter((s) => s.id !== id));
                      setProbes((prev) => {
                        const next = { ...prev };
                        delete next[id];
                        return next;
                      });
                      if (selectedCustomId === id) {
                        selectDetail(null);
                      }
                    }}
                  />
                ))}
              </ul>
            </section>
          )}

          {effectiveMissingCount > 0 && (
            <div className="flex items-center gap-2 rounded-md border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-sm text-amber-800 dark:text-amber-300">
              <Icon icon={AlertCircleIcon} className="size-4 shrink-0" />
              <span>
                <strong>{effectiveMissingCount}</strong> required team{" "}
                {effectiveMissingCount === 1 ? "integration needs" : "integrations need"} your personal account.
              </span>
            </div>
          )}

          {!loaded && connections.length === 0 ? (
            <SkeletonRows rows={4} />
          ) : connections.length === 0 && customServers.length === 0 && customLoaded ? (
            <EmptyState
              icon={Plug01Icon}
              title="No connections yet"
              hint="Integrations configured for your organization appear here, or use + above to add a custom one."
            />
          ) : (
            groups.map(({ label, items }) => (
              <section key={label} className="space-y-2">
                <h2 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">{label}</h2>
                <ul className="divide-y divide-border border-y border-border">
                  {items.map((conn) => (
                    <ConnectionRow
                      key={`${conn.integration}:${conn.connection_source ?? (isPersonalCapable(conn) ? "personal" : "shared")}`}
                      conn={conn}
                      onChanged={refresh}
                      onInspect={(target) => {
                        if (!isPersonalCapable(target)) {
                          const targetScope = target.connection_name
                            ? `shared:${target.connection_name}`
                            : target.connection_source?.startsWith("shared:")
                              ? target.connection_source
                              : "shared";
                          selectDetail({ kind: "integration", id: target.integration, scope: targetScope });
                          return;
                        }
                        selectDetail({ kind: "integration", id: target.integration });
                      }}
                    />
                  ))}
                </ul>
              </section>
            ))
          )}
        </div>
      </div>

      <AddCustomIntegrationDialog open={addOpen} onOpenChange={setAddOpen} onCreated={handleCustomCreated} />
      <ConnectionDetailsDialog
        slug={selectedIntegrationSlug}
        scope={selectedIntegrationScope}
        conn={selectedIntegrationConn}
        revision={revision}
        onClose={() => selectDetail(null)}
      />
      <CustomIntegrationDetailsDialog
        serverId={selectedCustomId}
        server={selectedCustomServer}
        probe={selectedCustomId ? probes[selectedCustomId] : undefined}
        loaded={customLoaded}
        onProbeResult={(id, res) => setProbes((prev) => ({ ...prev, [id]: res }))}
        onClose={() => selectDetail(null)}
      />
      <ReconnectSignInDialog
        target={signInTarget}
        onClose={() => setSignInTarget(null)}
        onCompleted={(server, probe) => {
          if (probe) setProbes((prev) => ({ ...prev, [server.id]: probe }));
          void loadCustomServers();
        }}
      />
    </div>
  );
}
