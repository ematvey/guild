// Low-level Connection settings tab (last tab, locked by default):
// displays read-only endpoint, OAuth app credentials, personal token headers,
// and shared service credentials until explicitly unlocked via "Unlock to edit"
// so working credentials and URLs cannot be altered accidentally.

import { useEffect, useState } from "react";
import {
  Add01Icon,
  ArrowDown01Icon,
  ArrowDown02Icon,
  ArrowRight01Icon,
  ArrowRight02Icon,
  ArrowUp02Icon,
  Copy01Icon,
  Delete02Icon,
  Key01Icon,
  RefreshIcon,
  Robot01Icon,
  SquareLock02Icon,
  SquareUnlock02Icon,
  Tick02Icon,
  UserCheck01Icon,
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
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { serverUrl } from "../../../lib/session";
import { Field } from "../../settings/components/field";
import {
  CEILING_NONE,
  MEMBER_AUTH_GUIDANCE,
  ceilingDisplayLabel,
  ceilingFromSelectValue,
  ceilingToSelectValue,
  deleteSharedConnection,
  getDefaultMemberAuthMethod,
  getMemberAuthCapabilityLabel,
  getSupportedMemberAuthModes,
  integrationTrackKind,
  isMemberAuthAllowed,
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
      ? "text-emerald-700 dark:text-emerald-400"
      : lower.includes("oauth app") || lower.includes("static")
        ? "text-amber-700 dark:text-amber-400"
        : lower.includes("personal") || lower.includes("token")
          ? "text-sky-700 dark:text-sky-400"
          : "text-muted-foreground";
  return <span className={`shrink-0 text-sm font-medium ${compact ? "leading-none" : ""} ${tone}`}>{label}</span>;
}

const MEMBER_AUTH_METHOD_OPTIONS: readonly {
  id: MemberAuthMethod;
  title: string;
  desc: string;
}[] = [
  {
    id: "oauth_dcr",
    title: "App-less OAuth (DCR)",
    desc: "Zero OAuth app setup",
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
    <span className="inline-flex max-w-full items-center gap-1.5 font-mono text-sm text-foreground">
      <FadeText>{value}</FadeText>
      <button
        type="button"
        onClick={() => void copy()}
        title={label ? `Copy ${label}` : "Copy"}
        aria-label={label ? `Copy ${label}` : `Copy ${value}`}
        className="shrink-0 rounded p-1 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
      >
        {copied ? (
          <Icon icon={Tick02Icon} className="size-3.5 text-emerald-600" />
        ) : (
          <Icon icon={Copy01Icon} className="size-3.5" />
        )}
      </button>
    </span>
  );
}

export function parseTeamsInput(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(",")) {
    const clean = part.trim();
    if (!clean) continue;
    const key = clean.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(clean);
  }
  return out;
}

export function hasTeamInInput(raw: string, teamName: string): boolean {
  const target = teamName.trim().toLowerCase();
  if (!target) return false;
  return parseTeamsInput(raw).some((entry) => entry.toLowerCase() === target);
}

export function toggleTeamInInput(raw: string, teamName: string): string {
  const cleanTeam = teamName.trim();
  if (!cleanTeam) return raw;
  const target = cleanTeam.toLowerCase();
  const entries = parseTeamsInput(raw);
  if (entries.some((entry) => entry.toLowerCase() === target)) {
    return entries.filter((entry) => entry.toLowerCase() !== target).join(", ");
  }
  return [...entries, cleanTeam].join(", ");
}

export function AllowedTeamsEditor({
  value,
  onChange,
  teams,
}: {
  value: string;
  onChange: (next: string) => void;
  teams: OrgTeamRow[];
}) {
  return (
    <div className="space-y-3 border-t border-border/60 pt-3">
      {teams.length > 0 && (
        <div className="space-y-2">
          <div className="text-sm font-medium text-muted-foreground">Allowed Guild teams</div>
          <div className="flex flex-wrap gap-2">
            {teams.map((t) => {
              const selected = hasTeamInInput(value, t.name);
              return (
                <button
                  key={t.id}
                  type="button"
                  aria-pressed={selected}
                  onClick={() => onChange(toggleTeamInInput(value, t.name))}
                  className={`inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-sm transition-colors ${
                    selected
                      ? "border-foreground bg-foreground text-background"
                      : "border-border bg-background text-foreground hover:bg-accent"
                  }`}
                >
                  {selected ? (
                    <Icon icon={Tick02Icon} className="size-3.5" />
                  ) : (
                    <Icon icon={Add01Icon} className="size-3.5 text-muted-foreground" />
                  )}
                  <span>{t.name}</span>
                </button>
              );
            })}
          </div>
        </div>
      )}
      <Field
        label="Allowed teams"
        hint="Select Guild teams above or enter comma-separated team names. Leave empty to block non-admin members."
      >
        <Input
          value={value}
          onChange={(e) => onChange(e.target.value)}
          placeholder="e.g. Engineering, Leadership"
          className="font-mono text-sm"
        />
      </Field>
    </div>
  );
}

function audienceLabel(mode: AudienceMode): string {
  if (mode === "org") return "Everyone in org";
  if (mode === "admins") return "Admins only";
  return "Specific teams";
}

function methodTitle(method?: MemberAuthMethod): string {
  if (method === "oauth_static") return "OAuth App (Static Client ID & Secret)";
  if (method === "personal_token") return "Personal API token / header";
  return "App-less OAuth (Dynamic Client Registration)";
}

function SharedConnectionEditorRow({
  slug,
  teams,
  conn,
  index,
  total,
  reordering,
  onMove,
  onChanged,
}: {
  slug: string;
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
  const [teamsText, setTeamsText] = useState((conn.allowed_teams ?? []).join(", "));
  const [allowAutonomous, setAllowAutonomous] = useState(conn.allow_autonomous);
  const [urlOverride, setUrlOverride] = useState(conn.url_override ?? "");
  const [headerName, setHeaderName] = useState("Authorization");
  const [headerValue, setHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);
  const [confirmDeleteOpen, setConfirmDeleteOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const initialTeamsText = (conn.allowed_teams ?? []).join(", ");
  const initialUrlOverride = conn.url_override ?? "";
  const busy = saving || deleting;
  const dirty =
    label !== conn.label ||
    enabled !== conn.enabled ||
    ceiling !== conn.ceiling ||
    audienceMode !== conn.audience_mode ||
    (audienceMode === "teams" && teamsText !== initialTeamsText) ||
    allowAutonomous !== conn.allow_autonomous ||
    urlOverride !== initialUrlOverride ||
    headerValue.trim() !== "";

  const revert = () => {
    setLabel(conn.label);
    setEnabled(conn.enabled);
    setCeiling(conn.ceiling);
    setAudienceMode(conn.audience_mode);
    setTeamsText(initialTeamsText);
    setAllowAutonomous(conn.allow_autonomous);
    setUrlOverride(initialUrlOverride);
    setHeaderName("Authorization");
    setHeaderValue("");
  };

  useEffect(() => {
    if (expanded) return;
    setLabel(conn.label);
    setEnabled(conn.enabled);
    setCeiling(conn.ceiling);
    setAudienceMode(conn.audience_mode);
    setTeamsText((conn.allowed_teams ?? []).join(", "));
    setAllowAutonomous(conn.allow_autonomous);
    setUrlOverride(conn.url_override ?? "");
    setHeaderName("Authorization");
    setHeaderValue("");
  }, [conn, expanded]);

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
        allowed_teams: audienceMode === "teams" ? parseTeamsInput(teamsText) : [],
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
    if (deleting) return;
    setDeleting(true);
    try {
      await deleteSharedConnection(slug, conn.name);
      setConfirmDeleteOpen(false);
      toast.success(`Deleted shared connection "${conn.name}"`);
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setDeleting(false);
    }
  };

  const allowedTeams = conn.allowed_teams ?? [];

  return (
    <div className="border-b border-border py-3 last:border-b-0">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          className="flex min-w-0 flex-1 items-center gap-2.5 text-left"
        >
          {expanded ? (
            <Icon icon={ArrowDown01Icon} className="size-4 shrink-0 text-muted-foreground" />
          ) : (
            <Icon icon={ArrowRight01Icon} className="size-4 shrink-0 text-muted-foreground" />
          )}
          <span className="shrink-0 font-mono text-sm text-muted-foreground">#{index + 1}</span>
          <FadeText className="text-sm font-medium text-foreground">{conn.label || conn.name}</FadeText>
          <code className="shrink-0 font-mono text-sm text-muted-foreground">{conn.name}</code>
          {!conn.enabled && <span className="text-sm text-muted-foreground">· Disabled</span>}
          <span className="text-sm text-muted-foreground">· {ceilingDisplayLabel(conn.ceiling)}</span>
          <FadeText className="hidden text-sm text-muted-foreground sm:inline">
            ·{" "}
            {conn.audience_mode === "teams"
              ? allowedTeams.length > 0
                ? allowedTeams.join(", ")
                : "No teams selected"
              : audienceLabel(conn.audience_mode)}
          </FadeText>
          {conn.allow_autonomous && (
            <span className="inline-flex items-center gap-1 text-sm text-muted-foreground">
              <Icon icon={Robot01Icon} className="size-3.5" /> Autonomous
            </span>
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
            <Icon icon={ArrowUp02Icon} className="size-3.5" />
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
            <Icon icon={ArrowDown02Icon} className="size-3.5" />
          </Button>
        </div>
      </div>

      {expanded && (
        <div className="mt-4 space-y-4 border-t border-border/60 pt-4">
          <div className="grid gap-4 sm:grid-cols-3">
            <Field label="Connection slug">
              <Input value={conn.name} disabled className="font-mono text-sm" />
            </Field>
            <Field label="Display label">
              <Input value={label} onChange={(e) => setLabel(e.target.value)} />
            </Field>
            <Field label="Tool ceiling">
              <Select
                value={ceilingToSelectValue(ceiling)}
                onValueChange={(v) => setCeiling(ceilingFromSelectValue(v))}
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
          </div>

          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Access">
              <Select value={audienceMode} onValueChange={(v) => setAudienceMode(v as AudienceMode)}>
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

            <div className="flex flex-col justify-end gap-2 pb-1">
              <label className="flex items-center gap-2 text-sm font-medium text-foreground">
                <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
                <span>Connection enabled</span>
              </label>
              <label className="flex items-center gap-2 text-sm text-foreground">
                <input
                  type="checkbox"
                  checked={allowAutonomous}
                  onChange={(e) => setAllowAutonomous(e.target.checked)}
                />
                <span>Allow autonomous agents / routines</span>
              </label>
            </div>
          </div>

          {audienceMode === "teams" && <AllowedTeamsEditor value={teamsText} onChange={setTeamsText} teams={teams} />}

          <div className="space-y-3 border-t border-border/60 pt-3">
            <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
              <span className="flex items-center gap-1.5 font-medium text-foreground">
                <Icon icon={Key01Icon} className="size-3.5 text-muted-foreground" /> Shared credentials (write-only)
              </span>
              {conn.secret_keys && conn.secret_keys.length > 0 && (
                <span className="text-muted-foreground">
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

          <Field
            label="Upstream MCP URL override (optional)"
            hint="Overrides the integration's default MCP URL for this shared connection only."
          >
            <Input
              value={urlOverride}
              onChange={(e) => setUrlOverride(e.target.value)}
              placeholder="https://mcp.example.com/mcp"
            />
          </Field>

          <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
            <div className="flex flex-wrap items-center gap-2">
              <Button type="button" size="sm" onClick={() => void save()} disabled={!dirty || busy}>
                {saving ? "Saving…" : "Save connection"}
              </Button>
              {dirty && (
                <Button type="button" size="sm" variant="outline" onClick={revert} disabled={busy}>
                  Revert
                </Button>
              )}
            </div>
            <Button
              type="button"
              size="sm"
              variant="ghost"
              className="text-destructive hover:text-destructive"
              onClick={() => setConfirmDeleteOpen(true)}
              disabled={busy}
            >
              <Icon icon={Delete02Icon} className="size-3.5" /> {deleting ? "Deleting…" : "Delete"}
            </Button>
          </div>
        </div>
      )}

      <AlertDialog
        open={confirmDeleteOpen}
        onOpenChange={(open) => {
          if (!open && !deleting) setConfirmDeleteOpen(false);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete shared connection “{conn.label || conn.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This removes the shared credential tier ({conn.name}) from this integration. This cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void remove();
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

function AddSharedConnectionForm({
  slug,
  teams,
  existingNames,
  onCancel,
  onCreated,
}: {
  slug: string;
  teams: OrgTeamRow[];
  existingNames: string[];
  onCancel: () => void;
  onCreated: () => Promise<void>;
}) {
  const defaultName = existingNames.includes("default") ? "" : "default";
  const [name, setName] = useState(defaultName);
  const [label, setLabel] = useState(defaultName ? "Default" : "");
  const [enabled, setEnabled] = useState(true);
  const [ceiling, setCeiling] = useState<ToolCeiling>("");
  const [audienceMode, setAudienceMode] = useState<AudienceMode>("teams");
  const [teamsText, setTeamsText] = useState("");
  const [allowAutonomous, setAllowAutonomous] = useState(false);
  const [urlOverride, setUrlOverride] = useState("");
  const [headerName, setHeaderName] = useState("Authorization");
  const [headerValue, setHeaderValue] = useState("");
  const [saving, setSaving] = useState(false);

  const cleanName = name.trim().toLowerCase();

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
        allowed_teams: audienceMode === "teams" ? parseTeamsInput(teamsText) : [],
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
    <div className="space-y-4 border-y border-border py-4">
      <div className="flex items-center justify-between gap-2">
        <h4 className="text-sm font-semibold text-foreground">New shared credential tier</h4>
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
            className="font-mono text-sm"
          />
        </Field>
        <Field label="Display label">
          <Input value={label} onChange={(e) => setLabel(e.target.value)} placeholder="Extended" />
        </Field>
        <Field label="Tool ceiling">
          <Select value={ceilingToSelectValue(ceiling)} onValueChange={(v) => setCeiling(ceilingFromSelectValue(v))}>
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
      </div>

      <div className="grid gap-4 sm:grid-cols-2">
        <Field label="Access">
          <Select value={audienceMode} onValueChange={(v) => setAudienceMode(v as AudienceMode)}>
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

        <div className="flex flex-col justify-end gap-2 pb-1">
          <label className="flex items-center gap-2 text-sm font-medium text-foreground">
            <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
            <span>Enabled immediately</span>
          </label>
          <label className="flex items-center gap-2 text-sm text-foreground">
            <input type="checkbox" checked={allowAutonomous} onChange={(e) => setAllowAutonomous(e.target.checked)} />
            <span>Allow autonomous agents / routines</span>
          </label>
        </div>
      </div>

      {audienceMode === "teams" && <AllowedTeamsEditor value={teamsText} onChange={setTeamsText} teams={teams} />}

      <div className="grid gap-3 sm:grid-cols-2">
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

      <Field label="Upstream MCP URL override (optional)">
        <Input
          value={urlOverride}
          onChange={(e) => setUrlOverride(e.target.value)}
          placeholder="https://mcp.example.com/mcp"
        />
      </Field>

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
  teams,
  siblings = [],
  onChanged,
  onOpenSibling,
  onDelete,
  onTestConnection,
  testingConnection = false,
}: {
  row: IntegrationRow;
  teams: OrgTeamRow[];
  siblings?: IntegrationRow[];
  onChanged: () => Promise<void>;
  onOpenSibling?: (slug: string) => void;
  onDelete?: () => void | Promise<void>;
  onTestConnection?: () => Promise<void>;
  testingConnection?: boolean;
}) {
  // Low-level plumbing (OAuth credentials, tokens, upstream URL, delete) is locked by default.
  const [unlocked, setUnlocked] = useState(false);

  // Base integration settings
  const [label, setLabel] = useState(row.label);
  const [url, setUrl] = useState(row.url);
  const [baseDirty, setBaseDirty] = useState(false);
  const [savingBase, setSavingBase] = useState(false);

  // Shared connections
  const [addingShared, setAddingShared] = useState(false);
  const [reordering, setReordering] = useState(false);

  // Member Auth low-level credentials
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
    setUnlocked(false);
    setAddingShared(false);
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
    setMaUrlOverride(nextMa?.url_override ?? "");
    setMaTokenHeader(nextMa?.token_header ?? "");
    setMaTokenPrefix(nextMa?.token_prefix ?? "");
    setOauthClientId(nextMa?.oauth_config?.client_id ?? "");
    setOauthScopes((nextMa?.oauth_config?.scopes ?? []).join(" "));
    setOauthAuthUrl(nextMa?.oauth_config?.authorization_url ?? "");
    setOauthTokenUrl(nextMa?.oauth_config?.token_url ?? "");
  }, [row, memberDirty]);

  const sharedConnections = row.shared_connections ?? [];
  const callbackUrl = `${serverUrl().replace(/\/$/, "")}/oauth/mcp/callback`;
  const hasStoredClientSecret = Boolean(ma?.secret_keys?.includes("oauth_client_secret"));
  const trackKind = integrationTrackKind(row);

  const revertBase = () => {
    setLabel(row.label);
    setUrl(row.url);
    setBaseDirty(false);
  };

  const revertMemberAuth = () => {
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
    setMaUrlOverride(nextMa?.url_override ?? "");
    setMaTokenHeader(nextMa?.token_header ?? "");
    setMaTokenPrefix(nextMa?.token_prefix ?? "");
    setOauthClientId(nextMa?.oauth_config?.client_id ?? "");
    setOauthScopes((nextMa?.oauth_config?.scopes ?? []).join(" "));
    setOauthAuthUrl(nextMa?.oauth_config?.authorization_url ?? "");
    setOauthTokenUrl(nextMa?.oauth_config?.token_url ?? "");
    setOauthClientSecret("");
    setMemberDirty(false);
  };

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
      toast.success("Endpoint and identity saved");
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
          ...toMemberAuthInput(row.member_auth),
          enabled: maEnabled,
          method: maMethod,
          url_override: maUrlOverride.trim(),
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
      toast.success("Member sign-in credentials saved");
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

  const modelDescription =
    trackKind === "personal"
      ? "Personal integration (per-member login)"
      : trackKind === "both"
        ? "Personal + Shared (consider splitting into separate integrations)"
        : "Shared integration (org-managed credentials)";

  /* ---------- Locked Read-Only View (Default) ---------- */
  if (!unlocked) {
    return (
      <div className="space-y-8">
        <div className="flex flex-wrap items-center justify-between gap-4 rounded-lg border border-border bg-muted/20 px-4 py-3.5">
          <div className="flex items-start gap-3">
            <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-background text-muted-foreground">
              <Icon icon={SquareLock02Icon} className="size-4" />
            </span>
            <div>
              <div className="text-sm font-semibold text-foreground">Low-level connection settings are locked</div>
              <p className="mt-0.5 text-sm text-muted-foreground">
                OAuth credentials, tokens, and upstream MCP URLs rarely change. Unlock only when rotating secrets or
                updating endpoints to avoid interrupting active connections.
              </p>
            </div>
          </div>
          <div className="flex shrink-0 flex-wrap items-center gap-2">
            {onTestConnection && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => void onTestConnection()}
                disabled={testingConnection}
              >
                <Icon icon={RefreshIcon} className={`size-3.5 ${testingConnection ? "animate-spin" : ""}`} /> Test
                connection
              </Button>
            )}
            <Button type="button" variant="outline" size="sm" onClick={() => setUnlocked(true)}>
              <Icon icon={SquareUnlock02Icon} className="size-3.5" /> Unlock to edit
            </Button>
          </div>
        </div>

        {/* Identity & upstream MCP */}
        <section className="space-y-3">
          <h2 className="text-sm font-semibold text-foreground">Identity &amp; upstream MCP</h2>
          <dl className="divide-y divide-border/60 border-y border-border text-sm">
            <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
              <dt className="text-muted-foreground">Integration model</dt>
              <dd className="text-foreground">{modelDescription}</dd>
              <dd className="text-muted-foreground sm:text-right">Credential architecture</dd>
            </div>
            <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
              <dt className="text-muted-foreground">Display label</dt>
              <dd className="text-foreground">{row.label || row.name}</dd>
              <dd className="text-muted-foreground sm:text-right">Shown in Work &amp; Admin</dd>
            </div>
            <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
              <dt className="text-muted-foreground">Slug &amp; tool namespace</dt>
              <dd className="font-mono text-foreground">
                {row.name} <span className="text-muted-foreground">→ {row.name}_*</span>
              </dd>
              <dd className="text-muted-foreground sm:text-right">Immutable identifier</dd>
            </div>
            <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
              <dt className="text-muted-foreground">Upstream MCP URL</dt>
              <dd className="break-all font-mono text-foreground">{row.url}</dd>
              <dd className="text-muted-foreground sm:text-right">SSRF-validated by Gateway</dd>
            </div>
          </dl>
        </section>

        {/* Personal OAuth / token credentials summary */}
        {memberAuthAllowed && ma?.enabled && (
          <section className="space-y-3">
            <h2 className="text-sm font-semibold text-foreground">Member sign-in credentials</h2>
            <dl className="divide-y divide-border/60 border-y border-border text-sm">
              <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
                <dt className="text-muted-foreground">Authentication method</dt>
                <dd className="text-foreground">{methodTitle(ma.method)}</dd>
                <dd className="text-muted-foreground sm:text-right">{getMemberAuthCapabilityLabel(row, ma.method)}</dd>
              </div>
              {ma.method !== "personal_token" && (
                <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
                  <dt className="text-muted-foreground">Redirect callback URL</dt>
                  <dd className="min-w-0">
                    <CopyableCode value={callbackUrl} label="OAuth callback URL" />
                  </dd>
                  <dd className="text-muted-foreground sm:text-right">Copyable while locked</dd>
                </div>
              )}
              {ma.method === "oauth_static" && (
                <>
                  <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
                    <dt className="text-muted-foreground">Client ID</dt>
                    <dd className="font-mono text-foreground">{ma.oauth_config?.client_id || "Not set"}</dd>
                    <dd className="text-muted-foreground sm:text-right">Provider OAuth app</dd>
                  </div>
                  <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
                    <dt className="text-muted-foreground">Client Secret</dt>
                    <dd className="flex items-center gap-2">
                      <span className="font-mono text-muted-foreground">
                        {hasStoredClientSecret ? "••••••••••••••" : "Not stored"}
                      </span>
                      {hasStoredClientSecret && (
                        <span className="text-emerald-600 dark:text-emerald-400">Encrypted in Guild Gateway</span>
                      )}
                    </dd>
                    <dd className="text-muted-foreground sm:text-right">Write-only</dd>
                  </div>
                </>
              )}
              {ma.method === "personal_token" && (
                <div className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
                  <dt className="text-muted-foreground">Token header</dt>
                  <dd className="font-mono text-foreground">
                    {ma.token_header || "Authorization"}
                    {ma.token_prefix !== undefined ? ` (${ma.token_prefix || "raw"})` : " (Bearer )"}
                  </dd>
                  <dd className="text-muted-foreground sm:text-right">Per-member encrypted vault</dd>
                </div>
              )}
            </dl>
          </section>
        )}

        {/* Shared credentials summary */}
        {sharedConnections.length > 0 && (
          <section className="space-y-3">
            <h2 className="text-sm font-semibold text-foreground">
              Shared service credentials ({sharedConnections.length})
            </h2>
            <dl className="divide-y divide-border/60 border-y border-border text-sm">
              {sharedConnections.map((sc, idx) => (
                <div key={sc.name} className="grid gap-2 py-3 sm:grid-cols-[13rem_minmax(0,1fr)_13rem] sm:items-center">
                  <dt className="flex items-center gap-2 text-foreground">
                    {sharedConnections.length > 1 && (
                      <span className="font-mono text-muted-foreground">#{idx + 1}</span>
                    )}
                    <span className="font-medium">{sc.label || sc.name}</span>
                    <code className="font-mono text-muted-foreground">{sc.name}</code>
                  </dt>
                  <dd className="text-muted-foreground">
                    {sc.secret_keys?.length > 0 ? (
                      <span className="text-emerald-600 dark:text-emerald-400">
                        Stored headers: <code className="font-mono">{sc.secret_keys.join(", ")}</code>
                      </span>
                    ) : (
                      "No credential headers stored"
                    )}
                    {sc.url_override ? ` · URL override: ${sc.url_override}` : ""}
                  </dd>
                  <dd className="text-muted-foreground sm:text-right">
                    {ceilingDisplayLabel(sc.ceiling)} · {sc.allow_autonomous ? "Autonomous" : "Interactive"}
                  </dd>
                </div>
              ))}
            </dl>
          </section>
        )}

        {/* Related sibling & locked danger zone */}
        <section className="space-y-3">
          <h2 className="text-sm font-semibold text-foreground">Related &amp; danger zone</h2>
          <div className="divide-y divide-border/60 border-y border-border">
            {siblings.map((sib) => (
              <div key={sib.name} className="flex flex-wrap items-center justify-between gap-3 py-3 text-sm">
                <div>
                  <div className="font-medium text-foreground">Sibling integration: {sib.label || sib.name}</div>
                  <div className="mt-0.5 text-muted-foreground">
                    {integrationTrackKind(sib) === "personal"
                      ? "Separate personal member-auth integration for this service."
                      : "Separate shared organization-credential integration for this service."}
                  </div>
                </div>
                {onOpenSibling && (
                  <Button type="button" variant="outline" size="sm" onClick={() => onOpenSibling(sib.name)}>
                    Open {sib.label || sib.name} <Icon icon={ArrowRight02Icon} className="size-3.5" />
                  </Button>
                )}
              </div>
            ))}
            {onDelete && (
              <div className="flex flex-wrap items-center justify-between gap-3 py-3 text-sm">
                <div>
                  <div className="font-medium text-foreground">Delete {row.label || row.name}</div>
                  <div className="mt-0.5 text-muted-foreground">
                    Removes this integration and all associated member connections. Unlock above first to enable.
                  </div>
                </div>
                <Button type="button" variant="outline" size="sm" disabled className="text-destructive">
                  <Icon icon={Delete02Icon} className="size-3.5" /> Delete integration
                </Button>
              </div>
            )}
          </div>
        </section>
      </div>
    );
  }

  /* ---------- Unlocked Edit Mode ---------- */
  return (
    <div className="space-y-8">
      <div className="flex flex-wrap items-center justify-between gap-4 rounded-lg border border-amber-500/40 bg-amber-500/5 px-4 py-3 text-sm">
        <div className="flex items-start gap-2.5">
          <Icon icon={SquareUnlock02Icon} className="mt-0.5 size-4 shrink-0 text-amber-600 dark:text-amber-400" />
          <div>
            <div className="font-medium text-foreground">Connection settings unlocked</div>
            <p className="mt-0.5 text-muted-foreground">
              Changes to OAuth secrets, headers, or the upstream MCP URL take effect immediately in Guild Gateway.
            </p>
          </div>
        </div>
        <Button type="button" variant="outline" size="sm" onClick={() => setUnlocked(false)}>
          <Icon icon={SquareLock02Icon} className="size-3.5" /> Lock settings
        </Button>
      </div>

      {/* 1. Integration base fields (v0.7 two-column calm rhythm) */}
      <section className="space-y-4 border-b border-border pb-8">
        <h2 className="text-sm font-semibold text-foreground">Identity &amp; upstream MCP</h2>
        <div className="grid gap-6 xl:grid-cols-[minmax(0,1fr)_18rem]">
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
                className="font-mono text-sm"
              />
            </Field>
          </div>
          <p className="text-sm text-muted-foreground xl:pt-6">
            Tools are namespaced as <code className="font-mono text-foreground">{row.name}_*</code> so separate Personal
            and Shared integrations never collide.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button type="button" size="sm" onClick={() => void saveBase()} disabled={savingBase || !baseDirty}>
            {savingBase ? "Saving…" : "Save endpoint"}
          </Button>
          {baseDirty && (
            <Button type="button" variant="outline" size="sm" onClick={revertBase} disabled={savingBase}>
              Revert
            </Button>
          )}
        </div>
      </section>

      {/* 2. Member Auth credentials */}
      {memberAuthAllowed && (
        <section className="space-y-5 border-b border-border pb-8">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div>
              <div className="flex flex-wrap items-center gap-2">
                <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
                  <Icon icon={UserCheck01Icon} className="size-4 text-muted-foreground" /> Member sign-in credentials
                </h2>
                <CapabilityBadge label={getMemberAuthCapabilityLabel(row, maMethod)} />
              </div>
              <p className="mt-0.5 text-sm text-muted-foreground">
                Configure how members authenticate their personal account. Team access and onboarding live under Access
                &amp; Teams.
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
              className="flex items-center gap-2 rounded-md px-2 py-1 text-sm outline-none hover:bg-accent"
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
            <div className="space-y-5">
              <div className="grid gap-6 xl:grid-cols-[minmax(0,1fr)_18rem]">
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
                            ? "border-foreground bg-accent/50 text-foreground"
                            : "border-border bg-background text-muted-foreground hover:text-foreground"
                        }`}
                      >
                        <div className="text-sm font-medium text-foreground">{opt.title}</div>
                        <div className="mt-0.5 text-sm text-muted-foreground">{opt.desc}</div>
                      </button>
                    );
                  })}
                </div>
                <p className="text-sm text-muted-foreground">{MEMBER_AUTH_GUIDANCE[maMethod]}</p>
              </div>

              {maMethod === "oauth_static" && (
                <div className="grid gap-6 xl:grid-cols-[minmax(0,1fr)_18rem]">
                  <div className="space-y-3">
                    <div className="flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
                      <span>Redirect callback URL:</span>
                      <CopyableCode value={callbackUrl} label="OAuth callback URL" />
                    </div>
                    {oauthFields}
                  </div>
                  <p className="text-sm text-muted-foreground">
                    Register this callback URL in the provider&apos;s OAuth app settings, then paste the Client ID and
                    Client Secret here. Secrets are encrypted inside Guild Gateway.
                  </p>
                </div>
              )}

              {maMethod === "oauth_dcr" && (
                <details className="text-sm">
                  <summary className="cursor-pointer select-none font-medium text-muted-foreground hover:text-foreground">
                    Advanced: static OAuth override
                    {oauthClientId.trim() || hasStoredClientSecret ? " (configured)" : ""}
                  </summary>
                  <div className="mt-3 space-y-3">
                    <div className="flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
                      <span>Callback URL:</span>
                      <CopyableCode value={callbackUrl} label="OAuth callback URL" />
                    </div>
                    {oauthFields}
                  </div>
                </details>
              )}

              {maMethod === "personal_token" && (
                <div className="grid gap-3 sm:grid-cols-2">
                  <Field
                    label="Token header name (optional)"
                    hint="Defaults to Authorization. Use a custom header if required by your gateway."
                  >
                    <Input
                      value={maTokenHeader}
                      onChange={(e) => {
                        setMemberDirty(true);
                        setMaTokenHeader(e.target.value);
                      }}
                      placeholder="Authorization"
                      className="font-mono text-sm"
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
                      className="font-mono text-sm"
                    />
                  </Field>
                </div>
              )}

              <details className="text-sm">
                <summary className="cursor-pointer select-none font-medium text-muted-foreground hover:text-foreground">
                  Advanced: Member upstream URL override{maUrlOverride.trim() ? " (configured)" : ""}
                </summary>
                <div className="mt-3 max-w-lg">
                  <Field label="Member upstream MCP URL override">
                    <Input
                      value={maUrlOverride}
                      onChange={(e) => {
                        setMemberDirty(true);
                        setMaUrlOverride(e.target.value);
                      }}
                      placeholder="https://mcp.example.com/mcp"
                      className="font-mono text-sm"
                    />
                  </Field>
                </div>
              </details>
            </div>
          )}

          <div className="flex items-center gap-2">
            <Button
              type="button"
              size="sm"
              onClick={() => void saveMemberAuth()}
              disabled={savingMember || !memberDirty}
            >
              {savingMember ? "Saving…" : "Save Member Auth"}
            </Button>
            {memberDirty && (
              <Button type="button" variant="outline" size="sm" onClick={revertMemberAuth} disabled={savingMember}>
                Revert
              </Button>
            )}
          </div>
        </section>
      )}

      {/* 3. Shared service credentials */}
      <section className="space-y-3 border-b border-border pb-8">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
              <Icon icon={Key01Icon} className="size-4 text-muted-foreground" /> Shared service credentials
            </h2>
            <p className="mt-0.5 text-sm text-muted-foreground">
              Org-managed API keys or bot tokens stored encrypted in Guild Gateway. Prefer a separate Shared integration
              rather than mixing Personal and Shared credentials on one instance.
            </p>
          </div>
          {!addingShared && (
            <Button type="button" size="sm" variant="outline" onClick={() => setAddingShared(true)}>
              <Icon icon={Add01Icon} className="size-3.5" /> Add shared connection
            </Button>
          )}
        </div>

        {addingShared && (
          <AddSharedConnectionForm
            slug={row.name}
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
          <p className="py-4 text-sm text-muted-foreground">No shared credentials configured on this integration.</p>
        ) : (
          <div className="border-t border-border">
            {sharedConnections.map((conn, idx) => (
              <SharedConnectionEditorRow
                key={`${row.name}:${conn.name}`}
                slug={row.name}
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

      {/* 4. Danger zone (only enabled while unlocked) */}
      {onDelete && (
        <section className="flex flex-wrap items-center justify-between gap-4">
          <div>
            <div className="text-sm font-semibold text-foreground">Delete {row.label || row.name}</div>
            <p className="mt-0.5 text-sm text-muted-foreground">
              Permanently removes this integration and all connected member accounts for it.
            </p>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="border-destructive/40 text-destructive hover:bg-destructive/10 hover:text-destructive"
            onClick={() => void onDelete()}
          >
            <Icon icon={Delete02Icon} className="size-3.5" /> Delete integration
          </Button>
        </section>
      )}
    </div>
  );
}
