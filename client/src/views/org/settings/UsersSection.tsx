import { useAdminIdentity } from "./identity-store";
import { UserEditor, UserTeams } from "./DirectoryControls";
import { useMemo, useState } from "react";
import { DirectoryList } from "./DirectoryList";
import type { SectionDetailProps } from "../../settings/section-nav";
import { rowDetailCodec } from "../../settings/section-nav";
import { quantizeIso, useCachedGet } from "../../settings/use-cached-api";
import { SETTINGS_PATHS, userUsageSeriesPath } from "../../../lib/api/settings";
import { Area, AreaChart } from "recharts";
import { UserMultiple02Icon } from "@hugeicons/core-free-icons";

import { Avatar } from "@guild/ui/components/avatar";
import { ChartContainer, type ChartConfig } from "@guild/ui/components/chart";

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

function UserStatus({ user }: { user: UserRow }) {
  return (
    <>
      {user.scim_managed && <span>SCIM</span>}
      {user.identity_type === "scim" && <span className="text-amber-700 dark:text-amber-300">Pending sign-in</span>}
      {user.active === false && <span className="text-destructive">Deactivated</span>}
    </>
  );
}

interface SeriesRow {
  bucket: string;
  group: string;
  cost_usd: number;
}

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

  const selectedId = rowDetailCodec.parse(detail);
  if (selectedId === "new" && directory)
    return (
      <div className="max-w-2xl">
        <PageHeader title="New user" back={{ label: "Users", onClick: () => onDetailChange(null) }} />
        <UserEditor onBack={() => onDetailChange(null)} />
      </div>
    );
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
    <DirectoryList<UserRow>
      title="Users"
      items={users}
      error={error}
      managed={!!directory}
      onOpen={onDetailChange}
      search={(u) => [u.display_name, u.email, u.role, u.title, u.department, ...(u.teams ?? [])].join(" ")}
      sorts={{
        Name: (a, b) => (a.display_name || a.email).localeCompare(b.display_name || b.email),
        Role: (a, b) => a.role.localeCompare(b.role),
        Teams: (a, b) => (b.teams?.length ?? 0) - (a.teams?.length ?? 0),
        "Last active": (a, b) => (b.last_active_at ?? "").localeCompare(a.last_active_at ?? ""),
        "Spend · 30d": (a, b) => (spend[b.email]?.total ?? 0) - (spend[a.email]?.total ?? 0),
      }}
    >
      {(u, sort) => (
        <>
          <Avatar src={u.avatar_url} name={u.display_name} email={u.email} className="size-9 shrink-0" />
          <span className="min-w-0 flex-1">
            <FadeText className="block font-medium">{u.display_name || u.email}</FadeText>
            {u.display_name && u.display_name !== u.email && (
              <FadeText className="block text-muted-foreground">{u.email}</FadeText>
            )}
            {(u.title || u.department) && (
              <FadeText className="block text-muted-foreground">{formatOrgSubtitle(u.title, u.department)}</FadeText>
            )}
            {(u.scim_managed || u.identity_type === "scim" || u.active === false) && (
              <span className="flex flex-wrap gap-x-2 text-muted-foreground">
                <UserStatus user={u} />
              </span>
            )}
          </span>
          <span className="hidden w-1/4 text-muted-foreground @lg:block">
            <FadeText className="block">{u.teams?.length ? u.teams.join(" · ") : "No teams"}</FadeText>
          </span>
          {sort === "Spend · 30d" ? (
            <span className="shrink-0 tabular-nums text-muted-foreground">
              {seriesRes.error ? "Unavailable" : seriesRes.data ? `$${(spend[u.email]?.total ?? 0).toFixed(4)}` : "…"}
            </span>
          ) : (
            <span
              className={`w-20 text-right text-muted-foreground ${sort === "Last active" ? "" : "hidden @3xl:block"}`}
              title={formatRelativeTime(u.last_active_at).full}
            >
              {formatRelativeTime(u.last_active_at).label}
            </span>
          )}
          <span className="w-16 text-right text-muted-foreground">{u.role === "admin" ? "Admin" : "Member"}</span>
        </>
      )}
    </DirectoryList>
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
    <div className="max-w-2xl space-y-5">
      <PageHeader
        back={{ label: "Users", onClick: onBack }}
        title={
          <span className="flex items-center gap-3">
            <Avatar src={user.avatar_url} name={user.display_name} email={user.email} className="size-11 text-sm" />
            <span className="min-w-0">
              <span className="flex flex-wrap items-center gap-2">
                <FadeText>{cleanName || user.email}</FadeText>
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
      {directory && user.identity_type === "managed" && !user.scim_managed ? (
        <UserEditor key={JSON.stringify([user.id, user.display_name, user.role, user.active])} user={user} />
      ) : (
        <div className="space-y-1 text-sm text-muted-foreground">
          <p className="flex flex-wrap gap-2">
            {user.role === "admin" ? "Admin" : "Member"} · Managed by your identity provider <UserStatus user={user} />
          </p>
          {oidcRoles.length > 0 && (
            <>
              <h2 className="pt-3 font-medium text-foreground">Identity provider roles</h2>
              <p className="break-words">{visibleRoles.join(" · ")}</p>
              {hasMoreRoles && (
                <Button variant="ghost" size="sm" onClick={() => setShowAllRoles(!showAllRoles)}>
                  {showAllRoles ? "Show fewer" : "Show all roles"}
                </Button>
              )}
            </>
          )}
        </div>
      )}
      <UserTeams user={user} names={teams} />
      <section className="border-t border-border/50 pt-4 text-sm">
        <h2 className="mb-3 font-medium">Activity</h2>
        <dl className="grid grid-cols-[auto_1fr] items-center gap-x-4 gap-y-3 text-muted-foreground [&>dd]:text-right [&>dd]:text-foreground">
          {user.created_at && (
            <>
              <dt>Joined</dt>
              <dd title={joined.full}>{joined.label}</dd>
            </>
          )}
          {user.last_active_at !== undefined && (
            <>
              <dt>Last active</dt>
              <dd title={lastActive.full}>{lastActive.label}</dd>
            </>
          )}
          {user.connected_integrations !== undefined && (
            <>
              <dt>Personal integrations</dt>
              <dd>{connectedCount}</dd>
            </>
          )}
          <dt>Spend · 30 days</dt>
          <dd className="flex items-center justify-end gap-3 tabular-nums">
            {seriesLoading ? (
              <Skeleton className="h-4 w-20" />
            ) : seriesError ? (
              "Unavailable"
            ) : (
              <>
                {userSpend && <SpendSparkline points={userSpend.points} />} ${(userSpend?.total ?? 0).toFixed(4)}
              </>
            )}
          </dd>
        </dl>
      </section>
    </div>
  );
}
