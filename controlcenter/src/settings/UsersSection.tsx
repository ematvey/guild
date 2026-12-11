//! UsersSection — Identity-provider-owned organization members (read-only directory).
//! User accounts, credentials, and administrator roles are managed in your identity provider.

import { useMemo } from "react";
import type { ColumnDef } from "@tanstack/react-table";
import type { SectionDetailProps } from "../../../client/src/views/settings/section-nav";
import { rowDetailCodec } from "../../../client/src/views/settings/section-nav";
import { quantizeIso, useCachedGet } from "../../../client/src/views/settings/use-cached-api";
import { SETTINGS_PATHS, userUsageSeriesPath } from "../../../client/src/lib/api/settings";
import { Area, AreaChart } from "recharts";
import { Info, Users } from "lucide-react";
import { ChartContainer, type ChartConfig } from "@guild/ui/components/chart";
import { DataTable } from "@guild/ui/components/data-table";
import { Badge } from "@guild/ui/components/badge";
import { Skeleton, SkeletonForm } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../../client/src/components/page-header";
import { EmptyState } from "@guild/ui/components/empty-state";

interface UserRow {
  id: string;
  email: string;
  role: string;
  identity_type: string;
  display_name?: string | null;
}

interface SeriesRow {
  bucket: string;
  group: string;
  cost_usd: number;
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
    <Badge
      variant="outline"
      className={
        role === "admin"
          ? "border-transparent bg-primary/10 text-primary"
          : "border-transparent bg-accent text-muted-foreground"
      }
    >
      {role}
    </Badge>
  );
}

export default function UsersSection({ detail = null, onDetailChange }: SectionDetailProps) {
  const usersRes = useCachedGet<{ users: UserRow[] }>(SETTINGS_PATHS.users);
  const users = usersRes.data?.users ?? null;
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
        accessorKey: "email",
        header: "Email",
        cell: ({ row }) => (
          <div className="min-w-0">
            <p className="truncate font-medium">{row.original.email}</p>
            <p className="text-xs text-muted-foreground">
              {row.original.display_name ? `${row.original.display_name} · ` : ""}
              {row.original.identity_type || "oidc"}
            </p>
          </div>
        ),
      },
      {
        accessorKey: "role",
        header: "Role",
        cell: ({ row }) => <RoleBadge role={row.original.role} />,
      },
      {
        id: "spend",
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
          <EmptyState title="User not found" hint="This member is no longer in the workspace directory." icon={Users} />
        </div>
      );
    }
    const userSpend = spend[user.email];
    return (
      <div className="space-y-5">
        <PageHeader
          title={user.display_name || user.email}
          description={user.display_name ? user.email : undefined}
          back={{ label: "Users", onClick: () => onDetailChange(null) }}
        />
        <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
          <Info className="mt-0.5 size-4 shrink-0" />
          <span>
            User accounts, credentials, and admin roles are owned by your identity provider. Update this member&apos;s
            role or access in your identity provider; changes apply on their next sign-in or token refresh.
          </span>
        </div>
        <section className="console-panel max-w-2xl">
          <dl className="console-facts">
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
              <dt>Sign-in provider</dt>
              <dd>{user.identity_type || "oidc"}</dd>
            </div>
            {userSpend && (
              <div>
                <dt>Spend (30d)</dt>
                <dd className="tabular-nums">${userSpend.total.toFixed(4)}</dd>
              </div>
            )}
          </dl>
        </section>
      </div>
    );
  }

  return (
    <div className="space-y-4">
      <PageHeader title="Users" description="Organization members synchronized from your identity provider." />
      <div className="flex items-start gap-2.5 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground">
        <Info className="mt-0.5 size-4 shrink-0" />
        <span>
          Your identity provider owns user accounts, passwords, and administrator roles. Add or remove members and
          adjust roles in your identity provider.
        </span>
      </div>
      {error && <p className="text-sm text-destructive">{error}</p>}
      <DataTable
        columns={columns}
        className="console-users-table"
        data={users}
        search={(u) => `${u.email} ${u.display_name ?? ""} ${u.role}`}
        searchPlaceholder="Search users…"
        onRowClick={(u) => onDetailChange(rowDetailCodec.format(u.id))}
        empty={
          <EmptyState
            icon={Users}
            title="No users yet"
            hint="Members appear here after signing in with your identity provider."
          />
        }
      />
    </div>
  );
}
