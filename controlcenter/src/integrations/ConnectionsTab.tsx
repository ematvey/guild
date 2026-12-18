import { useEffect, useState } from "react";
import {
  ArrowDown,
  ArrowUp,
  Bot,
  Check,
  ChevronDown,
  ChevronRight,
  Copy,
  Info,
  KeyRound,
  Plus,
  Trash2,
  UserCheck,
} from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { Field } from "../../../client/src/views/settings/components/field";
import {
  defaultMemberRole,
  defaultSharedRole,
  deleteSharedConnection,
  getDefaultMemberAuthMethod,
  getMemberAuthCapabilityLabel,
  getSupportedMemberAuthModes,
  isMemberAuthAllowed,
  MEMBER_AUTH_GUIDANCE,
  reorderSharedConnections,
  toMemberAuthInput,
  upsertIntegration,
  upsertSharedConnection,
  type AudienceMode,
  type IntegrationRow,
  type MemberAuthMethod,
  type OrgTeamRow,
  type SharedConnectionRow,
  type ToolCeiling,
} from "./gateway-api";

export function CapabilityBadge({ label, compact = false }: { label: string; compact?: boolean }) {
  const lower = label.toLowerCase();
  const tone =
    lower.includes("app-less") || lower.includes("dcr")
      ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400"
      : lower.includes("oauth app") || lower.includes("static")
        ? "border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-400"
        : lower.includes("personal") || lower.includes("token")
          ? "border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-400"
          : "border-border bg-muted/70 text-muted-foreground";
  return (
    <Badge
      variant="outline"
      className={`shrink-0 font-medium ${compact ? "px-1.5 py-0 text-[10px] leading-4" : "text-[11px]"} ${tone}`}
    >
      {label}
    </Badge>
  );
}

const MEMBER_AUTH_METHOD_OPTIONS: readonly {
  id: MemberAuthMethod;
  title: string;
  desc: string;
}[] = [
  {
    id: "oauth_dcr",
    title: "Automatic OAuth (DCR)",
    desc: "App-less OAuth, zero app setup",
  },
  {
    id: "oauth_static",
    title: "OAuth App (Static)",
    desc: "Client ID & Secret from provider app",
  },
  {
    id: "personal_token",
    title: "Personal API token",
    desc: "Member pastes own API key / token",
  },
];

export function CopyableCode({ value, label }: { value: string; label?: string }) {
  const [copied, setCopied] = useState(false);

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      toast.success(label ? `Copied ${label}` : "Copied to clipboard");
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      toast.error("Could not copy to clipboard");
    }
  };

  return (
    <span className="inline-flex max-w-full items-center gap-1 rounded border border-border bg-muted/60 px-2 py-0.5 font-mono text-xs text-foreground">
      <span className="truncate">{value}</span>
      <button
        type="button"
        onClick={() => void copy()}
        title={label ? `Copy ${label}` : "Copy"}
        aria-label={label ? `Copy ${label}` : `Copy ${value}`}
        className="shrink-0 rounded p-0.5 text-muted-foreground transition-colors hover:bg-background hover:text-foreground"
      >
        {copied ? <Check className="size-3 text-emerald-600" /> : <Copy className="size-3" />}
      </button>
    </span>
  );
}

export function parseRolesInput(raw: string): string[] {
  return raw
    .split(",")
    .map((s) => s.trim())
    .filter(Boolean);
}

export function hasTeamInRolesInput(raw: string, teamName: string): boolean {
  const target = teamName.trim().toLowerCase();
  if (!target) return false;
  return parseRolesInput(raw).some((entry) => entry.toLowerCase() === target);
}

export function toggleTeamInRolesInput(raw: string, teamName: string): string {
  const cleanTeam = teamName.trim();
  if (!cleanTeam) return raw;
  const target = cleanTeam.toLowerCase();
  const entries = parseRolesInput(raw);
  if (entries.some((entry) => entry.toLowerCase() === target)) {
    return entries.filter((entry) => entry.toLowerCase() !== target).join(", ");
  }
  return [...entries, cleanTeam].join(", ");
}

export function AllowedRolesEditor({
  defaultRole,
  defaultRoleLabel,
  value,
  onChange,
  teams,
}: {
  defaultRole: string;
  defaultRoleLabel: string;
  value: string;
  onChange: (next: string) => void;
  teams: OrgTeamRow[];
}) {
  return (
    <div className="space-y-2.5 rounded-md border border-border bg-muted/30 p-3">
      <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
        <span>Default identity provider role:</span>
        <CopyableCode value={defaultRole} label={defaultRoleLabel} />
      </div>
      {teams.length > 0 && (
        <div className="space-y-1.5">
          <div className="text-xs font-medium text-muted-foreground">Guild teams</div>
          <div className="flex flex-wrap gap-1.5">
            {teams.map((t) => {
              const selected = hasTeamInRolesInput(value, t.name);
              return (
                <button
                  key={t.id}
                  type="button"
                  aria-pressed={selected}
                  onClick={() => onChange(toggleTeamInRolesInput(value, t.name))}
                  className={`inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs transition-colors ${
                    selected
                      ? "border-foreground bg-foreground text-background"
                      : "border-border bg-background text-foreground hover:bg-accent"
                  }`}
                >
                  {selected ? <Check className="size-3" /> : <Plus className="size-3 text-muted-foreground" />}
                  <span>{t.name}</span>
                </button>
              );
            })}
          </div>
        </div>
      )}
      <Field
        label="Allowed roles or Guild teams (optional)"
        hint="Comma-separated IdP roles or Guild team names. Leave empty to use the default IdP role above."
      >
        <Input
          value={value}
          onChange={(e) => onChange(e.target.value)}
          placeholder={defaultRole}
          className="font-mono text-xs"
        />
      </Field>
    </div>
  );
}

function audienceLabel(mode: AudienceMode): string {
  if (mode === "org") return "Everyone in org";
  if (mode === "admins") return "Admins only";
  return "Roles & Guild teams";
}

function SharedConnectionCard({
  slug,
  rolePrefix,
  teams,
  conn,
  index,
  total,
  reordering,
  onMove,
  onChanged,
}: {
  slug: string;
  rolePrefix: string;
  teams: OrgTeamRow[];
  conn: SharedConnectionRow;
  index: number;
  total: number;
  reordering: boolean;
  onMove: (delta: -1 | 1) => Promise<void>;
  onChanged: () => Promise<void>;
}) {
  const [expanded, setExpanded] = useState(false);
  const [label, setLabel] = useState(conn.label);
  const [enabled, setEnabled] = useState(conn.enabled);
  const [ceiling, setCeiling] = useState<ToolCeiling>(conn.ceiling);
  const [audienceMode, setAudienceMode] = useState<AudienceMode>(conn.audience_mode);
  const [rolesText, setRolesText] = useState((conn.allowed_roles ?? []).join(", "));
  const [allowAutonomous, setAllowAutonomous] = useState(conn.allow_autonomous);
  const [urlOverride, setUrlOverride] = useState(conn.url_override ?? "");
  const [headerName, setHeaderName] = useState("Authorization");
  const [headerValue, setHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);

  useEffect(() => {
    // Only resync local form inputs when the card is collapsed so live WebSocket
    // pushes from other admins update headers/order/badges without clobbering
    // unsaved edits inside an expanded shared-connection editor.
    if (expanded) return;
    setLabel(conn.label);
    setEnabled(conn.enabled);
    setCeiling(conn.ceiling);
    setAudienceMode(conn.audience_mode);
    setRolesText((conn.allowed_roles ?? []).join(", "));
    setAllowAutonomous(conn.allow_autonomous);
    setUrlOverride(conn.url_override ?? "");
  }, [conn, expanded]);

  const defRole = defaultSharedRole(rolePrefix, slug, conn.name);

  const save = async () => {
    setSaving(true);
    try {
      const secrets: Record<string, string> = {};
      if (headerName.trim() && headerValue.trim()) {
        secrets[headerName.trim()] = headerValue.trim();
      }
      await upsertSharedConnection(slug, conn.name, {
        label: label.trim() || conn.name,
        priority: conn.priority,
        enabled,
        url_override: urlOverride.trim(),
        ceiling,
        audience_mode: audienceMode,
        allowed_roles: audienceMode === "roles" ? parseRolesInput(rolesText) : [],
        allow_autonomous: allowAutonomous,
        tool_overrides: conn.tool_overrides ?? {},
        config: conn.config ?? {},
        secrets: Object.keys(secrets).length > 0 ? secrets : undefined,
      });
      setHeaderValue("");
      toast.success(`Saved shared connection "${conn.name}"`);
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  const remove = async () => {
    if (!window.confirm(`Delete shared connection "${conn.label || conn.name}" (${conn.name})?`)) return;
    setDeleting(true);
    try {
      await deleteSharedConnection(slug, conn.name);
      toast.success(`Deleted shared connection "${conn.name}"`);
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setDeleting(false);
    }
  };

  const effRoles = conn.effective_roles?.length ? conn.effective_roles : [defRole];

  return (
    <div className="rounded-lg border border-border bg-card">
      <div className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5">
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          className="flex min-w-0 flex-1 items-center gap-2.5 text-left"
        >
          {expanded ? (
            <ChevronDown className="size-4 shrink-0 text-muted-foreground" />
          ) : (
            <ChevronRight className="size-4 shrink-0 text-muted-foreground" />
          )}
          <Badge variant="outline" className="shrink-0 font-mono text-[11px]">
            #{index + 1}
          </Badge>
          <span className="truncate text-sm font-medium text-foreground">{conn.label || conn.name}</span>
          <code className="shrink-0 rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
            {conn.name}
          </code>
          {!conn.enabled && (
            <Badge variant="outline" className="text-[11px] text-muted-foreground">
              Disabled
            </Badge>
          )}
          <Badge variant="secondary" className="text-[11px]">
            {conn.ceiling}
          </Badge>
          <span className="hidden truncate text-xs text-muted-foreground sm:inline">
            {conn.audience_mode === "roles" ? effRoles.join(", ") : audienceLabel(conn.audience_mode)}
          </span>
          {conn.allow_autonomous && (
            <Badge variant="outline" className="gap-1 text-[11px]">
              <Bot className="size-3" /> Autonomous
            </Badge>
          )}
        </button>

        <div className="flex shrink-0 items-center gap-1">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-7"
            disabled={reordering || index === 0}
            title="Move up (higher priority)"
            aria-label={`Move ${conn.name} up`}
            onClick={() => void onMove(-1)}
          >
            <ArrowUp className="size-3.5" />
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-7"
            disabled={reordering || index === total - 1}
            title="Move down (lower priority)"
            aria-label={`Move ${conn.name} down`}
            onClick={() => void onMove(1)}
          >
            <ArrowDown className="size-3.5" />
          </Button>
        </div>
      </div>

      {expanded && (
        <div className="space-y-4 border-t border-border px-4 py-4">
          <div className="grid gap-4 sm:grid-cols-3">
            <Field label="Connection slug">
              <Input value={conn.name} disabled className="font-mono text-xs" />
            </Field>
            <Field label="Display label">
              <Input value={label} onChange={(e) => setLabel(e.target.value)} />
            </Field>
            <Field label="Tool ceiling">
              <Select value={ceiling} onValueChange={(v) => setCeiling(v as ToolCeiling)}>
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
          </div>

          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Access (roles & teams)">
              <Select value={audienceMode} onValueChange={(v) => setAudienceMode(v as AudienceMode)}>
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="org">Everyone in org</SelectItem>
                  <SelectItem value="roles">Roles &amp; Guild teams</SelectItem>
                  <SelectItem value="admins">Admins only</SelectItem>
                </SelectContent>
              </Select>
            </Field>

            <div className="flex flex-col justify-end gap-2 pb-1">
              <label className="flex items-center gap-2 text-xs font-medium text-foreground">
                <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
                <span>Connection enabled</span>
              </label>
              <label className="flex items-center gap-2 text-xs text-foreground">
                <input
                  type="checkbox"
                  checked={allowAutonomous}
                  onChange={(e) => setAllowAutonomous(e.target.checked)}
                />
                <span>Allow autonomous agents / routines (no user identity)</span>
              </label>
            </div>
          </div>

          {audienceMode === "roles" && (
            <AllowedRolesEditor
              defaultRole={defRole}
              defaultRoleLabel="default identity provider role"
              value={rolesText}
              onChange={setRolesText}
              teams={teams}
            />
          )}

          <div className="space-y-3 rounded-md border border-border bg-background/60 p-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="flex items-center gap-1.5 text-xs font-medium text-foreground">
                <KeyRound className="size-3.5 text-muted-foreground" /> Shared credentials (write-only)
              </span>
              {conn.secret_keys && conn.secret_keys.length > 0 && (
                <span className="text-xs text-muted-foreground">
                  Stored: <code className="font-mono text-foreground">{conn.secret_keys.join(", ")}</code>
                </span>
              )}
            </div>
            <div className="grid gap-3 sm:grid-cols-2">
              <Field label="Header name">
                <Input value={headerName} onChange={(e) => setHeaderName(e.target.value)} placeholder="Authorization" />
              </Field>
              <Field label="Header value" hint="Leave blank to keep stored credentials.">
                <Input
                  type="password"
                  value={headerValue}
                  onChange={(e) => setHeaderValue(e.target.value)}
                  placeholder="Bearer …"
                />
              </Field>
            </div>
          </div>

          <details className="rounded-md border border-border bg-muted/20 px-3.5 py-2.5 text-xs">
            <summary className="cursor-pointer select-none font-medium text-muted-foreground hover:text-foreground">
              Advanced: Upstream URL override{urlOverride.trim() ? " (configured)" : ""}
            </summary>
            <div className="mt-3">
              <Field
                label="Upstream MCP URL override"
                hint="Optional. Overrides the integration's default MCP URL for this shared connection only."
              >
                <Input
                  value={urlOverride}
                  onChange={(e) => setUrlOverride(e.target.value)}
                  placeholder="https://mcp.example.com/mcp"
                />
              </Field>
            </div>
          </details>

          <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
            <Button type="button" size="sm" onClick={() => void save()} disabled={saving}>
              {saving ? "Saving…" : "Save connection"}
            </Button>
            <Button
              type="button"
              size="sm"
              variant="ghost"
              className="text-destructive hover:text-destructive"
              onClick={() => void remove()}
              disabled={deleting}
            >
              <Trash2 className="size-3.5" /> {deleting ? "Deleting…" : "Delete"}
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}

function AddSharedConnectionForm({
  slug,
  rolePrefix,
  teams,
  existingNames,
  onCancel,
  onCreated,
}: {
  slug: string;
  rolePrefix: string;
  teams: OrgTeamRow[];
  existingNames: string[];
  onCancel: () => void;
  onCreated: () => Promise<void>;
}) {
  const defaultName = existingNames.includes("default") ? "" : "default";
  const [name, setName] = useState(defaultName);
  const [label, setLabel] = useState(defaultName ? "Default" : "");
  const [enabled, setEnabled] = useState(true);
  const [ceiling, setCeiling] = useState<ToolCeiling>("read");
  const [audienceMode, setAudienceMode] = useState<AudienceMode>("roles");
  const [rolesText, setRolesText] = useState("");
  const [allowAutonomous, setAllowAutonomous] = useState(false);
  const [urlOverride, setUrlOverride] = useState("");
  const [headerName, setHeaderName] = useState("Authorization");
  const [headerValue, setHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);

  const cleanName = name.trim().toLowerCase();
  const defRole = defaultSharedRole(rolePrefix, slug, cleanName || "default");

  const create = async () => {
    if (!cleanName) {
      toast.error("Connection slug is required (e.g. default, basic, extended)");
      return;
    }
    setSaving(true);
    try {
      const secrets: Record<string, string> = {};
      if (headerName.trim() && headerValue.trim()) {
        secrets[headerName.trim()] = headerValue.trim();
      }
      await upsertSharedConnection(slug, cleanName, {
        label: label.trim() || cleanName,
        enabled,
        url_override: urlOverride.trim(),
        ceiling,
        audience_mode: audienceMode,
        allowed_roles: audienceMode === "roles" ? parseRolesInput(rolesText) : [],
        allow_autonomous: allowAutonomous,
        secrets: Object.keys(secrets).length > 0 ? secrets : undefined,
      });
      toast.success(`Added shared connection "${cleanName}"`);
      await onCreated();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="space-y-4 rounded-lg border border-primary/40 bg-card p-4">
      <div className="flex items-center justify-between gap-2">
        <h4 className="text-sm font-medium text-foreground">New shared connection</h4>
        <Button type="button" variant="ghost" size="sm" onClick={onCancel}>
          Cancel
        </Button>
      </div>

      <div className="grid gap-4 sm:grid-cols-3">
        <Field label="Connection slug" hint="Lowercase slug (e.g. default, basic, extended).">
          <Input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="extended"
            className="font-mono text-xs"
          />
        </Field>
        <Field label="Display label">
          <Input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="Extended" />
        </Field>
        <Field label="Tool ceiling">
          <Select value={ceiling} onValueChange={(v) => setCeiling(v as ToolCeiling)}>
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
      </div>

      <div className="grid gap-4 sm:grid-cols-2">
        <Field label="Access (roles & teams)">
          <Select value={audienceMode} onValueChange={(v) => setAudienceMode(v as AudienceMode)}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="org">Everyone in org</SelectItem>
              <SelectItem value="roles">Roles &amp; Guild teams</SelectItem>
              <SelectItem value="admins">Admins only</SelectItem>
            </SelectContent>
          </Select>
        </Field>

        <div className="flex flex-col justify-end gap-2 pb-1">
          <label className="flex items-center gap-2 text-xs font-medium text-foreground">
            <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
            <span>Enabled immediately</span>
          </label>
          <label className="flex items-center gap-2 text-xs text-foreground">
            <input type="checkbox" checked={allowAutonomous} onChange={(e) => setAllowAutonomous(e.target.checked)} />
            <span>Allow autonomous agents / routines (no user identity)</span>
          </label>
        </div>
      </div>

      {audienceMode === "roles" && (
        <AllowedRolesEditor
          defaultRole={defRole}
          defaultRoleLabel="default identity provider role"
          value={rolesText}
          onChange={setRolesText}
          teams={teams}
        />
      )}

      <div className="grid gap-3 rounded-md border border-border bg-background/60 p-3.5 sm:grid-cols-2">
        <Field label="Credential header name">
          <Input value={headerName} onChange={(e) => setHeaderName(e.target.value)} placeholder="Authorization" />
        </Field>
        <Field label="Credential header value (write-only)">
          <Input
            type="password"
            value={headerValue}
            onChange={(e) => setHeaderValue(e.target.value)}
            placeholder="Bearer …"
          />
        </Field>
      </div>

      <details className="rounded-md border border-border bg-muted/20 px-3.5 py-2.5 text-xs">
        <summary className="cursor-pointer select-none font-medium text-muted-foreground hover:text-foreground">
          Advanced: Upstream URL override
        </summary>
        <div className="mt-3">
          <Field label="Upstream MCP URL override">
            <Input
              value={urlOverride}
              onChange={(e) => setUrlOverride(e.target.value)}
              placeholder="https://mcp.example.com/mcp"
            />
          </Field>
        </div>
      </details>

      <div className="flex items-center gap-2">
        <Button type="button" size="sm" onClick={() => void create()} disabled={saving}>
          {saving ? "Adding…" : "Add shared connection"}
        </Button>
        <Button type="button" size="sm" variant="ghost" onClick={onCancel} disabled={saving}>
          Cancel
        </Button>
      </div>
    </div>
  );
}

export function ConnectionsTab({
  row,
  rolePrefix,
  teams,
  onChanged,
}: {
  row: IntegrationRow;
  rolePrefix: string;
  teams: OrgTeamRow[];
  onChanged: () => Promise<void>;
}) {
  // Base integration settings
  const [label, setLabel] = useState(row.label);
  const [url, setUrl] = useState(row.url);
  const [baseDirty, setBaseDirty] = useState(false);
  const [savingBase, setSavingBase] = useState(false);

  // Shared connections
  const [addingShared, setAddingShared] = useState(false);
  const [reordering, setReordering] = useState(false);

  // Member Auth settings
  const ma = row.member_auth;
  const memberAuthAllowed = isMemberAuthAllowed(row);
  const supportedModes = getSupportedMemberAuthModes(row);
  const hasModeRestriction = Boolean(row.supported_member_auth_modes && row.supported_member_auth_modes.length > 0);
  const unsupportedSavedMethod =
    memberAuthAllowed && hasModeRestriction && ma?.enabled && ma?.method && !supportedModes.includes(ma.method)
      ? ma.method
      : null;
  const selectableModes: MemberAuthMethod[] = unsupportedSavedMethod
    ? [...supportedModes, unsupportedSavedMethod]
    : supportedModes;
  const resolveInitialMethod = (target: IntegrationRow): MemberAuthMethod => {
    const nextMa = target.member_auth;
    const modes = getSupportedMemberAuthModes(target);
    if (nextMa?.enabled && nextMa.method) return nextMa.method;
    if (nextMa?.method && modes.includes(nextMa.method)) return nextMa.method;
    return modes[0] ?? getDefaultMemberAuthMethod(target);
  };

  const [maEnabled, setMaEnabled] = useState(memberAuthAllowed && Boolean(ma?.enabled));
  const [maMethod, setMaMethod] = useState<MemberAuthMethod>(() => resolveInitialMethod(row));
  const [maCeiling, setMaCeiling] = useState<ToolCeiling>(ma?.ceiling ?? "write");
  const [maAudienceMode, setMaAudienceMode] = useState<AudienceMode>(ma?.audience_mode ?? "org");
  const [maRolesText, setMaRolesText] = useState((ma?.allowed_roles ?? []).join(", "));
  const [maRequiredTeams, setMaRequiredTeams] = useState<string[]>(ma?.required_teams ?? []);
  const [maUrlOverride, setMaUrlOverride] = useState(ma?.url_override ?? "");
  const [maTokenHeader, setMaTokenHeader] = useState(ma?.token_header ?? "");
  const [maTokenPrefix, setMaTokenPrefix] = useState(ma?.token_prefix ?? "");
  const [oauthClientId, setOauthClientId] = useState(ma?.oauth_config?.client_id ?? "");
  const [oauthClientSecret, setOauthClientSecret] = useState("");
  const [oauthScopes, setOauthScopes] = useState((ma?.oauth_config?.scopes ?? []).join(" "));
  const [oauthAuthUrl, setOauthAuthUrl] = useState(ma?.oauth_config?.authorization_url ?? "");
  const [oauthTokenUrl, setOauthTokenUrl] = useState(ma?.oauth_config?.token_url ?? "");
  const [memberDirty, setMemberDirty] = useState(false);
  const [savingMember, setSavingMember] = useState(false);

  useEffect(() => {
    setLabel(row.label);
    setUrl(row.url);
    setBaseDirty(false);
    const nextMa = row.member_auth;
    const allowed = isMemberAuthAllowed(row);
    const modes = getSupportedMemberAuthModes(row);
    setMaEnabled(allowed && Boolean(nextMa?.enabled));
    setMaMethod(
      nextMa?.enabled && nextMa.method
        ? nextMa.method
        : nextMa?.method && modes.includes(nextMa.method)
          ? nextMa.method
          : (modes[0] ?? getDefaultMemberAuthMethod(row)),
    );
    setMaCeiling(nextMa?.ceiling ?? "write");
    setMaAudienceMode(nextMa?.audience_mode ?? "org");
    setMaRolesText((nextMa?.allowed_roles ?? []).join(", "));
    setMaRequiredTeams(nextMa?.required_teams ?? []);
    setMaUrlOverride(nextMa?.url_override ?? "");
    setMaTokenHeader(nextMa?.token_header ?? "");
    setMaTokenPrefix(nextMa?.token_prefix ?? "");
    setOauthClientId(nextMa?.oauth_config?.client_id ?? "");
    setOauthScopes((nextMa?.oauth_config?.scopes ?? []).join(" "));
    setOauthAuthUrl(nextMa?.oauth_config?.authorization_url ?? "");
    setOauthTokenUrl(nextMa?.oauth_config?.token_url ?? "");
    setOauthClientSecret("");
    setMemberDirty(false);
  }, [row.name]);

  useEffect(() => {
    if (!baseDirty) {
      setLabel(row.label);
      setUrl(row.url);
    }
  }, [row.label, row.url, baseDirty]);

  useEffect(() => {
    if (memberDirty) return;
    const nextMa = row.member_auth;
    const allowed = isMemberAuthAllowed(row);
    const modes = getSupportedMemberAuthModes(row);
    setMaEnabled(allowed && Boolean(nextMa?.enabled));
    setMaMethod(
      nextMa?.enabled && nextMa.method
        ? nextMa.method
        : nextMa?.method && modes.includes(nextMa.method)
          ? nextMa.method
          : (modes[0] ?? getDefaultMemberAuthMethod(row)),
    );
    setMaCeiling(nextMa?.ceiling ?? "write");
    setMaAudienceMode(nextMa?.audience_mode ?? "org");
    setMaRolesText((nextMa?.allowed_roles ?? []).join(", "));
    setMaRequiredTeams(nextMa?.required_teams ?? []);
    setMaUrlOverride(nextMa?.url_override ?? "");
    setMaTokenHeader(nextMa?.token_header ?? "");
    setMaTokenPrefix(nextMa?.token_prefix ?? "");
    setOauthClientId(nextMa?.oauth_config?.client_id ?? "");
    setOauthScopes((nextMa?.oauth_config?.scopes ?? []).join(" "));
    setOauthAuthUrl(nextMa?.oauth_config?.authorization_url ?? "");
    setOauthTokenUrl(nextMa?.oauth_config?.token_url ?? "");
  }, [row, memberDirty]);

  const sharedConnections = row.shared_connections ?? [];
  const callbackUrl = `${window.location.origin}/oauth/mcp/callback`;
  const memberDefRole = defaultMemberRole(rolePrefix, row.name);
  const hasStoredClientSecret = Boolean(ma?.secret_keys?.includes("oauth_client_secret"));

  const saveBase = async () => {
    if (!url.trim()) {
      toast.error("Default upstream MCP URL is required");
      return;
    }
    setSavingBase(true);
    try {
      await upsertIntegration(row.name, {
        kind: row.kind,
        label: label.trim() || row.name,
        url: url.trim(),
        enabled: row.enabled,
        mode: row.mode,
        config: row.config,
        tool_curation: row.tool_curation ?? {},
        member_auth: memberAuthAllowed
          ? toMemberAuthInput(row.member_auth)
          : { ...toMemberAuthInput(row.member_auth), enabled: false },
      });
      setBaseDirty(false);
      toast.success("Integration settings saved");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingBase(false);
    }
  };

  const moveShared = async (index: number, delta: -1 | 1) => {
    const target = index + delta;
    if (target < 0 || target >= sharedConnections.length) return;
    const order = sharedConnections.map((c) => c.name);
    const [moved] = order.splice(index, 1);
    order.splice(target, 0, moved);
    setReordering(true);
    try {
      await reorderSharedConnections(row.name, order);
      toast.success("Updated connection priority order");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setReordering(false);
    }
  };

  const toggleRequiredTeam = (teamName: string, checked: boolean) => {
    setMemberDirty(true);
    setMaRequiredTeams((prev) => {
      if (checked) return prev.includes(teamName) ? prev : [...prev, teamName].sort();
      return prev.filter((t) => t !== teamName);
    });
  };

  const saveMemberAuth = async () => {
    setSavingMember(true);
    try {
      const secrets: Record<string, string> = {};
      if (oauthClientSecret.trim()) {
        secrets.oauth_client_secret = oauthClientSecret.trim();
      }
      const nextMode = maEnabled && sharedConnections.length > 0 ? "both" : maEnabled ? "per_user_oauth" : "shared";
      await upsertIntegration(row.name, {
        kind: row.kind,
        label: row.label,
        url: row.url,
        enabled: row.enabled,
        mode: nextMode,
        config: row.config,
        tool_curation: row.tool_curation ?? {},
        member_auth: {
          enabled: maEnabled,
          method: maMethod,
          url_override: maUrlOverride.trim(),
          ceiling: maCeiling,
          audience_mode: maAudienceMode,
          allowed_roles: maAudienceMode === "roles" ? parseRolesInput(maRolesText) : [],
          required_teams: maRequiredTeams,
          token_header: maMethod === "personal_token" ? maTokenHeader.trim() || undefined : undefined,
          token_prefix:
            maMethod === "personal_token" && (maTokenHeader.trim() !== "" || maTokenPrefix !== "")
              ? maTokenPrefix
              : undefined,
          oauth_config:
            maMethod === "personal_token"
              ? {}
              : {
                  client_id: oauthClientId.trim() || undefined,
                  scopes: oauthScopes.trim() ? oauthScopes.trim().split(/\s+/) : undefined,
                  authorization_url: oauthAuthUrl.trim() || undefined,
                  token_url: oauthTokenUrl.trim() || undefined,
                  static_oauth_required: maMethod === "oauth_static",
                },
          secrets: Object.keys(secrets).length > 0 ? secrets : undefined,
        },
      });
      setOauthClientSecret("");
      setMemberDirty(false);
      toast.success("Member Auth settings saved");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingMember(false);
    }
  };

  const oauthFields = (
    <div className="grid gap-3 sm:grid-cols-2">
      <Field label="Client ID">
        <Input
          value={oauthClientId}
          onChange={(e) => {
            setMemberDirty(true);
            setOauthClientId(e.target.value);
          }}
        />
      </Field>
      <Field label="Client Secret (write-only)">
        <Input
          type="password"
          value={oauthClientSecret}
          onChange={(e) => {
            setMemberDirty(true);
            setOauthClientSecret(e.target.value);
          }}
          placeholder={hasStoredClientSecret ? "•••••• (stored)" : ""}
        />
      </Field>
      <Field label="Scopes (space-separated)">
        <Input
          value={oauthScopes}
          onChange={(e) => {
            setMemberDirty(true);
            setOauthScopes(e.target.value);
          }}
          placeholder="read write"
        />
      </Field>
      <Field label="Authorization URL override">
        <Input
          value={oauthAuthUrl}
          onChange={(e) => {
            setMemberDirty(true);
            setOauthAuthUrl(e.target.value);
          }}
          placeholder="Optional"
        />
      </Field>
      <div className="sm:col-span-2">
        <Field label="Token URL override">
          <Input
            value={oauthTokenUrl}
            onChange={(e) => {
              setMemberDirty(true);
              setOauthTokenUrl(e.target.value);
            }}
            placeholder="Optional"
          />
        </Field>
      </div>
    </div>
  );

  return (
    <div className="space-y-8">
      {/* 1. Integration base fields */}
      <section className="space-y-4 rounded-lg border border-border bg-card p-4">
        <div>
          <h2 className="text-sm font-semibold text-foreground">Endpoint &amp; identity</h2>
          <p className="text-xs text-muted-foreground">
            Default upstream MCP URL shared by connections unless overridden individually.
          </p>
        </div>
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Display label">
            <Input
              value={label}
              onChange={(e) => {
                setBaseDirty(true);
                setLabel(e.target.value);
              }}
            />
          </Field>
          <Field label="Default upstream MCP URL">
            <Input
              value={url}
              onChange={(e) => {
                setBaseDirty(true);
                setUrl(e.target.value);
              }}
              placeholder="https://mcp.example.com/mcp"
            />
          </Field>
        </div>
        <Button type="button" size="sm" onClick={() => void saveBase()} disabled={savingBase}>
          {savingBase ? "Saving…" : "Save endpoint"}
        </Button>
      </section>

      {/* 2. Shared connections */}
      <section className="space-y-3">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <h2 className="text-sm font-semibold text-foreground">
              Shared connections (priority order — highest wins)
            </h2>
            <p className="text-xs text-muted-foreground">
              Org-managed credentials gated by IdP roles or Guild teams. When a member qualifies for multiple shared
              tiers, the highest-ranked connection is tried first.
            </p>
          </div>
          {!addingShared && (
            <Button type="button" size="sm" variant="outline" onClick={() => setAddingShared(true)}>
              <Plus className="size-3.5" /> Add shared connection
            </Button>
          )}
        </div>

        {addingShared && (
          <AddSharedConnectionForm
            slug={row.name}
            rolePrefix={rolePrefix}
            teams={teams}
            existingNames={sharedConnections.map((c) => c.name)}
            onCancel={() => setAddingShared(false)}
            onCreated={async () => {
              setAddingShared(false);
              await onChanged();
            }}
          />
        )}

        {sharedConnections.length === 0 && !addingShared ? (
          <div className="rounded-lg border border-dashed border-border bg-muted/20 px-4 py-6 text-center text-xs text-muted-foreground">
            No shared connections configured. Add one if teams or autonomous routines should access this integration
            through org-managed credentials.
          </div>
        ) : (
          <div className="space-y-2">
            {sharedConnections.map((conn, idx) => (
              <SharedConnectionCard
                key={conn.name}
                slug={row.name}
                rolePrefix={rolePrefix}
                teams={teams}
                conn={conn}
                index={idx}
                total={sharedConnections.length}
                reordering={reordering}
                onMove={(delta) => moveShared(idx, delta)}
                onChanged={onChanged}
              />
            ))}
          </div>
        )}
      </section>

      {/* 3. Member Auth */}
      {!memberAuthAllowed ? (
        <section className="space-y-2 rounded-lg border border-border bg-muted/20 p-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
              <UserCheck className="size-4 text-muted-foreground" /> Member connections
            </h2>
            <CapabilityBadge label="Shared only" />
          </div>
          <p className="flex items-start gap-2 text-xs text-muted-foreground">
            <Info className="mt-0.5 size-3.5 shrink-0" />
            <span>
              Shared organization integration — personal member connections are not supported for this integration.
            </span>
          </p>
        </section>
      ) : (
        <section className="space-y-4 rounded-lg border border-border bg-card p-4">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="space-y-0.5">
              <div className="flex flex-wrap items-center gap-2">
                <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
                  <UserCheck className="size-4 text-muted-foreground" /> Members can connect their own account
                </h2>
                <CapabilityBadge label={getMemberAuthCapabilityLabel(row, maMethod)} />
              </div>
              <p className="text-xs text-muted-foreground">
                When enabled and connected, a member&apos;s personal connection always takes Priority #1 above shared
                connections.
              </p>
            </div>

            <button
              type="button"
              role="switch"
              aria-checked={maEnabled}
              aria-label="Enable Member Auth"
              onClick={() => {
                setMemberDirty(true);
                setMaEnabled((prev) => {
                  const next = !prev;
                  if (next && supportedModes.length > 0 && !selectableModes.includes(maMethod)) {
                    setMaMethod(supportedModes[0]);
                  }
                  return next;
                });
              }}
              className="flex items-center gap-2 rounded-md px-2 py-1 text-xs outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring"
            >
              <span className="text-muted-foreground">{maEnabled ? "Enabled" : "Disabled"}</span>
              <span
                className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
                  maEnabled ? "bg-foreground" : "bg-muted-foreground/30"
                }`}
              >
                <span
                  className={`inline-block size-4 rounded-full bg-background shadow-sm transition-transform ${
                    maEnabled ? "translate-x-4" : "translate-x-0.5"
                  }`}
                />
              </span>
            </button>
          </div>

          {maEnabled && (
            <div className="space-y-5 border-t border-border pt-4">
              {/* Capability-aware authentication method selector */}
              <div className="space-y-2">
                <div className="text-xs font-medium text-foreground">Authentication method</div>
                <div
                  className={`grid gap-2 ${
                    selectableModes.length === 1
                      ? "max-w-sm sm:grid-cols-1"
                      : selectableModes.length === 2
                        ? "sm:grid-cols-2"
                        : "sm:grid-cols-3"
                  }`}
                >
                  {MEMBER_AUTH_METHOD_OPTIONS.filter((opt) => selectableModes.includes(opt.id)).map((opt) => {
                    const active = maMethod === opt.id;
                    const legacy = hasModeRestriction && !supportedModes.includes(opt.id);
                    return (
                      <button
                        key={opt.id}
                        type="button"
                        aria-pressed={active}
                        onClick={() => {
                          setMemberDirty(true);
                          setMaMethod(opt.id);
                        }}
                        className={`rounded-md border px-3 py-2.5 text-left transition-colors ${
                          active
                            ? "border-foreground bg-accent/60 text-foreground"
                            : "border-border bg-background text-muted-foreground hover:border-muted-foreground/50 hover:text-foreground"
                        }`}
                      >
                        <div className="flex items-center gap-1.5 text-xs font-semibold text-foreground">
                          <span>{opt.title}</span>
                          {legacy && (
                            <Badge
                              variant="outline"
                              className="px-1 py-0 text-[10px] font-normal text-muted-foreground"
                            >
                              legacy
                            </Badge>
                          )}
                        </div>
                        <div className="mt-0.5 text-[11px] text-muted-foreground">{opt.desc}</div>
                      </button>
                    );
                  })}
                </div>
                {hasModeRestriction && !supportedModes.includes(maMethod) && (
                  <p className="text-xs text-amber-700 dark:text-amber-400">
                    This saved method is not supported by this integration. Select a supported method above and save to
                    migrate.
                  </p>
                )}
              </div>

              {maMethod === "oauth_dcr" && (
                <div className="space-y-3">
                  <div className="flex items-start gap-2 rounded-md border border-border bg-muted/40 px-3.5 py-2.5 text-xs text-muted-foreground">
                    <Info className="mt-0.5 size-3.5 shrink-0" />
                    <span>{MEMBER_AUTH_GUIDANCE.oauth_dcr}</span>
                  </div>
                  <details className="rounded-md border border-border bg-muted/20 px-3.5 py-2.5 text-xs">
                    <summary className="cursor-pointer select-none font-medium text-muted-foreground hover:text-foreground">
                      Advanced: static OAuth override
                      {oauthClientId.trim() || hasStoredClientSecret ? " (configured)" : ""}
                    </summary>
                    <div className="mt-3 space-y-3">
                      <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                        <span>Callback URL:</span>
                        <CopyableCode value={callbackUrl} label="OAuth callback URL" />
                      </div>
                      {oauthFields}
                    </div>
                  </details>
                </div>
              )}

              {maMethod === "oauth_static" && (
                <div className="space-y-3 rounded-md border border-border bg-background/60 p-3.5">
                  <div className="flex items-start gap-2 rounded-md border border-border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
                    <Info className="mt-0.5 size-3.5 shrink-0" />
                    <span>{MEMBER_AUTH_GUIDANCE.oauth_static}</span>
                  </div>
                  <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                    <span>Redirect / Callback URL:</span>
                    <CopyableCode value={callbackUrl} label="OAuth callback URL" />
                  </div>
                  {oauthFields}
                </div>
              )}

              {maMethod === "personal_token" && (
                <div className="space-y-3 rounded-md border border-border bg-muted/40 p-3.5">
                  <div className="flex items-start gap-2 text-xs text-muted-foreground">
                    <Info className="mt-0.5 size-3.5 shrink-0" />
                    <span>{MEMBER_AUTH_GUIDANCE.personal_token}</span>
                  </div>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <Field
                      label="Token header name (optional)"
                      hint="Defaults to Authorization. Use e.g. x-posthog-upstream-token for custom gateways."
                    >
                      <Input
                        value={maTokenHeader}
                        onChange={(e) => {
                          setMemberDirty(true);
                          setMaTokenHeader(e.target.value);
                        }}
                        placeholder="Authorization"
                        className="font-mono text-xs"
                      />
                    </Field>
                    <Field
                      label="Token value prefix (optional)"
                      hint="Defaults to 'Bearer ' for Authorization, or empty for custom headers."
                    >
                      <Input
                        value={maTokenPrefix}
                        onChange={(e) => {
                          setMemberDirty(true);
                          setMaTokenPrefix(e.target.value);
                        }}
                        placeholder={maTokenHeader.trim() ? "(none)" : "Bearer "}
                        className="font-mono text-xs"
                      />
                    </Field>
                  </div>
                </div>
              )}

              <div className="grid gap-4 sm:grid-cols-2">
                <Field label="Member tool ceiling">
                  <Select
                    value={maCeiling}
                    onValueChange={(v) => {
                      setMemberDirty(true);
                      setMaCeiling(v as ToolCeiling);
                    }}
                  >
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

                <Field label="Who can connect (roles & teams)">
                  <Select
                    value={maAudienceMode}
                    onValueChange={(v) => {
                      setMemberDirty(true);
                      setMaAudienceMode(v as AudienceMode);
                    }}
                  >
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="org">Everyone in org</SelectItem>
                      <SelectItem value="roles">Roles &amp; Guild teams</SelectItem>
                      <SelectItem value="admins">Admins only</SelectItem>
                    </SelectContent>
                  </Select>
                </Field>
              </div>

              {maAudienceMode === "roles" && (
                <AllowedRolesEditor
                  defaultRole={memberDefRole}
                  defaultRoleLabel="default Member Auth role"
                  value={maRolesText}
                  onChange={(next) => {
                    setMemberDirty(true);
                    setMaRolesText(next);
                  }}
                  teams={teams}
                />
              )}

              {/* Required for team onboarding */}
              <div className="space-y-2">
                <div>
                  <div className="text-xs font-medium text-foreground">Required for team onboarding (Guild Groups)</div>
                  <p className="text-xs text-muted-foreground">
                    Checked teams prompt and badge-notify members in Work until they connect their personal account.
                  </p>
                </div>
                {teams.length === 0 ? (
                  <p className="rounded-md border border-border bg-muted/20 px-3 py-2.5 text-xs text-muted-foreground">
                    No identity provider teams synced yet.
                  </p>
                ) : (
                  <ul className="grid gap-1.5 rounded-md border border-border bg-background/60 p-3 sm:grid-cols-2">
                    {teams.map((t) => {
                      const checked = maRequiredTeams.includes(t.name);
                      return (
                        <li key={t.id}>
                          <label className="flex cursor-pointer items-center gap-2 rounded px-1.5 py-1 text-xs hover:bg-accent/50">
                            <input
                              type="checkbox"
                              checked={checked}
                              onChange={(e) => toggleRequiredTeam(t.name, e.target.checked)}
                            />
                            <span className="truncate font-medium text-foreground">{t.name}</span>
                            {t.member_count !== undefined && (
                              <span className="text-muted-foreground">({t.member_count})</span>
                            )}
                          </label>
                        </li>
                      );
                    })}
                  </ul>
                )}
              </div>

              <details className="rounded-md border border-border bg-muted/20 px-3.5 py-2.5 text-xs">
                <summary className="cursor-pointer select-none font-medium text-muted-foreground hover:text-foreground">
                  Advanced: Member upstream URL override{maUrlOverride.trim() ? " (configured)" : ""}
                </summary>
                <div className="mt-3">
                  <Field
                    label="Member upstream MCP URL override"
                    hint="Optional. Overrides the default upstream URL for personal member connections."
                  >
                    <Input
                      value={maUrlOverride}
                      onChange={(e) => {
                        setMemberDirty(true);
                        setMaUrlOverride(e.target.value);
                      }}
                      placeholder="https://mcp.example.com/mcp"
                    />
                  </Field>
                </div>
              </details>
            </div>
          )}

          <div className="pt-1">
            <Button type="button" size="sm" onClick={() => void saveMemberAuth()} disabled={savingMember}>
              {savingMember ? "Saving…" : "Save Member Auth"}
            </Button>
          </div>
        </section>
      )}
    </div>
  );
}
