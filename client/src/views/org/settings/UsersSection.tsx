import { useAdminIdentity } from "./identity-store";
import { UserEditor } from "./DirectoryControls";
import { useMemo, useState } from "react";
import type { ColumnDef } from "@tanstack/react-table";
import type { SectionDetailProps } from "../../settings/section-nav";
import { rowDetailCodec } from "../../settings/section-nav";
import { quantizeIso, useCachedGet } from "../../settings/use-cached-api";
import { SETTINGS_PATHS, userUsageSeriesPath } from "../../../lib/api/settings";
import { Area, AreaChart } from "recharts";
import { InformationCircleIcon, Plug01Icon, UserMultiple02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar, UserIdentity } from "@guild/ui/components/avatar";
import { ChartContainer, type ChartConfig } from "@guild/ui/components/chart";
import { DataTable } from "@guild/ui/components/data-table";
import { Button } from "@guild/ui/components/button";
import { Skeleton, SkeletonForm } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../components/page-header";
import { EmptyState } from "@guild/ui/components/empty-state";
import { FadeText } from "@guild/ui/components/fade-text";

interface UserRow {
  id: string;
  email: string;
  role: string;
  identity_type: string;
  active?: boolean;
  external_id?: string | null;
  display_name?: string | null;
  given_name?: string | null;
  family_name?: string | null;
  title?: string | null;
  department?: string | null;
  avatar_url?: string | null;
  scim_managed?: boolean;
  teams?: string[];
  oidc_roles?: string[];
  connected_integrations?: number;
  last_active_at?: string | null;
  created_at?: string;
}

function formatOrgSubtitle(title?: string | null, department?: string | null): string {
  return [title, department]
    .map((value) => (value ?? "").trim())
    .filter(Boolean)
    .join(" · ");
}

function UserStatusBadges({ user }: { user: UserRow }) {
  const showScim = Boolean(user.scim_managed);
  const showPending = user.identity_type === "scim";
  const showDeactivated = user.active === false;
  if (!showScim && !showPending && !showDeactivated) return null;
  return (
    <>
      {showScim && (
        <>
          <span aria-hidden="true" className="text-muted-foreground">
            ·
          </span>
          <span className="text-sm text-muted-foreground">SCIM</span>
        </>
      )}
      {showPending && (
        <>
          <span aria-hidden="true" className="text-muted-foreground">
            ·
          </span>
          <span className="text-sm text-amber-700 dark:text-amber-300">Pending sign-in</span>
        </>
      )}
      {showDeactivated && (
        <>
          <span aria-hidden="true" className="text-muted-foreground">
            ·
          </span>
          <span className="text-sm text-destructive">Deactivated</span>
        </>
      )}
    </>
  );
}

interface SeriesRow {
  bucket: string;
  group: string;
  cost_usd: number;
}

const MAX_INLINE_TEAMS = 3;
const INITIAL_VISIBLE_ROLES = 24;

function formatRelativeTime(iso?: string | null): { label: string; full?: string } {
  if (!iso) return { label: "Never" };
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) return { label: "Never" };
  const full = new Date(ms).toLocaleString();
  const diffSec = Math.max(0, Math.floor((Date.now() - ms) / 1000));
  if (diffSec < 60) return { label: "Just now", full };
  if (diffSec < 3600) return { label: `${Math.floor(diffSec / 60)}m ago`, full };
  if (diffSec < 86_400) return { label: `${Math.floor(diffSec / 3600)}h ago`, full };
  if (diffSec < 30 * 86_400) return { label: `${Math.floor(diffSec / 86_400)}d ago`, full };
  if (diffSec < 365 * 86_400) return { label: `${Math.floor(diffSec / (30 * 86_400))}mo ago`, full };
  return { label: `${Math.floor(diffSec / (365 * 86_400))}y ago`, full };
}

function formatDate(iso?: string | null): { label: string; full?: string } {
  if (!iso) return { label: "—" };
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) return { label: "—" };
  const date = new Date(ms);
  return {
    label: date.toLocaleDateString(undefined, { year: "numeric", month: "short", day: "numeric" }),
    full: date.toLocaleString(),
  };
}

const sparkConfig = {
  cost: { label: "Spend", color: "var(--primary)" },
} satisfies ChartConfig;

function SpendSparkline({ points }: { points: { bucket: string; cost: number }[] }) {
  if (points.length === 0) return null;
  return (
    <ChartContainer config={sparkConfig} className="aspect-auto h-7 w-20">
      <AreaChart data={points} margin={{ top: 2, bottom: 2, left: 0, right: 0 }}>
        <Area
          dataKey="cost"
          type="monotone"
          stroke="var(--color-cost)"
          fill="var(--color-cost)"
          fillOpacity={0.25}
          strokeWidth={1}
        />
      </AreaChart>
    </ChartContainer>
  );
}

function RoleBadge({ role }: { role: string }) {
  return (
    <span className={`text-sm ${role === "admin" ? "font-medium text-primary" : "text-muted-foreground"}`}>{role}</span>
  );
}

export default function UsersSection({ detail = null, onDetailChange }: SectionDetailProps) {
  const { directory } = useAdminIdentity();
  const usersRes = useCachedGet<{ users: UserRow[] }>(directory ? null : SETTINGS_PATHS.users);
  const users = directory?.users ?? usersRes.data?.users ?? null;
  const error = usersRes.error;
  const seriesPath = useMemo(() => {
    const from = quantizeIso(600_000, Date.now() - 30 * 24 * 3_600_000);
    const to = quantizeIso(600_000, Date.now() + 600_000);
    return userUsageSeriesPath(from, to);
  }, []);
  const seriesRes = useCachedGet<{ rows: SeriesRow[] }>(seriesPath);
  const spend = useMemo(() => {
    const map: Record<string, { points: { bucket: string; cost: number }[]; total: number }> = {};
    for (const row of seriesRes.data?.rows ?? []) {
      const e = map[row.group] ?? { points: [], total: 0 };
      e.points.push({ bucket: row.bucket, cost: row.cost_usd });
      e.total += row.cost_usd;
      map[row.group] = e;
    }
    return map;
  }, [seriesRes.data]);

  const columns = useMemo<ColumnDef<UserRow, any>[]>(
    () => [
      {
        id: "member",
        accessorFn: (u) => (u.display_name || u.email).toLowerCase(),
        header: "Member",
        cell: ({ row }) => {
          const user = row.original;
          const subtitle = formatOrgSubtitle(user.title, user.department);
          const hasBadges = Boolean(user.scim_managed) || user.identity_type === "scim" || user.active === false;
          return (
            <div className={user.active === false ? "space-y-1 opacity-70" : "space-y-1"}>
              <UserIdentity name={user.display_name} email={user.email} avatarUrl={user.avatar_url} size="md" />
              {subtitle && (
                <FadeText as="p" className="pl-10 text-sm text-muted-foreground">
                  {subtitle}
                </FadeText>
              )}
              {hasBadges && (
                <div className="flex flex-wrap items-center gap-1 pl-10">
                  <UserStatusBadges user={user} />
                </div>
              )}
            </div>
          );
        },
      },
      {
        accessorKey: "role",
        header: "Role",
        cell: ({ row }) => <RoleBadge role={row.original.role} />,
      },
      {
        id: "teams",
        accessorFn: (u) => (u.teams ?? []).join(", "),
        header: "Teams",
        cell: ({ row }) => {
          const teams = row.original.teams ?? [];
          if (teams.length === 0) {
            return <span className="text-muted-foreground">—</span>;
          }
          const visible = teams.slice(0, MAX_INLINE_TEAMS);
          const overflow = teams.slice(MAX_INLINE_TEAMS);
          return (
            <span title={overflow.length > 0 ? teams.join(", ") : undefined} className="text-sm text-muted-foreground">
              {visible.join(", ")}
              {overflow.length > 0 ? ` +${overflow.length}` : ""}
            </span>
          );
        },
      },
      {
        id: "connections",
        accessorFn: (u) => u.connected_integrations ?? 0,
        header: "Connections",
        cell: ({ row }) => {
          const count = row.original.connected_integrations ?? 0;
          if (count <= 0) {
            return <span className="text-muted-foreground">—</span>;
          }
          return (
            <span className="inline-flex items-center gap-1 text-sm tabular-nums text-muted-foreground">
              <Icon icon={Plug01Icon} className="size-3.5" />
              {count} personal
            </span>
          );
        },
      },
      {
        id: "last_active_at",
        accessorFn: (u) => (u.last_active_at ? Date.parse(u.last_active_at) || 0 : 0),
        header: "Last active",
        cell: ({ row }) => {
          const rel = formatRelativeTime(row.original.last_active_at);
          return (
            <span className="whitespace-nowrap text-sm text-muted-foreground" title={rel.full}>
              {rel.label}
            </span>
          );
        },
      },
      {
        id: "spend",
        accessorFn: (u) => spend[u.email]?.total ?? 0,
        header: "Spend · 30d",
        cell: ({ row }) => (
          <div className="flex items-center justify-end gap-2 tabular-nums text-muted-foreground">
            {seriesRes.data === null && !seriesRes.error ? (
              <Skeleton className="h-3 w-24" />
            ) : seriesRes.error ? (
              <span title={seriesRes.error}>Unavailable</span>
            ) : (
              <SpendSparkline points={spend[row.original.email]?.points ?? []} />
            )}
            {spend[row.original.email] && <span>${spend[row.original.email].total.toFixed(4)}</span>}
          </div>
        ),
      },
    ],
    [spend, seriesRes.data, seriesRes.error],
  );

  const selectedId = rowDetailCodec.parse(detail);

  if (selectedId !== null && selectedId !== "new") {
    if (users === null) {
      if (error) {
        return (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        );
      }
      return <SkeletonForm />;
    }
    const user = users.find((u) => u.id === selectedId) ?? null;
    if (!user) {
      return (
        <div>
          <PageHeader title="Users" back={{ label: "Users", onClick: () => onDetailChange(null) }} />
          <EmptyState
            title="User not found"
            hint="This member is no longer in the workspace directory."
            icon={UserMultiple02Icon}
          />
        </div>
      );
    }
    return (
      <UserDetail
        user={user}
        userSpend={spend[user.email]}
        seriesLoading={seriesRes.data === null && !seriesRes.error}
        seriesError={seriesRes.error}
        onBack={() => onDetailChange(null)}
      />
    );
  }

  return (
    <div className="space-y-4">
      <PageHeader
        title="Users"
        description={
          directory
            ? "Manage Guild accounts and administrator access."
            : "Organization members synchronized from your identity provider or SCIM directory."
        }
      />
      {directory ? (
        <UserEditor />
      ) : (
        <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
          <Icon icon={InformationCircleIcon} className="mt-0.5 size-4 shrink-0" />
          <span>
            Your identity provider / SCIM directory owns user accounts, passwords, and administrator roles. Add,
            deactivate, or adjust member roles in your identity provider.
          </span>
        </div>
      )}
      {error && <p className="text-sm text-destructive">{error}</p>}
      <DataTable
        columns={columns}
        data={users}
        search={(u) =>
          `${u.display_name ?? ""} ${u.email} ${u.role} ${u.title ?? ""} ${u.department ?? ""} ${(u.teams ?? []).join(" ")}`
        }
        searchPlaceholder="Search users by name, email, role, title, department, or team…"
        onRowClick={(u) => onDetailChange(rowDetailCodec.format(u.id))}
        empty={
          <EmptyState
            icon={UserMultiple02Icon}
            title="No users yet"
            hint={
              directory
                ? "Create an entry above or change the search."
                : "Members appear here after signing in with your identity provider or provisioning via SCIM."
            }
          />
        }
      />
    </div>
  );
}

function UserDetail({
  user,
  userSpend,
  seriesLoading,
  seriesError,
  onBack,
}: {
  user: UserRow;
  userSpend?: { points: { bucket: string; cost: number }[]; total: number };
  seriesLoading: boolean;
  seriesError: string | null;
  onBack: () => void;
}) {
  const { directory } = useAdminIdentity();
  const [showAllRoles, setShowAllRoles] = useState(false);

  const cleanName = (user.display_name ?? "").trim();
  const hasDistinctName = Boolean(cleanName) && cleanName.toLowerCase() !== user.email.toLowerCase();
  const subtitle = formatOrgSubtitle(user.title, user.department);
  const joined = formatDate(user.created_at);
  const lastActive = formatRelativeTime(user.last_active_at);
  const connectedCount = user.connected_integrations ?? 0;
  const teams = user.teams ?? [];
  const oidcRoles = user.oidc_roles ?? [];
  const visibleRoles = showAllRoles ? oidcRoles : oidcRoles.slice(0, INITIAL_VISIBLE_ROLES);
  const hasMoreRoles = oidcRoles.length > INITIAL_VISIBLE_ROLES;

  return (
    <div className="space-y-5">
      <PageHeader
        back={{ label: "Users", onClick: onBack }}
        title={
          <span className="flex items-center gap-3">
            <Avatar src={user.avatar_url} name={user.display_name} email={user.email} className="size-11 text-sm" />
            <span className="min-w-0">
              <span className="flex flex-wrap items-center gap-2">
                <FadeText>{cleanName || user.email}</FadeText>
                <RoleBadge role={user.role} />
                <UserStatusBadges user={user} />
              </span>
              {hasDistinctName && (
                <FadeText className="mt-0.5 block text-sm font-normal tracking-normal text-muted-foreground">
                  {user.email}
                </FadeText>
              )}
              {subtitle && (
                <FadeText className="mt-0.5 block text-sm font-normal tracking-normal text-muted-foreground">
                  {subtitle}
                </FadeText>
              )}
            </span>
          </span>
        }
      />
      {directory ? (
        <UserEditor key={user.id} user={user} />
      ) : (
        <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
          <Icon icon={InformationCircleIcon} className="mt-0.5 size-4 shrink-0" />
          <span>
            User accounts, credentials, and admin roles are owned by your identity provider / SCIM directory. Update
            this member&apos;s role or access in your identity provider; changes apply on their next sign-in, token
            refresh, or SCIM sync.
          </span>
        </div>
      )}

      <section className="min-w-0 max-w-3xl rounded-xl border border-border bg-card">
        <dl className="grid gap-x-6 gap-y-4 px-4 py-4 text-sm sm:grid-cols-2 sm:px-5 [&>div>dd]:mt-1 [&>div>dd]:break-words [&>div>dd]:font-medium [&>div>dt]:text-muted-foreground">
          <div>
            <dt>Email</dt>
            <dd>{user.email}</dd>
          </div>
          <div>
            <dt>Role</dt>
            <dd>
              <RoleBadge role={user.role} />
            </dd>
          </div>
          <div>
            <dt>Status</dt>
            <dd className="flex flex-wrap items-center gap-1.5 text-sm">
              {user.active === false ? (
                <span className="font-medium text-destructive">Deactivated</span>
              ) : (
                <span>Active</span>
              )}
              {user.identity_type === "scim" && (
                <>
                  <span aria-hidden="true" className="text-muted-foreground">
                    ·
                  </span>
                  <span className="text-amber-700 dark:text-amber-300">Pending sign-in</span>
                </>
              )}
            </dd>
          </div>
          {user.title && (
            <div>
              <dt>Title</dt>
              <dd>{user.title}</dd>
            </div>
          )}
          {user.department && (
            <div>
              <dt>Department</dt>
              <dd>{user.department}</dd>
            </div>
          )}
          <div>
            <dt>Sign-in provider</dt>
            <dd>{user.identity_type || "oidc"}</dd>
          </div>
          <div>
            <dt>Joined</dt>
            <dd title={joined.full}>{joined.label}</dd>
          </div>
          <div>
            <dt>Last active</dt>
            <dd title={lastActive.full}>{lastActive.label}</dd>
          </div>
          <div>
            <dt>Connected personal integrations</dt>
            <dd className="tabular-nums">
              {connectedCount > 0 ? (
                <span className="inline-flex items-center gap-1 text-sm text-muted-foreground">
                  <Icon icon={Plug01Icon} className="size-3.5 text-muted-foreground" />
                  {connectedCount} personal
                </span>
              ) : (
                <span className="font-normal text-muted-foreground">None</span>
              )}
            </dd>
          </div>
          <div>
            <dt>Spend (30d)</dt>
            <dd className="tabular-nums">
              {seriesLoading ? (
                <Skeleton className="h-4 w-20" />
              ) : seriesError ? (
                <span className="font-normal text-muted-foreground" title={seriesError}>
                  Unavailable
                </span>
              ) : (
                `$${(userSpend?.total ?? 0).toFixed(4)}`
              )}
            </dd>
          </div>
        </dl>
      </section>

      <section className="min-w-0 max-w-3xl rounded-xl border border-border bg-card">
        <div className="flex items-center justify-between gap-2 border-b border-border px-4 py-3 sm:px-5">
          <h2 className="text-sm font-semibold">Teams</h2>
          {teams.length > 0 && <span className="tabular-nums text-sm text-muted-foreground">{teams.length}</span>}
        </div>
        <div className="px-4 py-4 sm:px-5">
          {teams.length === 0 ? (
            <p className="text-sm text-muted-foreground">No team memberships.</p>
          ) : (
            <p className="text-sm text-foreground">{teams.join(" · ")}</p>
          )}
        </div>
      </section>

      <section className="min-w-0 max-w-3xl rounded-xl border border-border bg-card">
        <div className="flex items-center justify-between gap-2 border-b border-border px-4 py-3 sm:px-5">
          <h2 className="text-sm font-semibold">Identity Provider Roles</h2>
          <span className="tabular-nums text-sm text-muted-foreground">{oidcRoles.length}</span>
        </div>
        <div className="space-y-3 px-4 py-4 sm:px-5">
          {oidcRoles.length === 0 ? (
            <p className="text-sm text-muted-foreground">No identity provider roles synced.</p>
          ) : (
            <>
              <p className="flex flex-wrap items-center gap-x-1.5 gap-y-1 font-mono text-sm text-foreground">
                {visibleRoles.map((role, idx) => (
                  <span key={role} className="inline-flex items-center gap-1.5">
                    {idx > 0 && (
                      <span aria-hidden="true" className="font-sans text-muted-foreground">
                        ·
                      </span>
                    )}
                    <span>{role}</span>
                  </span>
                ))}
              </p>
              {hasMoreRoles && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="h-7 px-2 text-sm text-muted-foreground"
                  onClick={() => setShowAllRoles((prev) => !prev)}
                >
                  {showAllRoles ? "Show fewer" : `Show all ${oidcRoles.length}`}
                </Button>
              )}
            </>
          )}
        </div>
      </section>
    </div>
  );
}
