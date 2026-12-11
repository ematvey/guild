import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AlertCircle,
  CheckCircle2,
  ExternalLink,
  KeyRound,
  Loader2,
  Plug,
  Plus,
  RefreshCw,
  Shield,
  Trash2,
  Unplug,
  Wrench,
} from "lucide-react";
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
import type { MemberConnection } from "@guild/wire/rest";
import { PageHeader } from "../../components/page-header";
import { openExternal } from "../../lib/open-external";
import {
  completePersonalMcpOAuth,
  createPersonalMcpServer,
  deletePersonalMcpServer,
  disconnectConnection,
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
import { applyMemberConnections, useMemberConnections } from "./connections-store";

type MemberConnectionWithPolicy = MemberConnection & { allow_member_auth?: boolean };

const SERVER_NAME_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;

type CustomAuthMode = "oauth" | "bearer" | "headers" | "none";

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

function buildHeadersMap(
  mode: CustomAuthMode,
  bearerToken: string,
  headerRows: HeaderDraft[],
): Record<string, string> | undefined {
  if (mode === "bearer") {
    const token = bearerToken.trim();
    if (!token) return undefined;
    return { Authorization: token.toLowerCase().startsWith("bearer ") ? token : `Bearer ${token}` };
  }
  if (mode === "headers") {
    const out: Record<string, string> = {};
    for (const row of headerRows) {
      const k = row.key.trim();
      if (k !== "" && row.value !== "") {
        out[k] = row.value;
      }
    }
    return Object.keys(out).length > 0 ? out : undefined;
  }
  return undefined;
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
    <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-background text-xs font-semibold text-muted-foreground">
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
    <span className={`inline-flex shrink-0 items-center gap-1.5 text-xs ${cfg.tone}`}>
      <span className={`size-1.5 rounded-full ${cfg.dot}`} aria-hidden="true" />
      <span>{cfg.text}</span>
    </span>
  );
}

function ConnectionRow({ conn, onChanged }: { conn: MemberConnectionWithPolicy; onChanged: () => Promise<void> }) {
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

  const personalCapable = isPersonalCapable(conn);
  const isPersonalTokenOnly = conn.auth_method === "personal_token";

  const metaParts = [
    `${conn.tool_count} ${conn.tool_count === 1 ? "tool" : "tools"}`,
    conn.ceiling,
    conn.account_label ? conn.account_label : null,
    personalCapable && conn.required && conn.required_teams?.length ? `for ${conn.required_teams.join(", ")}` : null,
  ].filter(Boolean);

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

function CustomServerStatus({ server, probe }: { server: PersonalMcpServer; probe?: PersonalMcpProbeResult }) {
  const cfg = !server.enabled
    ? { dot: "bg-muted-foreground/40", text: "Disabled", tone: "text-muted-foreground" }
    : probe && !probe.ok
      ? looksLikeAuthError(probe.error)
        ? { dot: "bg-amber-500", text: "Sign-in required", tone: "text-amber-700 dark:text-amber-400" }
        : { dot: "bg-destructive", text: "Error", tone: "text-destructive" }
      : probe?.ok
        ? { dot: "bg-emerald-500", text: "Connected", tone: "text-emerald-700 dark:text-emerald-400" }
        : server.oauth
          ? { dot: "bg-emerald-500", text: "OAuth connected", tone: "text-emerald-700 dark:text-emerald-400" }
          : { dot: "bg-emerald-500/75", text: "Enabled", tone: "text-muted-foreground" };

  return (
    <span className={`inline-flex shrink-0 items-center gap-1.5 text-xs ${cfg.tone}`}>
      <span className={`size-1.5 rounded-full ${cfg.dot}`} aria-hidden="true" />
      <span>{cfg.text}</span>
    </span>
  );
}

function customAuthSummary(server: PersonalMcpServer): string {
  if (server.oauth) return "OAuth";
  if (server.headers.length === 0) return "No auth";
  if (server.headers.length === 1 && server.headers[0]?.name.toLowerCase() === "authorization") {
    return "Bearer token";
  }
  return `${server.headers.length} encrypted ${server.headers.length === 1 ? "header" : "headers"}`;
}

function CustomIntegrationRow({
  server,
  probe,
  onProbeResult,
  onStartOAuth,
  onUpdated,
  onDeleted,
}: {
  server: PersonalMcpServer;
  probe?: PersonalMcpProbeResult;
  onProbeResult: (serverId: string, result: PersonalMcpProbeResult) => void;
  onStartOAuth: (server: PersonalMcpServer) => Promise<void>;
  onUpdated: (server: PersonalMcpServer) => void;
  onDeleted: (serverId: string) => void;
}) {
  const [toggling, setToggling] = useState(false);
  const [probing, setProbing] = useState(false);
  const [startingOAuth, setStartingOAuth] = useState(false);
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
          description: `${count} ${count === 1 ? "tool" : "tools"} discovered`,
        });
      } else {
        toast.error(`Connection test failed for ${server.name}`, {
          description: res.error || "Could not reach server",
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

  const triggerOAuth = async () => {
    setStartingOAuth(true);
    try {
      await onStartOAuth(server);
    } finally {
      setStartingOAuth(false);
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

  const needsOAuth = !server.oauth && (looksLikeAuthError(probe?.error) || server.headers.length === 0);
  const showOAuthButton = server.oauth || needsOAuth;
  const toolCount = probe?.ok ? probe.tools?.length : undefined;

  const metaParts = [
    customAuthSummary(server),
    toolCount !== undefined ? `${toolCount} ${toolCount === 1 ? "tool" : "tools"}` : null,
  ].filter(Boolean);

  return (
    <li className="py-3">
      <div className="flex items-start gap-3">
        <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-background text-muted-foreground">
          <Plug className="size-4" />
        </span>
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1.5">
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <span className="truncate text-sm font-medium text-foreground">{server.name}</span>
              <CustomServerStatus server={server} probe={probe} />
            </div>
            <div className="flex shrink-0 flex-wrap items-center gap-1.5">
              <label className="mr-1 inline-flex cursor-pointer items-center gap-1.5 text-xs text-muted-foreground">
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
                className="h-7 px-2.5 text-xs"
                disabled={probing || !server.enabled}
                onClick={() => void runProbe()}
              >
                {probing ? <Loader2 className="size-3 animate-spin" /> : <Wrench className="size-3" />}
                Test
              </Button>
              {showOAuthButton && (
                <Button
                  size="sm"
                  variant={looksLikeAuthError(probe?.error) ? "default" : "outline"}
                  className="h-7 px-2.5 text-xs"
                  disabled={startingOAuth}
                  onClick={() => void triggerOAuth()}
                >
                  {startingOAuth ? <Loader2 className="size-3 animate-spin" /> : <ExternalLink className="size-3" />}
                  {server.oauth ? "Reconnect" : "Connect OAuth"}
                </Button>
              )}
              <Button
                size="sm"
                variant="ghost"
                aria-label={`Delete ${server.name}`}
                className="h-7 px-2 text-xs text-destructive hover:text-destructive"
                onClick={() => setDeleteOpen(true)}
              >
                <Trash2 className="size-3" />
                Delete
              </Button>
            </div>
          </div>
          <p className="truncate font-mono text-xs text-muted-foreground" title={server.url}>
            {server.url}
          </p>
          <p className="text-xs text-muted-foreground/80">{metaParts.join(" · ")}</p>
          {probe && !probe.ok && probe.error && (
            <p role="alert" className="flex items-center gap-1.5 text-xs text-destructive">
              <AlertCircle className="size-3.5 shrink-0" /> {probe.error}
            </p>
          )}
        </div>
      </div>

      <AlertDialog open={deleteOpen} onOpenChange={setDeleteOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete {server.name}?</AlertDialogTitle>
            <AlertDialogDescription>
              Its tools will no longer be available in your chats, and its stored credentials will be removed.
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

const AUTH_OPTIONS: ReadonlyArray<{ value: CustomAuthMode; label: string; hint: string }> = [
  { value: "oauth", label: "Automatic OAuth", hint: "Sign in with the provider if supported" },
  { value: "bearer", label: "Bearer token", hint: "Personal access token or API key" },
  { value: "headers", label: "Custom headers", hint: "Encrypted key/value HTTP headers" },
  { value: "none", label: "No auth", hint: "Public endpoint with no credentials" },
];

function AddCustomIntegrationDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: (server: PersonalMcpServer, probe?: PersonalMcpProbeResult) => void;
}) {
  const [name, setName] = useState("");
  const [url, setUrl] = useState("");
  const [authMode, setAuthMode] = useState<CustomAuthMode>("oauth");
  const [bearerToken, setBearerToken] = useState("");
  const [headerRows, setHeaderRows] = useState<HeaderDraft[]>([{ key: "", value: "" }]);
  const [busy, setBusy] = useState(false);
  const [probing, setProbing] = useState(false);
  const [draftProbe, setDraftProbe] = useState<PersonalMcpProbeResult | null>(null);
  const [formError, setFormError] = useState<string | null>(null);

  // Step 2: OAuth one-time code completion when provider advertises OAuth
  const [authorizationUrl, setAuthorizationUrl] = useState<string | null>(null);
  const [completionCode, setCompletionCode] = useState("");

  const reset = () => {
    setName("");
    setUrl("");
    setAuthMode("oauth");
    setBearerToken("");
    setHeaderRows([{ key: "", value: "" }]);
    setBusy(false);
    setProbing(false);
    setDraftProbe(null);
    setFormError(null);
    setAuthorizationUrl(null);
    setCompletionCode("");
  };

  const handleClose = (nextOpen: boolean) => {
    if (!nextOpen) reset();
    onOpenChange(nextOpen);
  };

  const validateInputs = (): {
    normalizedUrl: string;
    trimmedName?: string;
    headers?: Record<string, string>;
  } | null => {
    const nameErr = validateServerName(name);
    if (nameErr) {
      setFormError(nameErr);
      return null;
    }
    const normalizedUrl = normalizeHttpUrl(url);
    if (!normalizedUrl) {
      setFormError("Enter a valid https:// or http:// server URL.");
      return null;
    }
    if (authMode === "bearer" && !bearerToken.trim()) {
      setFormError("Enter a bearer token.");
      return null;
    }
    if (authMode === "headers") {
      const headers = buildHeadersMap("headers", "", headerRows);
      if (!headers) {
        setFormError("Add at least one header name and value.");
        return null;
      }
      setFormError(null);
      return { normalizedUrl, trimmedName: name.trim() || undefined, headers };
    }
    setFormError(null);
    return {
      normalizedUrl,
      trimmedName: name.trim() || undefined,
      headers: buildHeadersMap(authMode, bearerToken, headerRows),
    };
  };

  const handleTestDraft = async () => {
    const validated = validateInputs();
    if (!validated) return;
    setProbing(true);
    setDraftProbe(null);
    try {
      const res = await probePersonalMcpDraft({
        name: validated.trimmedName,
        url: validated.normalizedUrl,
        headers: validated.headers,
      });
      setDraftProbe(res);
    } catch (e) {
      setDraftProbe({ ok: false, error: e instanceof Error ? e.message : String(e) });
    } finally {
      setProbing(false);
    }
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

    const validated = validateInputs();
    if (!validated) return;
    setBusy(true);
    try {
      if (authMode === "oauth") {
        const oauthStart = await startPersonalMcpOAuth({
          name: validated.trimmedName,
          url: validated.normalizedUrl,
        });
        if (oauthStart.authorizationUrl !== null) {
          setAuthorizationUrl(oauthStart.authorizationUrl);
          openExternal(oauthStart.authorizationUrl, { link: true });
          return;
        }
      }

      const { server, probe } = await createPersonalMcpServer({
        name: validated.trimmedName,
        url: validated.normalizedUrl,
        headers: validated.headers,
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
      <DialogContent className="flex max-h-[min(85dvh,42rem)] max-w-lg flex-col overflow-hidden">
        <DialogHeader>
          <DialogTitle>{authorizing ? "Finish signing in" : "Add custom integration"}</DialogTitle>
          <DialogDescription>
            {authorizing
              ? "Complete sign-in in your browser, then paste the one-time code shown on the page."
              : "Connect a personal MCP server by URL. Its tools will be available in your chats."}
          </DialogDescription>
        </DialogHeader>

        <div className="min-h-0 flex-1 space-y-4 overflow-y-auto py-1 pr-1">
          {!authorizing ? (
            <>
              <div className="space-y-1.5">
                <label htmlFor="custom-mcp-name" className="text-xs font-medium text-foreground">
                  Name <span className="font-normal text-muted-foreground">(optional)</span>
                </label>
                <Input
                  id="custom-mcp-name"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="my-linear"
                  autoComplete="off"
                />
                <p className="text-xs text-muted-foreground">
                  Lowercase letters, numbers, hyphens, or underscores. Leave blank to detect automatically.
                </p>
              </div>

              <div className="space-y-1.5">
                <label htmlFor="custom-mcp-url" className="text-xs font-medium text-foreground">
                  Server URL
                </label>
                <Input
                  id="custom-mcp-url"
                  type="url"
                  value={url}
                  onChange={(e) => {
                    setUrl(e.target.value);
                    setDraftProbe(null);
                  }}
                  placeholder="https://mcp.example.com/mcp"
                  autoComplete="off"
                />
              </div>

              <fieldset className="space-y-2">
                <legend className="text-xs font-medium text-foreground">Authentication</legend>
                <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                  {AUTH_OPTIONS.map((opt) => {
                    const selected = authMode === opt.value;
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        role="radio"
                        aria-checked={selected}
                        onClick={() => {
                          setAuthMode(opt.value);
                          setFormError(null);
                          setDraftProbe(null);
                        }}
                        className={`rounded-lg border px-3 py-2 text-left transition-colors ${
                          selected
                            ? "border-primary bg-primary/5 text-foreground"
                            : "border-border bg-card text-muted-foreground hover:border-foreground/30 hover:text-foreground"
                        }`}
                      >
                        <div className="text-xs font-medium text-foreground">{opt.label}</div>
                        <div className="mt-0.5 text-2xs text-muted-foreground">{opt.hint}</div>
                      </button>
                    );
                  })}
                </div>
              </fieldset>

              {authMode === "bearer" && (
                <div className="space-y-1.5">
                  <label htmlFor="custom-mcp-bearer" className="text-xs font-medium text-foreground">
                    Bearer token
                  </label>
                  <Input
                    id="custom-mcp-bearer"
                    type="password"
                    value={bearerToken}
                    onChange={(e) => {
                      setBearerToken(e.target.value);
                      setDraftProbe(null);
                    }}
                    placeholder="Paste your access token or API key"
                    autoComplete="off"
                  />
                  <p className="text-xs text-muted-foreground">
                    Sent as an Authorization header and encrypted at rest.
                  </p>
                </div>
              )}

              {authMode === "headers" && (
                <div className="space-y-2">
                  <div className="text-xs font-medium text-foreground">Custom headers</div>
                  <div className="space-y-2">
                    {headerRows.map((row, idx) => (
                      <div key={idx} className="flex items-center gap-2">
                        <Input
                          className="w-40"
                          aria-label={`Header name ${idx + 1}`}
                          placeholder="Header name"
                          value={row.key}
                          onChange={(e) => {
                            const val = e.target.value;
                            setHeaderRows((prev) => prev.map((r, j) => (j === idx ? { ...r, key: val } : r)));
                            setDraftProbe(null);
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
                            setDraftProbe(null);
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
                          <Trash2 className="size-3.5" />
                        </Button>
                      </div>
                    ))}
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => setHeaderRows((prev) => [...prev, { key: "", value: "" }])}
                    >
                      <Plus className="size-3.5" /> Add header
                    </Button>
                  </div>
                  <p className="text-xs text-muted-foreground">Header values are encrypted at rest and write-only.</p>
                </div>
              )}

              {draftProbe && (
                <div
                  role={draftProbe.ok ? "status" : "alert"}
                  className={`flex items-start gap-2 rounded-md border px-3 py-2 text-xs ${
                    draftProbe.ok
                      ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-800 dark:text-emerald-300"
                      : "border-destructive/35 bg-destructive/10 text-destructive"
                  }`}
                >
                  {draftProbe.ok ? (
                    <CheckCircle2 className="mt-0.5 size-3.5 shrink-0" />
                  ) : (
                    <AlertCircle className="mt-0.5 size-3.5 shrink-0" />
                  )}
                  <span>
                    {draftProbe.ok
                      ? `Connection succeeded · ${draftProbe.tools?.length ?? 0} ${
                          (draftProbe.tools?.length ?? 0) === 1 ? "tool" : "tools"
                        } found`
                      : draftProbe.error || "Connection test failed"}
                  </span>
                </div>
              )}
            </>
          ) : (
            <div className="space-y-3">
              <div className="flex items-center gap-2 rounded-md border border-border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
                <Shield className="size-4 shrink-0 text-primary" />
                <span>A sign-in window was opened in your browser.</span>
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => openExternal(authorizationUrl, { link: true })}
              >
                <ExternalLink className="size-3.5" /> Open sign-in page
              </Button>
              <div className="space-y-1.5">
                <label htmlFor="custom-mcp-oauth-code" className="text-xs font-medium text-foreground">
                  One-time code
                </label>
                <Input
                  id="custom-mcp-oauth-code"
                  value={completionCode}
                  onChange={(e) => setCompletionCode(e.target.value)}
                  placeholder="Paste code from browser"
                  autoComplete="off"
                />
              </div>
            </div>
          )}

          {formError && (
            <p role="alert" className="flex items-center gap-1.5 text-xs text-destructive">
              <AlertCircle className="size-3.5 shrink-0" /> {formError}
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
                {busy && <Loader2 className="size-3.5 animate-spin" />}
                Finish connecting
              </Button>
            </>
          ) : (
            <>
              {authMode !== "oauth" && (
                <Button
                  type="button"
                  variant="outline"
                  disabled={busy || probing || !url.trim()}
                  onClick={() => void handleTestDraft()}
                >
                  {probing && <Loader2 className="size-3.5 animate-spin" />}
                  Test connection
                </Button>
              )}
              <Button type="button" variant="ghost" disabled={busy} onClick={() => handleClose(false)}>
                Cancel
              </Button>
              <Button type="button" disabled={busy || !url.trim()} onClick={() => void handleSubmit()}>
                {busy && <Loader2 className="size-3.5 animate-spin" />}
                {authMode === "oauth" ? "Connect" : "Add integration"}
              </Button>
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function ReconnectOAuthDialog({
  target,
  onClose,
  onCompleted,
}: {
  target: { authorizationUrl: string; server: PersonalMcpServer } | null;
  onClose: () => void;
  onCompleted: (server: PersonalMcpServer, probe: PersonalMcpProbeResult) => void;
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
        // The newly authorized server is already saved; keep it even if cleanup fails.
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
            Sign in with the provider in your browser, then paste the one-time code shown on the page.
          </DialogDescription>
        </DialogHeader>
        <div className="min-h-0 flex-1 space-y-3 overflow-y-auto py-1 pr-1">
          {target && (
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => openExternal(target.authorizationUrl, { link: true })}
            >
              <ExternalLink className="size-3.5" /> Open sign-in page
            </Button>
          )}
          <div className="space-y-1.5">
            <label htmlFor="reconnect-mcp-oauth-code" className="text-xs font-medium text-foreground">
              One-time code
            </label>
            <Input
              id="reconnect-mcp-oauth-code"
              value={code}
              onChange={(e) => setCode(e.target.value)}
              placeholder="Paste code from browser"
              autoComplete="off"
            />
          </div>
          {error && (
            <p role="alert" className="flex items-center gap-1.5 text-xs text-destructive">
              <AlertCircle className="size-3.5 shrink-0" /> {error}
            </p>
          )}
        </div>
        <DialogFooter>
          <Button type="button" variant="ghost" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button type="button" disabled={busy || !code.trim()} onClick={() => void finish()}>
            {busy && <Loader2 className="size-3.5 animate-spin" />}
            Finish connecting
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function ConnectionsPage() {
  const { requiredMissingCount, connections, loaded } = useMemberConnections();
  const [refreshing, setRefreshing] = useState(false);
  const [query, setQuery] = useState("");
  const [customServers, setCustomServers] = useState<PersonalMcpServer[]>([]);
  const [customLoaded, setCustomLoaded] = useState(false);
  const [customError, setCustomError] = useState<string | null>(null);
  const [probes, setProbes] = useState<Record<string, PersonalMcpProbeResult>>({});
  const [addOpen, setAddOpen] = useState(false);
  const [oauthTarget, setOAuthTarget] = useState<{ authorizationUrl: string; server: PersonalMcpServer } | null>(null);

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

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return connections;
    return connections.filter((c) => `${c.label} ${c.integration} ${c.description ?? ""}`.toLowerCase().includes(q));
  }, [connections, query]);

  const filteredCustomServers = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return customServers;
    return customServers.filter((s) => `${s.name} ${s.url}`.toLowerCase().includes(q));
  }, [customServers, query]);

  const groups = useMemo(
    () =>
      [
        {
          label: "Required for your teams",
          items: filtered.filter((c) => isPersonalCapable(c) && c.required),
        },
        {
          label: "Optional personal integrations",
          items: filtered.filter((c) => isPersonalCapable(c) && !c.required),
        },
        {
          label: "Shared by your organization",
          items: filtered.filter((c) => !isPersonalCapable(c)),
        },
      ].filter((g) => g.items.length > 0),
    [filtered],
  );

  const handleStartRowOAuth = async (server: PersonalMcpServer) => {
    try {
      const res = await startPersonalMcpOAuth({ url: server.url });
      if (!res.authorizationUrl) {
        toast.info(`${server.name} does not advertise automatic OAuth sign-in.`);
        return;
      }
      setOAuthTarget({ authorizationUrl: res.authorizationUrl, server });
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

  const totalCount = connections.length + customServers.length;

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <PageHeader
        variant="work"
        title="Connections"
        actions={
          <div className="flex items-center gap-1.5">
            <Button size="sm" variant="outline" onClick={() => setAddOpen(true)}>
              <Plus className="size-3.5" /> Add custom integration
            </Button>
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
          </div>
        }
      />

      <div className="work-page-content space-y-2 pb-2">
        <p className="text-sm text-muted-foreground">
          Connect your accounts so assistants and apps can work with your tools.
        </p>
        {totalCount > 3 && (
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
          {effectiveMissingCount > 0 && (
            <div className="flex items-center gap-2 rounded-md border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-xs text-amber-800 dark:text-amber-300">
              <AlertCircle className="size-4 shrink-0" />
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
              icon={Plug}
              title="No team connections available yet"
              hint="Your organization administrator sets up team integrations, or you can add your own custom integration below."
            />
          ) : groups.length === 0 && filteredCustomServers.length === 0 && query.trim() !== "" ? (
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

          <section aria-label="Custom integrations" className="space-y-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <h2 className="text-sm font-semibold text-foreground">Custom integrations</h2>
                <p className="text-xs text-muted-foreground">
                  Personal MCP servers you connect by URL. Credentials are encrypted and only available to you.
                </p>
              </div>
              {customServers.length > 0 && (
                <Button size="sm" variant="ghost" className="h-7 px-2.5 text-xs" onClick={() => setAddOpen(true)}>
                  <Plus className="size-3.5" /> Add
                </Button>
              )}
            </div>

            {!customLoaded ? (
              <SkeletonRows rows={2} />
            ) : customError ? (
              <p role="alert" className="flex items-center gap-1.5 text-xs text-destructive">
                <AlertCircle className="size-3.5 shrink-0" /> {customError}
              </p>
            ) : customServers.length === 0 ? (
              <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-dashed border-border px-4 py-3">
                <p className="text-xs text-muted-foreground">
                  No custom integrations added yet. Connect a personal MCP endpoint with OAuth, a bearer token, or
                  custom headers.
                </p>
                <Button size="sm" variant="outline" onClick={() => setAddOpen(true)}>
                  <Plus className="size-3.5" /> Add custom integration
                </Button>
              </div>
            ) : filteredCustomServers.length === 0 ? (
              <p className="py-2 text-xs text-muted-foreground">No custom integrations match your search.</p>
            ) : (
              <ul className="divide-y divide-border border-y border-border">
                {filteredCustomServers.map((server) => (
                  <CustomIntegrationRow
                    key={server.id}
                    server={server}
                    probe={probes[server.id]}
                    onProbeResult={(id, res) => setProbes((prev) => ({ ...prev, [id]: res }))}
                    onStartOAuth={handleStartRowOAuth}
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
                    }}
                  />
                ))}
              </ul>
            )}
          </section>
        </div>
      </div>

      <AddCustomIntegrationDialog open={addOpen} onOpenChange={setAddOpen} onCreated={handleCustomCreated} />
      <ReconnectOAuthDialog
        target={oauthTarget}
        onClose={() => setOAuthTarget(null)}
        onCompleted={(server, probe) => {
          setProbes((prev) => ({ ...prev, [server.id]: probe }));
          void loadCustomServers();
        }}
      />
    </div>
  );
}
