// Surface-level Access & Teams governance tab:
// configures which Guild teams can access an integration, tool ceilings,
// per-team onboarding requirements, autonomous routine policy, and embeds the
// interactive effective-access simulator. Low-level credentials and URLs live
// behind the lock on the Connection tab.

import { useEffect, useMemo, useState } from "react";
import {
  ArrowDown02Icon,
  ArrowUp02Icon,
  Key01Icon,
  Robot01Icon,
  SquareLock02Icon,
  UserCheck01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { AccessTesterTab } from "./AccessTesterTab";
import { AllowedTeamsEditor, parseTeamsInput } from "./ConnectionsTab";
import {
  CEILING_NONE,
  ceilingDisplayLabel,
  ceilingFromSelectValue,
  ceilingToSelectValue,
  isMemberAuthAllowed,
  reorderSharedConnections,
  toMemberAuthInput,
  upsertIntegration,
  upsertSharedConnection,
  type AdoptionTeamRow,
  type AudienceMode,
  type IntegrationAdoptionResponse,
  type IntegrationRow,
  type OrgTeamRow,
  type SharedConnectionRow,
  type ToolCeiling,
} from "./gateway-api";

function SmallSwitch({
  checked,
  onToggle,
  label,
  disabled = false,
}: {
  checked: boolean;
  onToggle: () => void;
  label: string;
  disabled?: boolean;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      disabled={disabled}
      onClick={onToggle}
      className={`relative inline-flex h-4 w-7 shrink-0 items-center rounded-full transition-colors disabled:opacity-50 ${
        checked ? "bg-foreground" : "bg-muted-foreground/30"
      }`}
    >
      <span
        className={`inline-block size-3 rounded-full bg-background shadow-xs transition-transform ${
          checked ? "translate-x-3.5" : "translate-x-0.5"
        }`}
      />
    </button>
  );
}

function teamInList(list: string[], name: string): boolean {
  const target = name.trim().toLowerCase();
  return list.some((t) => t.trim().toLowerCase() === target);
}

function toggleTeam(list: string[], name: string): string[] {
  const clean = name.trim();
  if (!clean) return list;
  const target = clean.toLowerCase();
  if (list.some((t) => t.trim().toLowerCase() === target)) {
    return list.filter((t) => t.trim().toLowerCase() !== target);
  }
  return [...list, clean].sort((a, b) => a.localeCompare(b));
}

function SharedAccessRow({
  slug,
  conn,
  index,
  total,
  teams,
  reordering,
  onMove,
  onChanged,
}: {
  slug: string;
  conn: SharedConnectionRow;
  index: number;
  total: number;
  teams: OrgTeamRow[];
  reordering: boolean;
  onMove: (delta: -1 | 1) => Promise<void>;
  onChanged: () => Promise<void>;
}) {
  const [enabled, setEnabled] = useState(conn.enabled);
  const [ceiling, setCeiling] = useState<ToolCeiling>(conn.ceiling);
  const [audienceMode, setAudienceMode] = useState<AudienceMode>(conn.audience_mode);
  const [teamsText, setTeamsText] = useState((conn.allowed_teams ?? []).join(", "));
  const [allowAutonomous, setAllowAutonomous] = useState(conn.allow_autonomous);
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    if (dirty) return;
    setEnabled(conn.enabled);
    setCeiling(conn.ceiling);
    setAudienceMode(conn.audience_mode);
    setTeamsText((conn.allowed_teams ?? []).join(", "));
    setAllowAutonomous(conn.allow_autonomous);
  }, [conn, dirty]);

  const save = async () => {
    setSaving(true);
    try {
      await upsertSharedConnection(slug, conn.name, {
        label: conn.label || conn.name,
        priority: conn.priority,
        enabled,
        url_override: conn.url_override ?? "",
        ceiling,
        audience_mode: audienceMode,
        allowed_teams: audienceMode === "teams" ? parseTeamsInput(teamsText) : [],
        allow_autonomous: allowAutonomous,
        tool_overrides: conn.tool_overrides ?? {},
        config: conn.config ?? {},
      });
      setDirty(false);
      toast.success(`Saved access rules for "${conn.label || conn.name}"`);
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="space-y-3 border-b border-border py-4 last:border-b-0">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex min-w-0 items-center gap-2.5">
          {total > 1 && <span className="font-mono text-sm text-muted-foreground">#{index + 1}</span>}
          <Icon icon={Key01Icon} className="size-4 shrink-0 text-muted-foreground" />
          <FadeText className="text-sm font-medium text-foreground">{conn.label || conn.name}</FadeText>
          <code className="font-mono text-sm text-muted-foreground">{conn.name}</code>
          {!enabled && <span className="text-sm text-muted-foreground">· Disabled</span>}
        </div>
        <div className="flex items-center gap-2">
          {total > 1 && (
            <>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="size-7"
                disabled={reordering || index === 0}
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
                aria-label={`Move ${conn.name} down`}
                onClick={() => void onMove(1)}
              >
                <Icon icon={ArrowDown02Icon} className="size-3.5" />
              </Button>
            </>
          )}
          <div className="flex items-center gap-2 text-sm text-muted-foreground">
            <span>{enabled ? "On" : "Off"}</span>
            <SmallSwitch
              checked={enabled}
              label={`Enable ${conn.label || conn.name}`}
              onToggle={() => {
                setDirty(true);
                setEnabled((v) => !v);
              }}
            />
          </div>
        </div>
      </div>

      <div className="grid gap-4 sm:grid-cols-3">
        <div className="space-y-1.5">
          <label className="block text-sm text-muted-foreground">Audience scope</label>
          <Select
            value={audienceMode}
            onValueChange={(v) => {
              setDirty(true);
              setAudienceMode(v as AudienceMode);
            }}
          >
            <SelectTrigger className="h-8 text-sm">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="org">Everyone in org</SelectItem>
              <SelectItem value="teams">Specific Guild teams</SelectItem>
              <SelectItem value="admins">Admins only</SelectItem>
            </SelectContent>
          </Select>
        </div>

        <div className="space-y-1.5">
          <label className="block text-sm text-muted-foreground">Tool ceiling</label>
          <Select
            value={ceilingToSelectValue(ceiling)}
            onValueChange={(v) => {
              setDirty(true);
              setCeiling(ceilingFromSelectValue(v));
            }}
          >
            <SelectTrigger className="h-8 text-sm">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={CEILING_NONE}>No ceiling</SelectItem>
              <SelectItem value="read">Read only</SelectItem>
              <SelectItem value="write">Read &amp; write</SelectItem>
              <SelectItem value="admin">Admin (all tools)</SelectItem>
            </SelectContent>
          </Select>
        </div>

        <div className="space-y-1.5">
          <span className="block text-sm text-muted-foreground">Autonomous routines</span>
          <label className="flex h-8 cursor-pointer items-center gap-2.5 text-sm text-foreground">
            <SmallSwitch
              checked={allowAutonomous}
              label={`Allow autonomous agents on ${conn.name}`}
              onToggle={() => {
                setDirty(true);
                setAllowAutonomous((v) => !v);
              }}
            />
            <span className="inline-flex items-center gap-1.5">
              <Icon icon={Robot01Icon} className="size-3.5 text-muted-foreground" />
              {allowAutonomous ? "Allowed for routines" : "Interactive chats only"}
            </span>
          </label>
        </div>
      </div>

      {audienceMode === "teams" && (
        <AllowedTeamsEditor
          value={teamsText}
          onChange={(next) => {
            setDirty(true);
            setTeamsText(next);
          }}
          teams={teams}
        />
      )}

      {dirty && (
        <div className="flex items-center justify-end gap-2 pt-1">
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => {
              setDirty(false);
              setEnabled(conn.enabled);
              setCeiling(conn.ceiling);
              setAudienceMode(conn.audience_mode);
              setTeamsText((conn.allowed_teams ?? []).join(", "));
              setAllowAutonomous(conn.allow_autonomous);
            }}
          >
            Reset
          </Button>
          <Button type="button" size="sm" onClick={() => void save()} disabled={saving}>
            {saving ? "Saving…" : "Save access rules"}
          </Button>
        </div>
      )}
    </div>
  );
}

export function AccessTab({
  row,
  teams,
  adoption,
  siblings,
  onChanged,
  onOpenConnection,
  onOpenAdoption,
}: {
  row: IntegrationRow;
  teams: OrgTeamRow[];
  adoption: IntegrationAdoptionResponse | null;
  siblings: IntegrationRow[];
  onChanged: () => Promise<void>;
  onOpenConnection: () => void;
  onOpenAdoption: () => void;
}) {
  const ma = row.member_auth;
  const hasPersonal = isMemberAuthAllowed(row) && Boolean(ma?.enabled);
  const sharedConnections = row.shared_connections ?? [];

  const [audienceMode, setAudienceMode] = useState<AudienceMode>(ma?.audience_mode ?? "org");
  const [ceiling, setCeiling] = useState<ToolCeiling>(ma?.ceiling ?? "");
  const [allowedTeams, setAllowedTeams] = useState<string[]>(ma?.allowed_teams ?? []);
  const [requiredTeams, setRequiredTeams] = useState<string[]>(ma?.required_teams ?? []);
  const [customTeamsInput, setCustomTeamsInput] = useState("");
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [reordering, setReordering] = useState(false);

  useEffect(() => {
    setAudienceMode(row.member_auth?.audience_mode ?? "org");
    setCeiling(row.member_auth?.ceiling ?? "");
    setAllowedTeams(row.member_auth?.allowed_teams ?? []);
    setRequiredTeams(row.member_auth?.required_teams ?? []);
    setDirty(false);
  }, [row.name]);

  useEffect(() => {
    if (dirty) return;
    setAudienceMode(row.member_auth?.audience_mode ?? "org");
    setCeiling(row.member_auth?.ceiling ?? "");
    setAllowedTeams(row.member_auth?.allowed_teams ?? []);
    setRequiredTeams(row.member_auth?.required_teams ?? []);
  }, [row.member_auth, dirty]);

  const adoptionByTeam = useMemo(() => {
    const map = new Map<string, AdoptionTeamRow>();
    for (const t of adoption?.teams ?? []) {
      map.set(t.team.toLowerCase(), t);
    }
    return map;
  }, [adoption]);

  const siblingTeamLabel = useMemo(() => {
    const map = new Map<string, string>();
    for (const sib of siblings) {
      for (const sc of sib.shared_connections ?? []) {
        if (!sc.enabled) continue;
        if (sc.audience_mode === "teams") {
          for (const tn of sc.allowed_teams ?? []) {
            if (!map.has(tn.toLowerCase())) {
              map.set(tn.toLowerCase(), sib.label || sib.name);
            }
          }
        }
      }
      if (sib.member_auth?.enabled && sib.member_auth.audience_mode === "teams") {
        for (const tn of sib.member_auth.allowed_teams ?? []) {
          if (!map.has(tn.toLowerCase())) {
            map.set(tn.toLowerCase(), sib.label || sib.name);
          }
        }
      }
    }
    return map;
  }, [siblings]);

  const savePersonalAccess = async () => {
    setSaving(true);
    try {
      const nextAllowed =
        audienceMode === "teams"
          ? parseTeamsInput([...allowedTeams, ...parseTeamsInput(customTeamsInput)].join(", "))
          : [];
      await upsertIntegration(row.name, {
        kind: row.kind,
        label: row.label,
        url: row.url,
        enabled: row.enabled,
        mode: row.mode,
        config: row.config,
        tool_curation: row.tool_curation ?? {},
        member_auth: {
          ...toMemberAuthInput(row.member_auth),
          enabled: true,
          ceiling,
          audience_mode: audienceMode,
          allowed_teams: nextAllowed,
          required_teams: requiredTeams,
        },
      });
      setCustomTeamsInput("");
      setDirty(false);
      toast.success("Access and onboarding rules saved");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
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
      toast.success("Updated shared connection priority");
      await onChanged();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setReordering(false);
    }
  };

  return (
    <div className="space-y-8">
      {/* Personal integration team access & onboarding */}
      {hasPersonal && (
        <section className="space-y-5 border-b border-border pb-8">
          <div className="flex flex-wrap items-start justify-between gap-4">
            <div className="space-y-1">
              <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
                <Icon icon={UserCheck01Icon} className="size-4 text-muted-foreground" />
                Team access &amp; onboarding requirements
              </h2>
              <p className="max-w-2xl text-sm text-muted-foreground">
                Choose which Guild teams may connect their personal account, the highest tool access they receive, and
                whether connecting is required during onboarding.
              </p>
            </div>
            <Button type="button" size="sm" onClick={() => void savePersonalAccess()} disabled={saving || !dirty}>
              {saving ? "Saving…" : "Save access rules"}
            </Button>
          </div>

          <div className="grid gap-4 sm:grid-cols-3">
            <div className="space-y-1.5">
              <label className="block text-sm text-muted-foreground">Audience scope</label>
              <Select
                value={audienceMode}
                onValueChange={(v) => {
                  setDirty(true);
                  setAudienceMode(v as AudienceMode);
                }}
              >
                <SelectTrigger className="h-8 text-sm">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="org">Everyone in org</SelectItem>
                  <SelectItem value="teams">Specific Guild teams</SelectItem>
                  <SelectItem value="admins">Admins only</SelectItem>
                </SelectContent>
              </Select>
            </div>

            <div className="space-y-1.5">
              <label className="block text-sm text-muted-foreground">Tool ceiling</label>
              <Select
                value={ceilingToSelectValue(ceiling)}
                onValueChange={(v) => {
                  setDirty(true);
                  setCeiling(ceilingFromSelectValue(v));
                }}
              >
                <SelectTrigger className="h-8 text-sm">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={CEILING_NONE}>No ceiling</SelectItem>
                  <SelectItem value="read">Read only</SelectItem>
                  <SelectItem value="write">Read &amp; write</SelectItem>
                  <SelectItem value="admin">Admin (all tools)</SelectItem>
                </SelectContent>
              </Select>
            </div>

            <div className="space-y-1.5">
              <span className="block text-sm text-muted-foreground">Autonomous routines</span>
              <div className="flex h-8 items-center justify-between rounded-md border border-border bg-muted/20 px-3 text-sm text-muted-foreground">
                <span>Not allowed on Personal</span>
                <Icon icon={SquareLock02Icon} className="size-3.5 shrink-0 opacity-70" />
              </div>
            </div>
          </div>

          {teams.length > 0 ? (
            <div data-scrollable className="overflow-x-auto">
              <table className="w-full border-collapse text-left text-sm">
                <thead>
                  <tr className="border-b border-border text-muted-foreground">
                    <th className="py-2 pr-4 font-medium">Guild team</th>
                    <th className="px-3 py-2 font-medium">Access</th>
                    <th className="px-3 py-2 font-medium">Onboarding requirement</th>
                    <th className="py-2 pl-3 text-right font-medium">Current status</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/60">
                  {teams.map((t) => {
                    const hasAccess =
                      audienceMode === "org" || (audienceMode === "teams" && teamInList(allowedTeams, t.name));
                    const isReq = teamInList(requiredTeams, t.name);
                    const stats = adoptionByTeam.get(t.name.toLowerCase());
                    const sibName = siblingTeamLabel.get(t.name.toLowerCase());
                    return (
                      <tr key={t.id}>
                        <td className="py-2.5 pr-4">
                          <label className="flex cursor-pointer items-center gap-2.5">
                            {audienceMode === "teams" && (
                              <input
                                type="checkbox"
                                checked={hasAccess}
                                onChange={() => {
                                  setDirty(true);
                                  const nextAllowed = toggleTeam(allowedTeams, t.name);
                                  setAllowedTeams(nextAllowed);
                                  if (!teamInList(nextAllowed, t.name) && isReq) {
                                    setRequiredTeams((prev) => toggleTeam(prev, t.name));
                                  }
                                }}
                                className="size-4 accent-foreground"
                              />
                            )}
                            <span className="min-w-0">
                              <FadeText
                                as="span"
                                className={`block font-medium ${hasAccess ? "text-foreground" : "text-muted-foreground"}`}
                              >
                                {t.name}
                              </FadeText>
                              {t.member_count !== undefined && (
                                <span className="text-sm text-muted-foreground">
                                  {t.member_count} {t.member_count === 1 ? "member" : "members"}
                                  {stats ? ` · ${stats.active_total} active` : ""}
                                </span>
                              )}
                            </span>
                          </label>
                        </td>
                        <td className="px-3 py-2.5 text-muted-foreground">
                          {hasAccess ? ceilingDisplayLabel(ceiling) : "—"}
                        </td>
                        <td className="px-3 py-2.5">
                          {hasAccess ? (
                            <div className="flex items-center gap-2">
                              <SmallSwitch
                                checked={isReq}
                                label={`Require ${row.label || row.name} for ${t.name}`}
                                onToggle={() => {
                                  setDirty(true);
                                  setRequiredTeams((prev) => toggleTeam(prev, t.name));
                                }}
                              />
                              <span className={isReq ? "text-amber-600 dark:text-amber-400" : "text-muted-foreground"}>
                                {isReq ? "Required" : "Optional"}
                              </span>
                            </div>
                          ) : (
                            <span className="text-muted-foreground">—</span>
                          )}
                        </td>
                        <td className="py-2.5 pl-3 text-right tabular-nums">
                          {stats ? (
                            <button
                              type="button"
                              onClick={onOpenAdoption}
                              className={`underline-offset-2 hover:underline ${
                                isReq && stats.active_connected < stats.active_total
                                  ? "text-amber-600 dark:text-amber-400"
                                  : "text-muted-foreground"
                              }`}
                            >
                              {stats.active_connected}/{stats.active_total} active connected
                            </button>
                          ) : !hasAccess && sibName ? (
                            <span className="text-muted-foreground">Uses {sibName}</span>
                          ) : !hasAccess ? (
                            <span className="text-muted-foreground">No access</span>
                          ) : (
                            <span className="text-muted-foreground">Ready</span>
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          ) : (
            audienceMode === "teams" && (
              <div className="space-y-1.5">
                <label className="block text-sm text-muted-foreground">Allowed team names (comma-separated)</label>
                <Input
                  value={customTeamsInput || allowedTeams.join(", ")}
                  onChange={(e) => {
                    setDirty(true);
                    setCustomTeamsInput(e.target.value);
                    setAllowedTeams(parseTeamsInput(e.target.value));
                  }}
                  placeholder="e.g. Sales, Account Management"
                  className="max-w-md font-mono text-sm"
                />
              </div>
            )
          )}
        </section>
      )}

      {/* Shared connections access governance */}
      {sharedConnections.length > 0 && (
        <section className="space-y-3 border-b border-border pb-8">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="space-y-1">
              <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
                <Icon icon={Key01Icon} className="size-4 text-muted-foreground" />
                Shared access &amp; team rules
              </h2>
              <p className="max-w-2xl text-sm text-muted-foreground">
                Control which Guild teams can use org-managed credentials, their tool ceiling, and whether autonomous
                agents or scheduled tasks may run on them. Manage credentials under Connection.
              </p>
            </div>
            <Button type="button" variant="outline" size="sm" onClick={onOpenConnection}>
              <Icon icon={SquareLock02Icon} className="size-3.5" /> Credentials &amp; tiers
            </Button>
          </div>

          <div>
            {sharedConnections.map((conn, idx) => (
              <SharedAccessRow
                key={`${row.name}:${conn.name}`}
                slug={row.name}
                conn={conn}
                index={idx}
                total={sharedConnections.length}
                teams={teams}
                reordering={reordering}
                onMove={(delta) => moveShared(idx, delta)}
                onChanged={onChanged}
              />
            ))}
          </div>
        </section>
      )}

      {!hasPersonal && sharedConnections.length === 0 && (
        <div className="border-b border-border pb-6 text-sm text-muted-foreground">
          No Personal or Shared credentials are configured yet. Open the Connection tab to finish initial setup.
        </div>
      )}

      {/* Interactive effective-access simulator */}
      <section className="space-y-4">
        <div>
          <h2 className="text-sm font-semibold text-foreground">Check effective access</h2>
          <p className="mt-0.5 text-sm text-muted-foreground">
            Simulate which connection wins and which tools are allowed for any member or Guild team.
          </p>
        </div>
        <AccessTesterTab row={row} />
      </section>
    </div>
  );
}
