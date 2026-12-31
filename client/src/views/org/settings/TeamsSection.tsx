import { useAdminIdentity } from "./identity-store";
import { TeamEditor, RemoveMember } from "./DirectoryControls";
import { useEffect, useMemo, useState } from "react";
import type { ColumnDef } from "@tanstack/react-table";
import { InformationCircleIcon, Plug01Icon, UserGroupIcon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
import { UserIdentity } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { DataTable } from "@guild/ui/components/data-table";
import { EmptyState } from "@guild/ui/components/empty-state";
import { SkeletonForm, SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../components/page-header";
import { SETTINGS_PATHS, teamMembersPath } from "../../../lib/api/settings";
import type { SectionDetailProps } from "../../settings/section-nav";
import { rowDetailCodec } from "../../settings/section-nav";
import { useCachedGet } from "../../settings/use-cached-api";
import {
  isMemberAuthAllowed,
  memberAuthMethodSummary,
  setTeamOnboarding,
  type TeamOnboardingOption,
} from "../integrations/gateway-api";
import { useAdminIntegrations } from "../integrations/integrations-store";
import { FadeText } from "@guild/ui/components/fade-text";

interface TeamRow {
  id: string;
  name: string;
  member_count: number;
  external_id?: string | null;
  scim_managed?: boolean;
}

interface UserRow {
  id: string;
  email: string;
  role: string;
  display_name?: string | null;
  avatar_url?: string | null;
}

export default function TeamsSection({ detail = null, onDetailChange }: SectionDetailProps) {
  const { directory } = useAdminIdentity();
  const teamsRes = useCachedGet<{ teams: TeamRow[] }>(directory ? null : SETTINGS_PATHS.teams);
  const teams = directory?.teams ?? teamsRes.data?.teams ?? null;
  const error = teamsRes.error;

  const columns = useMemo<ColumnDef<TeamRow, unknown>[]>(
    () => [
      {
        accessorKey: "name",
        header: "Team",
        cell: ({ row }) => (
          <div className="flex items-center gap-2.5">
            <Icon icon={UserGroupIcon} className="size-4 shrink-0 text-muted-foreground" />
            <span className="font-medium">{row.original.name}</span>
            {row.original.scim_managed && (
              <>
                <span aria-hidden="true" className="text-muted-foreground">
                  ·
                </span>
                <span className="text-sm text-muted-foreground">SCIM</span>
              </>
            )}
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
            icon={UserGroupIcon}
          />
        </div>
      );
    }
    return <TeamDetail team={team} onBack={() => onDetailChange(null)} />;
  }

  return (
    <div className="space-y-4">
      <PageHeader
        title="Teams"
        description={
          directory
            ? "Organize members into teams for shared access."
            : "Groups synchronized from your identity provider / SCIM directory for shared access."
        }
      />
      {directory ? (
        <TeamEditor />
      ) : (
        <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
          <Icon icon={InformationCircleIcon} className="mt-0.5 size-4 shrink-0" />
          <span>
            Identity provider / SCIM groups own teams and team membership. Create, rename, or delete groups and manage
            members in your identity provider.
          </span>
        </div>
      )}
      {error && <p className="text-sm text-destructive">{error}</p>}
      <DataTable
        columns={columns}
        data={teams}
        search={(t) => t.name}
        searchPlaceholder="Search teams…"
        onRowClick={(t) => onDetailChange(rowDetailCodec.format(t.id))}
        empty={
          <EmptyState
            icon={UserGroupIcon}
            title="No teams yet"
            hint={
              directory
                ? "Create an entry above or change the search."
                : "Teams appear here automatically when synced from SCIM or when members sign in with identity provider group claims."
            }
          />
        }
      />
    </div>
  );
}

function TeamOnboardingCard({ teamName }: { teamName: string }) {
  const { integrations: liveIntegrations, loaded } = useAdminIntegrations();
  const teamLow = teamName.trim().toLowerCase();

  const { options, savedSelected } = useMemo(() => {
    const avail: TeamOnboardingOption[] = [];
    const req: string[] = [];
    for (const row of liveIntegrations) {
      if (!row.enabled || !isMemberAuthAllowed(row) || !row.member_auth?.enabled) continue;
      const isRequired = (row.member_auth.required_teams ?? []).some((t) => t.trim().toLowerCase() === teamLow);
      avail.push({
        name: row.name,
        label: row.label || row.name,
        kind: row.kind,
        method: row.member_auth.method,
        allow_member_auth: row.allow_member_auth,
        required: isRequired,
      });
      if (isRequired) req.push(row.name);
    }
    req.sort();
    return { options: avail, savedSelected: req };
  }, [liveIntegrations, teamLow]);

  const [selected, setSelected] = useState<string[]>(savedSelected);
  const [userEdited, setUserEdited] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    setSelected(savedSelected);
    setUserEdited(false);
    setError(null);
  }, [teamName]);

  useEffect(() => {
    if (!userEdited) {
      setSelected(savedSelected);
    }
  }, [savedSelected, userEdited]);

  const loading = !loaded;

  const dirty = useMemo(() => {
    if (selected.length !== savedSelected.length) return true;
    return selected.some((v, idx) => v !== savedSelected[idx]);
  }, [selected, savedSelected]);

  const toggle = (slug: string, checked: boolean) => {
    setUserEdited(true);
    setSelected((prev) => {
      if (checked) return prev.includes(slug) ? prev : [...prev, slug].sort();
      return prev.filter((s) => s !== slug);
    });
  };

  const save = async () => {
    setSaving(true);
    setError(null);
    try {
      const allowedNames = new Set(options.map((o) => o.name));
      const filteredSelected = selected.filter((slug) => allowedNames.has(slug));
      await setTeamOnboarding(teamName, filteredSelected);
      setSelected(filteredSelected);
      setUserEdited(false);
      toast.success(`Saved onboarding requirements for ${teamName}`);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <section className="min-w-0 max-w-2xl rounded-xl border border-border bg-card">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3">
        <div>
          <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
            <Icon icon={Plug01Icon} className="size-4 text-muted-foreground" /> Required personal integrations
            (onboarding)
          </h2>
          <p className="mt-0.5 text-sm text-muted-foreground">
            Members in this team are prompted in Work → Connections until they connect each checked integration.
          </p>
        </div>
        {options && options.length > 0 && (
          <div className="flex items-center gap-2">
            {dirty && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={saving}
                onClick={() => {
                  setSelected(savedSelected);
                  setUserEdited(false);
                  setError(null);
                }}
              >
                Revert
              </Button>
            )}
            <Button type="button" size="sm" disabled={saving || !dirty} onClick={() => void save()}>
              {saving ? "Saving…" : "Save"}
            </Button>
          </div>
        )}
      </div>

      {error ? (
        <p role="alert" className="p-4 text-sm text-destructive">
          {error}
        </p>
      ) : loading ? (
        <div className="p-4">
          <SkeletonRows rows={3} />
        </div>
      ) : options.length === 0 ? (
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
                      <FadeText className="font-medium text-foreground">{opt.label || opt.name}</FadeText>
                      <code className="font-mono text-[0.9em] text-foreground">{opt.name}</code>
                    </div>
                  </div>
                </label>
                <span className="shrink-0 text-sm text-muted-foreground">{memberAuthMethodSummary(opt.method)}</span>
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}

function TeamDetail({ team, onBack }: { team: TeamRow; onBack: () => void }) {
  const { directory } = useAdminIdentity();
  const membersRes = useCachedGet<{ members: UserRow[] }>(directory ? null : teamMembersPath(team.id));
  const members = directory?.users.filter((u) => u.teams.includes(team.name)) ?? membersRes.data?.members ?? null;

  return (
    <div className="space-y-5">
      <PageHeader
        title={
          <span className="flex flex-wrap items-center gap-2">
            <span>{team.name}</span>
            {team.scim_managed && (
              <>
                <span aria-hidden="true" className="text-muted-foreground">
                  ·
                </span>
                <span className="text-sm font-normal text-muted-foreground">SCIM</span>
              </>
            )}
          </span>
        }
        back={{ label: "Teams", onClick: onBack }}
      />
      {directory ? (
        <TeamEditor key={team.id} team={team} onBack={onBack} />
      ) : (
        <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
          <Icon icon={InformationCircleIcon} className="mt-0.5 size-4 shrink-0" />
          <span>
            Membership for this team is owned by your identity provider / SCIM directory. Add or remove members in the
            matching identity provider group.
          </span>
        </div>
      )}

      <TeamOnboardingCard teamName={team.name} />

      <section className="min-w-0 max-w-2xl rounded-xl border border-border bg-card">
        <h2 className="border-b border-border px-4 py-3 text-sm font-semibold sm:px-5">Members</h2>
        {membersRes.error ? (
          <p role="alert" className="p-4 text-sm text-destructive">
            {membersRes.error}
          </p>
        ) : members === null ? (
          <div className="p-4">
            <SkeletonRows rows={3} />
          </div>
        ) : members.length === 0 ? (
          <p className="p-5 text-sm text-muted-foreground">This team has no members.</p>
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
                <span
                  className={`text-sm ${
                    member.role === "admin" ? "font-medium text-primary" : "text-muted-foreground"
                  }`}
                >
                  {member.role}
                </span>
                {directory && !team.scim_managed && <RemoveMember teamId={team.id} userId={member.id} />}
              </li>
            ))}
          </ul>
        )}
      </section>
    </div>
  );
}
