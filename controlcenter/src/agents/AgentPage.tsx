import { ArrowRight, Plus } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { relativeTime } from "../../../client/src/lib/relative-time";
import { createAgentThread, type Agent, type AgentThread } from "../../../client/src/views/agents/agents-api";
import {
  AGENT_TABS,
  DEFAULT_ACTIVITY_FILTERS,
  agentAccessLabel,
  type ActivityFilters,
  type AgentTab,
  type AgentsRoute,
} from "../../../client/src/views/agents/agents-route";
import {
  AgentStatusBadge,
  ErrorState,
  InlineLoading,
  PageBody,
  TabBar,
} from "../../../client/src/views/agents/agent-ui";
import { PageHeader } from "../../../client/src/components/page-header";
import { ActivityPage } from "./ActivityPage";
import { AgentRoutinesPage } from "../../../client/src/views/agents/AgentRoutines";
import { ThreadList } from "./AgentThreadList";
import { AgentActions, AgentSettings } from "./agent-settings";
import { useAgentList, useAgentRoutines, useAgentThreads } from "../../../client/src/views/agents/agents-store";

export interface Viewer {
  id?: string;
  email: string;
  displayName?: string | null;
  role: string;
}

export function canManageAgent(agent: Agent): boolean {
  return agent.can_manage;
}

export function AgentPage({
  agentId,
  tab,
  routineId,
  filters,
  viewer,
  onNavigate,
  onOpenChat,
}: {
  agentId: string;
  tab: AgentTab;
  routineId?: string;
  filters?: ActivityFilters;
  viewer: Viewer;
  onNavigate: (route: AgentsRoute, options?: { replace?: boolean }) => void;
  onOpenChat?: (chatId: string) => void;
}) {
  // The agent row is live: the pushed agent list carries every agent this
  // member may see, so an edit, archive or visibility change repaints here.
  const agents = useAgentList();
  const agent = agents?.find((row) => row.id === agentId) ?? null;
  const error = agents !== null && agent === null ? "This agent does not exist or is not shared with you." : null;

  const manage = agent !== null && canManageAgent(agent);

  const setTab = (next: AgentTab) => {
    onNavigate(
      next === "activity"
        ? {
            view: "agent",
            agentId,
            tab: next,
            filters: DEFAULT_ACTIVITY_FILTERS,
          }
        : { view: "agent", agentId, tab: next },
    );
  };

  /** A thread has one canonical address: its chat. */
  const openThread = (thread: { id: string; chat_id: string }) => {
    if (onOpenChat) onOpenChat(thread.chat_id);
    else onNavigate({ view: "agent", agentId, tab: "threads" });
  };

  const openExistingThread = (thread: AgentThread) => {
    if ((viewer.role !== "admin" || thread.user_id === viewer.id) && onOpenChat) onOpenChat(thread.chat_id);
    else onNavigate({ view: "chat", chatId: thread.chat_id });
  };

  const newThread = async (): Promise<AgentThread | null> => {
    try {
      const row = await createAgentThread(agentId);
      openThread(row);
      return row;
    } catch {
      return null;
    }
  };

  if (error !== null) {
    return (
      <div className="flex min-h-0 w-full flex-1 flex-col">
        <PageHeader
          variant="bar"
          title="Agent"
          actions={
            <Button variant="ghost" size="sm" onClick={() => onNavigate({ view: "directory" })}>
              Agents
            </Button>
          }
        />
        <PageBody className="console-content">
          <ErrorState message={error} />
        </PageBody>
      </div>
    );
  }
  if (agent === null) {
    return (
      <div className="flex min-h-0 w-full flex-1 flex-col">
        <PageHeader variant="bar" title="Agent" />
        <PageBody className="console-content">
          <InlineLoading label="Loading agent" />
        </PageBody>
      </div>
    );
  }

  return (
    <div className="flex min-h-0 w-full flex-1 flex-col">
      <PageHeader
        variant="bar"
        back={{ label: "Conversations and routines", onClick: () => onNavigate({ view: "directory" }) }}
        title={
          <span className="flex min-w-0 items-center gap-2">
            <span className="truncate">{agent.name}</span>
            <AgentStatusBadge status={agent.status} />
          </span>
        }
        description={agent.description || undefined}
        actions={
          <>
            {tab !== "threads" && (
              <Button
                variant="outline"
                size="sm"
                onClick={() => void newThread()}
                disabled={agent.status === "deleting"}
              >
                <Plus />
                New thread
              </Button>
            )}
            {tab === "settings" && (
              <AgentActions agent={agent} manage={manage} onDeleted={() => onNavigate({ view: "directory" })} />
            )}
          </>
        }
        tabs={
          <TabBar
            label="Agent sections"
            tabs={AGENT_TABS.filter(([id]) => id !== "activity" || viewer.role === "admin").map(
              ([id, label]) =>
                [id, id === "threads" ? "Conversations" : id === "settings" ? "Access and settings" : label] as const,
            )}
            value={tab}
            onChange={setTab}
          />
        }
      />
      <PageBody className="console-content">
        {tab === "overview" && (
          <AgentOverview agent={agent} onOpenThread={openExistingThread} onNavigate={onNavigate} />
        )}
        {tab === "threads" && <ThreadList agent={agent} onOpenThread={openExistingThread} onNewThread={newThread} />}
        {tab === "routines" && (
          <AgentRoutinesPage
            agentId={agent.id}
            routineId={routineId}
            canManage={manage}
            onNavigate={onNavigate}
            onOpenChat={(chatId) => onOpenChat?.(chatId)}
          />
        )}
        {tab === "activity" && (
          <>
            <ActivityPage
              embedded
              role={viewer.role}
              agentId={agent.id}
              filters={filters ?? DEFAULT_ACTIVITY_FILTERS}
              onFiltersChange={(next, options) =>
                onNavigate({ view: "agent", agentId, tab: "activity", filters: next }, options)
              }
              onNavigate={onNavigate}
              onOpenChat={onOpenChat}
            />
          </>
        )}
        {tab === "settings" && (
          <AgentSettings
            agent={agent}
            manage={manage}
            viewer={viewer}
            onOpenChat={onOpenChat}
            onDeleted={() => onNavigate({ view: "directory" })}
          />
        )}
      </PageBody>
    </div>
  );
}

function AgentOverview({
  agent,
  onNavigate,
  onOpenThread,
}: {
  agent: Agent;
  onNavigate: (route: AgentsRoute) => void;
  onOpenThread: (thread: AgentThread) => void;
}) {
  const threads = useAgentThreads(agent.id);
  const routines = useAgentRoutines(agent.id);
  const recent = (threads.rows ?? []).slice(0, 5);
  const scheduled = routines.rows ?? [];

  return (
    <div className="grid items-start gap-5 xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
      <section className="console-panel">
        <div className="console-toolbar justify-between">
          <h2 className="text-base font-semibold">Recent conversations</h2>
          <Button
            size="sm"
            variant="ghost"
            onClick={() => onNavigate({ view: "agent", agentId: agent.id, tab: "threads" })}
          >
            All conversations <ArrowRight />
          </Button>
        </div>
        {threads.error !== null ? (
          <div className="p-4">
            <ErrorState title="Could not load conversations" message={threads.error} onRetry={threads.retry} />
          </div>
        ) : threads.rows === null ? (
          <div className="p-4">
            <InlineLoading label="Loading conversations" />
          </div>
        ) : recent.length === 0 ? (
          <p className="p-5 text-sm text-muted-foreground">No conversations yet.</p>
        ) : (
          <ul className="divide-y divide-border">
            {recent.map((thread) => (
              <li key={thread.id}>
                <button
                  type="button"
                  onClick={() => onOpenThread(thread)}
                  className="flex w-full items-center justify-between gap-3 px-4 py-3 text-left text-sm hover:bg-accent focus-visible:bg-accent sm:px-5"
                >
                  <span className="min-w-0 truncate font-medium">{thread.title || "Untitled thread"}</span>
                  <time className="shrink-0 text-xs text-muted-foreground" dateTime={thread.last_activity_at}>
                    {relativeTime(thread.last_activity_at)}
                  </time>
                </button>
              </li>
            ))}
          </ul>
        )}
      </section>

      <div className="space-y-5">
        <section className="console-panel">
          <div className="console-toolbar justify-between">
            <h2 className="text-base font-semibold">Scheduled tasks</h2>
            <Button
              size="sm"
              variant="ghost"
              onClick={() => onNavigate({ view: "agent", agentId: agent.id, tab: "routines" })}
            >
              View schedule <ArrowRight />
            </Button>
          </div>
          {routines.error !== null ? (
            <div className="p-4">
              <ErrorState title="Could not load scheduled tasks" message={routines.error} onRetry={routines.retry} />
            </div>
          ) : routines.rows === null ? (
            <div className="p-4">
              <InlineLoading label="Loading scheduled tasks" />
            </div>
          ) : scheduled.length === 0 ? (
            <p className="p-5 text-sm text-muted-foreground">No scheduled tasks.</p>
          ) : (
            <dl className="console-facts">
              <div>
                <dt>Scheduled tasks</dt>
                <dd>{scheduled.length}</dd>
              </div>
              <div>
                <dt>Enabled</dt>
                <dd>{scheduled.filter(({ enabled }) => enabled).length}</dd>
              </div>
            </dl>
          )}
        </section>
        <section className="console-panel">
          <h2 className="console-panel-heading">Workspace access</h2>
          <dl className="console-facts">
            <div>
              <dt>Visibility</dt>
              <dd>{agentAccessLabel(agent)}</dd>
            </div>
            <div>
              <dt>Maintainer</dt>
              <dd>{agent.owner_label ?? "Unknown"}</dd>
            </div>
          </dl>
        </section>
      </div>
    </div>
  );
}
