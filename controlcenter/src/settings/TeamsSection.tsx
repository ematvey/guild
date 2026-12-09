//! TeamsSection — Keycloak-owned organization groups (read-only directory).
//! Teams and team memberships are synced from Keycloak groups.

import { useMemo } from "react";
import type { ColumnDef } from "@tanstack/react-table";
import type { SectionDetailProps } from "../../../client/src/views/settings/section-nav";
import { rowDetailCodec } from "../../../client/src/views/settings/section-nav";
import { useCachedGet } from "../../../client/src/views/settings/use-cached-api";
import { SETTINGS_PATHS, teamMembersPath } from "../../../client/src/lib/api/settings";
import { Info, UsersRound } from "lucide-react";
import { DataTable } from "@guild/ui/components/data-table";
import { Badge } from "@guild/ui/components/badge";
import { SkeletonForm, SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../client/src/components/page-header";
import { EmptyState } from "@guild/ui/components/empty-state";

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
}

export default function TeamsSection({ detail = null, onDetailChange }: SectionDetailProps) {
  const teamsRes = useCachedGet<{ teams: TeamRow[] }>(SETTINGS_PATHS.teams);
  const teams = teamsRes.data?.teams ?? null;
  const error = teamsRes.error;

  const columns = useMemo<ColumnDef<TeamRow, any>[]>(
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
      <PageHeader title="Teams" description="Groups synchronized from Keycloak for shared access." />
      <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
        <Info className="mt-0.5 size-4 shrink-0" />
        <span>
          Keycloak groups own teams and team membership. Create, rename, or delete groups and manage members in
          Keycloak.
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
            hint="Teams appear here automatically when members sign in with Keycloak group claims."
          />
        }
      />
    </div>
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
          Membership for this team is owned by Keycloak. Add or remove members in the matching Keycloak group.
        </span>
      </div>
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
                <div className="min-w-0">
                  <p className="truncate font-medium">{member.email}</p>
                  {member.display_name && (
                    <p className="truncate text-xs text-muted-foreground">{member.display_name}</p>
                  )}
                </div>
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
