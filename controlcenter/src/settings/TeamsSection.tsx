//! TeamsSection — Identity-provider-owned organization groups (read-only directory)
//! plus per-team required personal integrations for Member onboarding.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { ColumnDef } from "@tanstack/react-table";
import { Info, Plug, UsersRound } from "lucide-react";
import { toast } from "sonner";
import { UserIdentity } from "@guild/ui/components/avatar";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { DataTable } from "@guild/ui/components/data-table";
import { EmptyState } from "@guild/ui/components/empty-state";
import { SkeletonForm, SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../client/src/components/page-header";
import { SETTINGS_PATHS, teamMembersPath } from "../../../client/src/lib/api/settings";
import type { SectionDetailProps } from "../../../client/src/views/settings/section-nav";
import { rowDetailCodec } from "../../../client/src/views/settings/section-nav";
import { useCachedGet } from "../../../client/src/views/settings/use-cached-api";
import {
  getTeamOnboarding,
  isMemberAuthAllowed,
  listIntegrations,
  memberAuthMethodSummary,
  setTeamOnboarding,
  type IntegrationRow,
  type TeamOnboardingOption,
} from "../integrations/gateway-api";

interface TeamRow {
  id: string;
  name: string;
  member_count: number;
}

interface UserRow {
  id: string;
  email: string;
  role: string;
  display_name?: string | null;
  avatar_url?: string | null;
}

function filterMemberAuthOptions(
  raw: TeamOnboardingOption[],
  byName: Map<string, IntegrationRow>,
): TeamOnboardingOption[] {
  return raw.filter((opt) => {
    if (opt.allow_member_auth === false) return false;
    const row = byName.get(opt.name);
    if (row) {
      if (!isMemberAuthAllowed(row)) return false;
      if (!row.member_auth?.enabled) return false;
    }
    return true;
  });
}

export default function TeamsSection({ detail = null, onDetailChange }: SectionDetailProps) {
  const teamsRes = useCachedGet<{ teams: TeamRow[] }>(SETTINGS_PATHS.teams);
  const teams = teamsRes.data?.teams ?? null;
  const error = teamsRes.error;

  const columns = useMemo<ColumnDef<TeamRow, unknown>[]>(
    () => [
      {
        accessorKey: "name",
        header: "Team",
        cell: ({ row }) => (
          <div className="flex items-center gap-3">
            <UsersRound className="size-4 text-muted-foreground" />
            <span className="font-medium">{row.original.name}</span>
          </div>
        ),
      },
      {
        accessorKey: "member_count",
        header: "Members",
        cell: ({ row }) => (
          <span className="tabular-nums text-muted-foreground">
            {row.original.member_count === 1 ? "1 member" : `${row.original.member_count} members`}
          </span>
        ),
      },
    ],
    [],
  );

  const selectedId = rowDetailCodec.parse(detail);

  if (selectedId !== null && selectedId !== "new") {
    if (teams === null) {
      if (error) {
        return (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        );
      }
      return <SkeletonForm />;
    }
    const team = teams.find((t) => t.id === selectedId) ?? null;
    if (!team) {
      return (
        <div>
          <PageHeader title="Teams" back={{ label: "Teams", onClick: () => onDetailChange(null) }} />
          <EmptyState
            title="Team not found"
            hint="This group is no longer present in the directory."
            icon={UsersRound}
          />
        </div>
      );
    }
    return <TeamDetail team={team} onBack={() => onDetailChange(null)} />;
  }

  return (
    <div className="space-y-4">
      <PageHeader title="Teams" description="Groups synchronized from your identity provider for shared access." />
      <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
        <Info className="mt-0.5 size-4 shrink-0" />
        <span>
          Identity provider groups own teams and team membership. Create, rename, or delete groups and manage members in
          your identity provider.
        </span>
      </div>
      {error && <p className="text-sm text-destructive">{error}</p>}
      <DataTable
        columns={columns}
        data={teams}
        search={(t) => t.name}
        searchPlaceholder="Search teams…"
        onRowClick={(t) => onDetailChange(rowDetailCodec.format(t.id))}
        empty={
          <EmptyState
            icon={UsersRound}
            title="No teams yet"
            hint="Teams appear here automatically when members sign in with identity provider group claims."
          />
        }
      />
    </div>
  );
}

function TeamOnboardingCard({ teamName }: { teamName: string }) {
  const [options, setOptions] = useState<TeamOnboardingOption[] | null>(null);
  const [selected, setSelected] = useState<string[]>([]);
  const [savedSelected, setSavedSelected] = useState<string[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const integrationsByNameRef = useRef<Map<string, IntegrationRow>>(new Map());

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [res, intRes] = await Promise.all([
        getTeamOnboarding(teamName),
        listIntegrations().catch(() => ({ integrations: [] as IntegrationRow[] })),
      ]);
      const byName = new Map<string, IntegrationRow>();
      for (const it of intRes.integrations ?? []) {
        byName.set(it.name, it);
      }
      integrationsByNameRef.current = byName;
      const avail = filterMemberAuthOptions(res.available_integrations ?? [], byName);
      const allowedNames = new Set(avail.map((o) => o.name));
      const req = [...(res.integrations ?? [])].filter((slug) => allowedNames.has(slug)).sort();
      setOptions(avail);
      setSelected(req);
      setSavedSelected(req);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, [teamName]);

  useEffect(() => {
    void load();
  }, [load]);

  const dirty = useMemo(() => {
    if (selected.length !== savedSelected.length) return true;
    return selected.some((v, idx) => v !== savedSelected[idx]);
  }, [selected, savedSelected]);

  const toggle = (slug: string, checked: boolean) => {
    setSelected((prev) => {
      if (checked) return prev.includes(slug) ? prev : [...prev, slug].sort();
      return prev.filter((s) => s !== slug);
    });
  };

  const save = async () => {
    setSaving(true);
    try {
      const allowedNames = new Set((options ?? []).map((o) => o.name));
      const filteredSelected = selected.filter((slug) => allowedNames.has(slug));
      const res = await setTeamOnboarding(teamName, filteredSelected);
      const nextAvail = res.available_integrations
        ? filterMemberAuthOptions(res.available_integrations, integrationsByNameRef.current)
        : options;
      const nextAllowed = new Set((nextAvail ?? []).map((o) => o.name));
      const next = [...(res.integrations ?? [])].filter((slug) => nextAllowed.has(slug)).sort();
      setOptions(nextAvail);
      setSelected(next);
      setSavedSelected(next);
      toast.success(`Saved onboarding requirements for ${teamName}`);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <section className="console-panel max-w-2xl">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3">
        <div>
          <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
            <Plug className="size-4 text-muted-foreground" /> Required personal integrations (onboarding)
          </h2>
          <p className="mt-0.5 text-xs text-muted-foreground">
            Members in this team are prompted in Work → Connections until they connect each checked integration.
          </p>
        </div>
        {options && options.length > 0 && (
          <Button type="button" size="sm" disabled={saving || !dirty} onClick={() => void save()}>
            {saving ? "Saving…" : "Save"}
          </Button>
        )}
      </div>

      {error ? (
        <p role="alert" className="p-4 text-sm text-destructive">
          {error}
        </p>
      ) : loading && options === null ? (
        <div className="p-4">
          <SkeletonRows rows={3} />
        </div>
      ) : !options || options.length === 0 ? (
        <p className="p-5 text-sm text-muted-foreground">
          No integrations with Member Auth enabled yet. Enable Member Auth on an integration in Integrations →
          Connections to require it for team onboarding.
        </p>
      ) : (
        <ul className="divide-y divide-border">
          {options.map((opt) => {
            const checked = selected.includes(opt.name);
            return (
              <li key={opt.name} className="flex items-center justify-between gap-3 px-4 py-3 text-sm">
                <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-3">
                  <input type="checkbox" checked={checked} onChange={(e) => toggle(opt.name, e.target.checked)} />
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="truncate font-medium text-foreground">{opt.label || opt.name}</span>
                      <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
                        {opt.name}
                      </code>
                    </div>
                  </div>
                </label>
                <Badge variant="outline" className="shrink-0 text-xs">
                  {memberAuthMethodSummary(opt.method)}
                </Badge>
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}

function TeamDetail({ team, onBack }: { team: TeamRow; onBack: () => void }) {
  const membersRes = useCachedGet<{ members: UserRow[] }>(teamMembersPath(team.id));
  const members = membersRes.data?.members ?? null;

  return (
    <div className="space-y-5">
      <PageHeader title={team.name} back={{ label: "Teams", onClick: onBack }} />
      <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
        <Info className="mt-0.5 size-4 shrink-0" />
        <span>
          Membership for this team is owned by your identity provider. Add or remove members in the matching identity
          provider group.
        </span>
      </div>

      <TeamOnboardingCard teamName={team.name} />

      <section className="console-panel max-w-2xl">
        <h2 className="console-panel-heading">Members</h2>
        {membersRes.error ? (
          <p role="alert" className="p-4 text-sm text-destructive">
            {membersRes.error}
          </p>
        ) : members === null ? (
          <div className="p-4">
            <SkeletonRows rows={3} />
          </div>
        ) : members.length === 0 ? (
          <p className="p-5 text-sm text-muted-foreground">No members synced for this group yet.</p>
        ) : (
          <ul className="divide-y divide-border">
            {members.map((member) => (
              <li key={member.id} className="flex items-center justify-between gap-3 px-4 py-3 text-sm">
                <UserIdentity
                  name={member.display_name}
                  email={member.email}
                  avatarUrl={member.avatar_url}
                  size="sm"
                  className="min-w-0 flex-1"
                />
                <Badge
                  variant="outline"
                  className={
                    member.role === "admin"
                      ? "border-transparent bg-primary/10 text-primary"
                      : "border-transparent bg-accent text-muted-foreground"
                  }
                >
                  {member.role}
                </Badge>
              </li>
            ))}
          </ul>
        )}
      </section>
    </div>
  );
}
