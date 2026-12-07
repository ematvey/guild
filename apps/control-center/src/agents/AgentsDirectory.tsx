import { useMemo, useState } from "react";
import type { ColumnDef } from "@tanstack/react-table";
import { Bot, Lock, MessagesSquare } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { DataTable } from "@guild/ui/components/data-table";
import { EmptyState } from "@guild/ui/components/empty-state";
import { relativeTime } from "../../../desktop/src/lib/relative-time";
import type { AgentsRoute } from "../../../desktop/src/views/agents/agents-route";
import { agentAccessLabel } from "../../../desktop/src/views/agents/agents-route";
import type { Agent } from "../../../desktop/src/views/agents/agents-api";
import { useAgentList } from "../../../desktop/src/views/agents/agents-store";
import { AgentStatusBadge, PageBody, ToneBadge } from "../../../desktop/src/views/agents/agent-ui";
import { PageHeader } from "../../../desktop/src/components/page-header";

export function filterAgents(agents: Agent[], query: string): Agent[] {
  const needle = query.trim().toLowerCase();
  if (needle === "") return agents;
  return agents.filter(
    (agent) =>
      agent.name.toLowerCase().includes(needle) ||
      (agent.description ?? "").toLowerCase().includes(needle) ||
      (agent.owner_label ?? "").toLowerCase().includes(needle) ||
      agent.model.toLowerCase().includes(needle) ||
      agent.visibility.includes(needle),
  );
}

/** Most recently updated first, archived last. */
export function sortAgents(agents: Agent[]): Agent[] {
  const rank = (a: Agent) => (a.status === "active" ? 0 : 1);
  return [...agents].sort((a, b) => {
    const byStatus = rank(a) - rank(b);
    if (byStatus !== 0) return byStatus;
    const at = Date.parse(a.updated_at);
    const bt = Date.parse(b.updated_at);
    return (Number.isNaN(bt) ? 0 : bt) - (Number.isNaN(at) ? 0 : at);
  });
}

export function AgentsDirectory({ onNavigate }: { onNavigate: (route: AgentsRoute) => void }) {
  // Every agent this member may see, archived ones included: the member
  // socket pushes the list on connect and on every agent change.
  const agents = useAgentList();
  const [statusFilter, setStatusFilter] = useState<"active" | "archived" | "all">("active");

  const sorted = useMemo(() => (agents === null ? null : sortAgents(agents)), [agents]);
  const activeCount = sorted ? sorted.filter((a) => a.status === "active").length : 0;
  const archivedCount = sorted ? sorted.length - activeCount : 0;

  const visible = useMemo(() => {
    if (sorted === null) return null;
    if (archivedCount === 0 || statusFilter === "all") return sorted;
    return sorted.filter((a) => (statusFilter === "active" ? a.status === "active" : a.status !== "active"));
  }, [sorted, archivedCount, statusFilter]);

  const columns = useMemo<ColumnDef<Agent, unknown>[]>(
    () => [
      {
        accessorKey: "name",
        header: "Agent",
        cell: ({ row }) => {
          const agent = row.original;
          return (
            <div className="flex min-w-0 items-start gap-3">
              <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md bg-muted text-muted-foreground">
                <MessagesSquare className="size-4" />
              </span>
              <div className="min-w-0 flex-1">
                <div className="flex min-w-0 items-center gap-2">
                  <span className="truncate font-medium text-foreground">{agent.name}</span>
                  {agent.visibility === "private" && (
                    <ToneBadge tone="neutral" title="Only the owner can see and use this agent">
                      <Lock className="size-3" />
                      Private
                    </ToneBadge>
                  )}
                </div>
                {agent.description && (
                  <p className="mt-0.5 line-clamp-1 max-w-xl text-xs text-muted-foreground">{agent.description}</p>
                )}
              </div>
            </div>
          );
        },
      },
      {
        id: "owner",
        accessorFn: (row) => row.owner_label ?? row.owner_email ?? "Unknown owner",
        header: "Owner",
        cell: ({ row }) => {
          const agent = row.original;
          const owner = agent.owner_label ?? "Unknown owner";
          const ownerEmail = agent.owner_email && agent.owner_email !== agent.owner_label ? agent.owner_email : null;
          return (
            <div className="min-w-0">
              <p className="truncate text-sm text-foreground">{owner}</p>
              {ownerEmail && <p className="truncate text-xs text-muted-foreground">{ownerEmail}</p>}
            </div>
          );
        },
      },
      {
        id: "access",
        accessorFn: (row) => agentAccessLabel(row),
        header: "Access",
        cell: ({ row }) => <span className="text-xs text-muted-foreground">{agentAccessLabel(row.original)}</span>,
      },
      {
        accessorKey: "status",
        header: "Status",
        cell: ({ row }) =>
          row.original.status === "active" ? (
            <span className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 text-xs font-medium text-emerald-700 dark:text-emerald-400">
              <span className="size-1.5 rounded-full bg-emerald-500" aria-hidden="true" />
              Active
            </span>
          ) : (
            <AgentStatusBadge status={row.original.status} />
          ),
      },
      {
        accessorKey: "updated_at",
        header: "Updated",
        cell: ({ row }) => (
          <span
            className="block whitespace-nowrap text-right text-xs tabular-nums text-muted-foreground"
            title={row.original.updated_at}
          >
            {relativeTime(row.original.updated_at)}
          </span>
        ),
      },
    ],
    [],
  );

  return (
    <div className="flex min-h-0 w-full flex-1 flex-col">
      <PageBody className="console-content">
        <PageHeader
          title="Conversations & routines"
          description="Select an Agent to inspect its conversations, scheduled routines, and access."
        />
        <DataTable
          columns={columns}
          className="console-conversations-table"
          data={visible}
          search={(agent) =>
            `${agent.name} ${agent.description ?? ""} ${agent.owner_label ?? ""} ${agent.owner_email ?? ""} ${agent.model} ${agent.visibility}`
          }
          searchPlaceholder="Search by name, owner, or access…"
          onRowClick={(agent) => onNavigate({ view: "agent", agentId: agent.id, tab: "overview" })}
          toolbarActions={
            archivedCount > 0 && (
              <div
                role="group"
                aria-label="Filter agents by status"
                className="inline-flex items-center rounded-md border border-border bg-background p-0.5"
              >
                {(
                  [
                    ["active", `Active (${activeCount})`],
                    ["archived", `Archived (${archivedCount})`],
                    ["all", `All (${sorted?.length ?? 0})`],
                  ] as const
                ).map(([value, label]) => (
                  <button
                    key={value}
                    type="button"
                    aria-pressed={statusFilter === value}
                    onClick={() => setStatusFilter(value)}
                    className={`rounded-sm px-2.5 py-1 text-xs font-medium tabular-nums transition-colors ${
                      statusFilter === value
                        ? "bg-primary text-primary-foreground"
                        : "text-muted-foreground hover:text-foreground"
                    }`}
                  >
                    {label}
                  </button>
                ))}
              </div>
            )
          }
          empty={
            archivedCount > 0 && statusFilter !== "all" ? (
              <EmptyState
                icon={Bot}
                title={`No ${statusFilter} agents`}
                hint="Switch to All to see archived and active agents."
                action={
                  <Button type="button" size="sm" variant="outline" onClick={() => setStatusFilter("all")}>
                    Show all agents
                  </Button>
                }
              />
            ) : (
              <EmptyState icon={Bot} title="No agents yet" hint="Agent definitions are configured in kagent." />
            )
          }
        />
      </PageBody>
    </div>
  );
}

/**
 * One agent as a full-width record. The row carries the name, owner,
 * description and its facts on a single line of meta text; only the
 * exceptional state (not active) gets a badge.
 */
export function AgentRow({ agent, onNavigate }: { agent: Agent; onNavigate: (route: AgentsRoute) => void }) {
  const last = agent.updated_at;
  const owner = agent.owner_label ?? "Unknown owner";
  const ownerEmail = agent.owner_email && agent.owner_email !== agent.owner_label ? agent.owner_email : null;
  return (
    <button
      type="button"
      onClick={() => onNavigate({ view: "agent", agentId: agent.id, tab: "overview" })}
      aria-label={`Open agent ${agent.name}`}
      className="flex w-full items-start gap-3 px-4 py-3 text-left sm:px-5 outline-none transition-colors hover:bg-accent/40 focus-visible:bg-accent/60"
    >
      <div className="min-w-0 flex-1">
        <div className="flex min-w-0 items-center gap-2">
          <span className="truncate text-sm font-semibold">{agent.name}</span>
          {agent.visibility === "private" && (
            <ToneBadge tone="neutral" title="Only the owner can see and use this agent">
              <Lock className="size-3" />
              Private
            </ToneBadge>
          )}
          {agent.status !== "active" && <AgentStatusBadge status={agent.status} />}
        </div>
        <p className="mt-0.5 truncate text-2xs text-muted-foreground">
          {owner}
          {ownerEmail !== null ? ` · ${ownerEmail}` : ""}
        </p>
        {agent.description && <p className="mt-1 line-clamp-2 text-xs text-muted-foreground">{agent.description}</p>}
        {agent.visibility !== "private" && (
          <p className="mt-1.5 text-2xs text-muted-foreground">{agentAccessLabel(agent)}</p>
        )}
      </div>
      <span className="shrink-0 pt-0.5 text-2xs text-muted-foreground" title={last}>
        {relativeTime(last)}
      </span>
    </button>
  );
}
