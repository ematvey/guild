import Markdown from "react-markdown";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, mdComponents, WRAP_ANYWHERE } from "../markdown";
import { useEffect, useState } from "react";
import { Clock, Loader2, Play } from "lucide-react";
import { PageHeader } from "../../components/page-header";
import { Button } from "@guild/ui/components/button";
import { nextRunLabel } from "../../lib/relative-time";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { getScheduledTaskDeliveryChat, listRoutineRuns, migrateRoutine, runRoutine, updateRoutine, type AgentRoutine, type AgentRun } from "./agents-api";
import { upsertRun, useAgentRoutines, useAgentRunUpdates } from "./agents-store";
import type { AgentsRoute } from "./agents-route";
import { ErrorState, LoadingRows, RunStatusBadge, ToneBadge } from "./agent-ui";
import { EmptyState } from "@guild/ui/components/empty-state";

const WEEKDAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];

function clock(hour: number, minute: number): string {
  return `${String(hour).padStart(2, "0")}:${String(minute).padStart(2, "0")}`;
}

/** Turns the stored five-field cron into the sentence the UI shows. The raw
 *  expression stays available in the element's title for debugging, but it is
 *  never the primary label. */
export function humanSchedule(schedule: string): string {
  const fields = schedule.trim().split(/\s+/);
  if (fields.length !== 5) return "Custom schedule";
  const [minute, hour, day, month, weekday] = fields as [string, string, string, string, string];
  if (month !== "*") return "Custom schedule";

  if (minute === "*" && hour === "*" && day === "*" && weekday === "*") {
    return "Every minute";
  }
  const minuteStep = /^\*\/(\d+)$/.exec(minute);
  if (minuteStep && hour === "*" && day === "*" && weekday === "*") {
    return `Every ${minuteStep[1]} minutes`;
  }
  const hourStep = /^\*\/(\d+)$/.exec(hour);
  if (minute === "0" && hourStep && day === "*" && weekday === "*") {
    return `Every ${hourStep[1]} hours`;
  }
  if (!/^\d+$/.test(minute) || !/^\d+$/.test(hour)) return "Custom schedule";

  const at = clock(Number(hour), Number(minute));
  if (day === "*" && weekday === "*") return `Daily at ${at}`;
  if (day === "*" && weekday === "1-5") return `Weekdays at ${at}`;
  if (day === "*" && /^[0-6]$/.test(weekday)) return `Every ${WEEKDAYS[Number(weekday)]} at ${at}`;
  if (day === "*" && /^([0-6],)+[0-6]$/.test(weekday)) {
    return `Every ${weekday
      .split(",")
      .map((value) => WEEKDAYS[Number(value)])
      .join(", ")} at ${at}`;
  }
  if (/^\d+$/.test(day) && weekday === "*") return `Monthly on day ${day} at ${at}`;
  return "Custom schedule";
}

export function scheduleLabel(routine: AgentRoutine): string {
  if (routine.kind === "once") {
    return routine.run_at
      ? `Once on ${new Date(routine.run_at).toLocaleString(undefined, {
          dateStyle: "medium",
          timeStyle: "short",
        })}`
      : "Once";
  }
  return `${humanSchedule(routine.schedule ?? "")} · ${routine.timezone}`;
}

export function AgentRoutinesPage({ agentId, routineId, routineRunId, canManage, onNavigate, onOpenChat }: {
  agentId: string;
  routineId?: string;
  routineRunId?: string;
  canManage: boolean;
  onNavigate: (route: AgentsRoute) => void;
  onOpenChat: (chatId: string) => void;
}) {
  if (routineId && routineId !== "new") {
    return (
      <RoutineDetail agentId={agentId} routineId={routineId} routineRunId={routineRunId} canManage={canManage} onNavigate={onNavigate} onOpenChat={onOpenChat} />
    );
  }
  return <RoutineList agentId={agentId} onNavigate={onNavigate} />;
}

function RoutineList({ agentId, onNavigate }: {
  agentId: string;
  onNavigate: (route: AgentsRoute) => void;
}) {
  const { rows: routines, error: loadError, retry } = useAgentRoutines(agentId);
  const work = import.meta.env.MODE !== "control";

  return (
    <>
      {work && <PageHeader variant="work" title="Scheduled tasks" />}
      <div className={work ? "work-page-content space-y-4 pb-8" : "space-y-4"}>
        {loadError !== null && <ErrorState title="Could not load scheduled tasks" message={loadError} onRetry={retry} />}
        {routines === null && loadError === null && <LoadingRows rows={3} />}
        {routines !== null && routines.length === 0 && (
          <EmptyState
            icon={Clock}
            title="No scheduled tasks yet"
            hint="Schedules are configured in kagent."
          />
        )}
        {routines !== null && routines.length > 0 && (
          <div className="overflow-hidden rounded-xl border border-border bg-card">
            {routines.map((routine) => (
              <button
                key={routine.id}
                type="button"
                onClick={() =>
                  onNavigate({
                    view: "agent",
                    agentId,
                    tab: "routines",
                    routineId: routine.id,
                  })
                }
                className="flex w-full items-center gap-3 border-b border-border px-3 py-2.5 text-left outline-none transition-colors last:border-b-0 hover:bg-accent/50"
              >
                <Clock className="size-4 shrink-0 text-muted-foreground" />
                <span className="min-w-0 flex-1">
                  <span className="flex flex-wrap items-center gap-1.5">
                    <span className="truncate text-sm font-medium">{routine.name}</span>
                    {routine.schedule_managed_by
                      ? !routine.enabled && <ToneBadge tone="neutral">Paused</ToneBadge>
                      : <ToneBadge tone="neutral">Historical</ToneBadge>}
                    {routine.kind === "once" && <ToneBadge tone="info">Reminder</ToneBadge>}
                    {routine.schedule_managed_by && <ToneBadge tone="neutral">Managed by kagent</ToneBadge>}
                  </span>
                  <span
                    className="mt-0.5 block truncate text-xs text-muted-foreground"
                    title={routine.schedule ?? undefined}
                  >
                    {scheduleLabel(routine)}
                    {routine.schedule_managed_by && routine.next_run_at ? ` · next ${nextRunLabel(routine.next_run_at)}` : ""}
                  </span>
                </span>
                {routine.last_run && routine.last_run.status !== "succeeded" && <RunStatusBadge status={routine.last_run.status} />}
              </button>
            ))}
          </div>
        )}
      </div>
    </>
  );
}

function RoutineDetail({
  agentId,
  routineId,
  routineRunId,
  canManage,
  onNavigate,
  onOpenChat,
}: {
  agentId: string;
  routineId: string;
  routineRunId?: string;
  canManage: boolean;
  onNavigate: (routes: AgentsRoute) => void;
  onOpenChat: (chatId: string) => void;
}) {
  // The routine comes from the agent's pushed routines; its run history is
  // seeded once and then follows every pushed run of this routine.
  const { rows: routines, error: loadError, retry } = useAgentRoutines(agentId);
  const routine = routines?.find((row) => row.id === routineId) ?? null;
  const error = loadError ?? (routines !== null && routine === null ? "This scheduled task no longer exists." : null);
  const [runs, setRuns] = useState<AgentRun[] | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [running, setRunning] = useState(false);
  const [migrating, setMigrating] = useState(false);
  const [openingDelivery, setOpeningDelivery] = useState(false);
  const [deliveryMessage, setDeliveryMessage] = useState<string | null>(null);

  useEffect(() => {
    let live = true;
    setRuns(null);
    void listRoutineRuns(agentId, routineId)
      .catch(() => [] as AgentRun[])
      .then((rows) => {
        if (!live) return;
        setRuns((pushed) => (pushed ?? []).reduce((all, run) => upsertRun(all, run), rows));
      });
    return () => {
      live = false;
    };
  }, [agentId, routineId]);

  useAgentRunUpdates((run) => {
    if (run.routine_id !== routineId) return;
    setRuns((rows) => upsertRun(rows ?? [], run));
  });

  const runNow = async () => {
    setRunning(true);
    setActionError(null);
    try {
      const { chat_id } = await runRoutine(agentId, routineId);
      if (chat_id) onOpenChat(chat_id);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not run the scheduled task.");
    } finally {
      setRunning(false);
    }
  };

  const migrateNow = async () => {
    setMigrating(true);
    setActionError(null);
    try {
      await migrateRoutine(agentId, routineId);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not migrate the scheduled task to kagent.");
    } finally {
      setMigrating(false);
    }
  };

  const changeDelivery = async (delivery: AgentRoutine["delivery"]) => {
    setActionError(null);
    setDeliveryMessage(null);
    try {
      await updateRoutine(agentId, routineId, { delivery });
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not change where the task sends messages.");
    }
  };

  const openDeliveryChat = async () => {
    setOpeningDelivery(true);
    setActionError(null);
    setDeliveryMessage(null);
    try {
      const { chat_id } = await getScheduledTaskDeliveryChat(agentId, routineId);
      if (chat_id) onOpenChat(chat_id);
      else setDeliveryMessage("This task has not delivered any messages to this destination yet.");
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not open the delivery chat.");
    } finally {
      setOpeningDelivery(false);
    }
  };

  const work = import.meta.env.MODE !== "control";
  const destinations = { label: "Scheduled tasks", onClick: () => onNavigate({ view: "agent", agentId, tab: "routines" }) } as const;
  const header = (
    <PageHeader variant={work ? "work" : "bar"} title={routine?.name ?? destinations.label} back={destinations} />
  );

  if (error !== null || routine === null) {
    return (
      <>
        {header}
        <div className={work ? "work-page-content pt-3" : "pt-3"}>
          {error !== null
            ? <ErrorState message={error} onRetry={loadError !== null ? retry : undefined} />
            : <LoadingRows rows={3} />}
        </div>
      </>
    );
  }

  const formatDate = (date: string) => new Date(date).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });

  if (routineRunId) {
    const run = runs?.find((item) => item.id === routineRunId);
    const date = run?.started_at ?? run?.created_at;
    return (
      <>
        <PageHeader variant="work" title={date ? formatDate(date) : "Run"}
          back={{ label: routine.name, onClick: () => onNavigate({ view: "agent", agentId, tab: "routines", routineId }) }} />
        <div className="work-page-content space-y-3 pb-8 pt-3">
          {runs === null ? <LoadingRows rows={2} /> : run ? (
            <>
              {run.status !== "succeeded" && <RunStatusBadge status={run.status} />}
              {(run.error_message || run.summary) && (
                <div className={`${MD_CLASS} ${MD_TABLE_CLASS} ${WRAP_ANYWHERE}`}>
                  <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents}>{run.error_message || run.summary || ""}</Markdown>
                </div>
              )}
            </>
          ) : <ErrorState message="This run is unavailable." />}
        </div>
      </>
    );
  }

  return (
    <>
      {header}
      <div className={work ? "work-page-content space-y-6 pb-8 pt-3" : "space-y-6 py-3"}>
        <div className="flex flex-wrap items-start justify-between gap-4">
          <dl className="flex flex-wrap gap-x-8 gap-y-3">
            <div>
              <dt className="text-muted-foreground">Schedule</dt>
              <dd className="mt-1 flex flex-wrap items-center gap-2" title={routine.schedule ?? undefined}>
                {scheduleLabel(routine)}
                {routine.schedule_managed_by
                  ? !routine.enabled && <ToneBadge tone="neutral">Paused</ToneBadge>
                  : <ToneBadge tone="neutral">Historical</ToneBadge>}
              </dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Next run</dt>
              <dd className="mt-1">{routine.schedule_managed_by && routine.next_run_at ? nextRunLabel(routine.next_run_at) : "Not scheduled"}</dd>
            </div>
          </dl>
          {canManage && routine.schedule_managed_by === "kagent" && (
            <div className="flex items-center gap-1">
              <Button variant="outline" onClick={() => void runNow()} disabled={running}>
                {running ? <Loader2 className="animate-spin" /> : <Play />}
                Run now
              </Button>
            </div>
          )}
          {canManage && !routine.schedule_managed_by && routine.kind === "cron" && (
            <div className="flex items-center gap-1">
              <Button variant="outline" onClick={() => void migrateNow()} disabled={migrating}>
                {migrating && <Loader2 className="animate-spin" />}
                Migrate to kagent
              </Button>
            </div>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-2.5">
          <label htmlFor="routine-delivery" className="text-muted-foreground">Messages go to</label>
          <Select value={routine.delivery} disabled={!canManage}
            onValueChange={(value) => void changeDelivery(value as AgentRoutine["delivery"])}>
            <SelectTrigger id="routine-delivery" className="w-fit max-w-full">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="thread">One chat for this task</SelectItem>
              <SelectItem value="new_chat">A new chat for each message</SelectItem>
            </SelectContent>
          </Select>
          <Button variant="ghost" onClick={() => void openDeliveryChat()} disabled={openingDelivery}>
            {openingDelivery && <Loader2 className="animate-spin" />}
            Open
          </Button>
          {deliveryMessage && <p role="status" className="basis-full text-muted-foreground">{deliveryMessage}</p>}
        </div>

        <div className="space-y-2">
          <h2 className="text-muted-foreground">Prompt</h2>
          <div className={`space-y-3 leading-relaxed ${MD_CLASS} ${MD_TABLE_CLASS} ${WRAP_ANYWHERE}`}>
            <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents}>{routine.prompt}</Markdown>
          </div>
        </div>

        {actionError !== null && <p role="alert" className="text-destructive">{actionError}</p>}

        <section aria-label="Run history" className="space-y-2 border-t border-border pt-4">
          <h2 className="font-semibold">Run history</h2>
          {runs === null ? (
            <LoadingRows rows={2} />
          ) : runs.length === 0 ? (
            <p className="text-sm text-muted-foreground">This task has not run yet.</p>
          ) : (
            <ul className="divide-y divide-border">
              {runs.map((run) => {
                const date = run.started_at ?? run.created_at;
                return (
                  <li key={run.id}>
                    <button type="button"
                      className="flex w-full items-center justify-between gap-3 rounded-md px-2 py-2.5 text-left hover:bg-accent focus-visible:ring-1 focus-visible:ring-ring"
                      onClick={() => onNavigate(work
                        ? { view: "agent", agentId, tab: "routines", routineId, routineRunId: run.id }
                        : { view: "run", runId: run.id })}>
                      <time dateTime={date}>{formatDate(date)}</time>
                      {run.status !== "succeeded" && <RunStatusBadge status={run.status} />}
                    </button>
                  </li>
                );
              })}
            </ul>
          )}
        </section>
      </div>
    </>
  );
}
