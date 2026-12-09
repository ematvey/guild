import Markdown from "react-markdown";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, mdComponents, WRAP_ANYWHERE } from "../markdown";
import { useCallback, useEffect, useState } from "react";
import { AlertTriangle, Clock, Loader2, Pause, Pencil, Play, Plus, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { PageHeader } from "../../components/page-header";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@guild/ui/components/alert-dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { EmptyState } from "@guild/ui/components/empty-state";
import { nextRunLabel } from "../../lib/relative-time";
import {
  createMemberRoutine,
  deleteMemberRoutine,
  getScheduledTaskDeliveryChat,
  listMemberRoutineRuns,
  listMemberRoutines,
  listRoutineRuns,
  pauseMemberRoutine,
  resumeMemberRoutine,
  runMemberRoutine,
  runRoutine,
  updateMemberRoutine,
  updateRoutine,
  type AgentRoutine,
  type AgentRun,
  type MemberRoutineInput,
} from "./agents-api";
import { upsertRun, useAgentRoutines, useAgentRunUpdates } from "./agents-store";
import type { AgentsRoute } from "./agents-route";
import { ErrorState, LoadingRows, RunStatusBadge, ToneBadge } from "./agent-ui";

const WEEKDAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];

const SCHEDULE_PRESETS = [
  { label: "Daily at 09:00", cron: "0 9 * * *" },
  { label: "Weekdays at 09:00", cron: "0 9 * * 1-5" },
  { label: "Every Monday at 09:00", cron: "0 9 * * 1" },
  { label: "Every hour", cron: "0 * * * *" },
  { label: "Every 30 minutes", cron: "*/30 * * * *" },
] as const;

function defaultTimezone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  } catch {
    return "UTC";
  }
}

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

export function isAutoPaused(routine: AgentRoutine): boolean {
  return !routine.enabled && (Boolean(routine.auto_paused_at) || (routine.consecutive_failures ?? 0) >= 3);
}

function useRoutinesSource(agentId: string, memberOwned: boolean) {
  const agentSlice = useAgentRoutines(agentId);
  const [memberRows, setMemberRows] = useState<AgentRoutine[] | null>(null);
  const [memberError, setMemberError] = useState<string | null>(null);

  const loadMember = useCallback(() => {
    setMemberError(null);
    void listMemberRoutines()
      .then((rows) => setMemberRows(rows))
      .catch((err: unknown) => {
        setMemberError(err instanceof Error ? err.message : "Could not load scheduled tasks.");
      });
  }, []);

  useEffect(() => {
    if (!memberOwned) return;
    loadMember();
  }, [memberOwned, loadMember]);

  // Keep member list fresh when routine run frames arrive on the member socket.
  useAgentRunUpdates((run) => {
    if (!memberOwned || !run.routine_id) return;
    setMemberRows((prev) => (prev ? prev.map((r) => (r.id === run.routine_id ? { ...r, last_run: run } : r)) : prev));
  });

  if (memberOwned) {
    return {
      rows: memberRows,
      error: memberError,
      retry: loadMember,
      upsertLocal: (next: AgentRoutine) =>
        setMemberRows((prev) => {
          const list = prev ?? [];
          const idx = list.findIndex((item) => item.id === next.id);
          return idx >= 0 ? list.map((item, i) => (i === idx ? next : item)) : [next, ...list];
        }),
      removeLocal: (id: string) => setMemberRows((prev) => (prev ? prev.filter((item) => item.id !== id) : prev)),
    };
  }

  return {
    rows: agentSlice.rows,
    error: agentSlice.error,
    retry: agentSlice.retry,
    upsertLocal: () => {},
    removeLocal: () => {},
  };
}

export function AgentRoutinesPage({
  agentId,
  routineId,
  routineRunId,
  memberOwned = false,
  canManage,
  onNavigate,
  onOpenChat,
}: {
  agentId: string;
  routineId?: string;
  routineRunId?: string;
  /** True when managing Member-owned Routines via `/api/v1/routines*`. */
  memberOwned?: boolean;
  canManage: boolean;
  onNavigate: (route: AgentsRoute) => void;
  onOpenChat: (chatId: string) => void;
}) {
  const source = useRoutinesSource(agentId, memberOwned);

  if (routineId === "new" && canManage) {
    return (
      <RoutineFormPage
        agentId={agentId}
        onCancel={() => onNavigate({ view: "agent", agentId, tab: "routines" })}
        onSaved={(created) => {
          source.upsertLocal(created);
          onNavigate({ view: "agent", agentId, tab: "routines", routineId: created.id });
        }}
      />
    );
  }
  if (routineId && routineId !== "new") {
    return (
      <RoutineDetail
        agentId={agentId}
        routineId={routineId}
        routineRunId={routineRunId}
        memberOwned={memberOwned}
        source={source}
        canManage={canManage}
        onNavigate={onNavigate}
        onOpenChat={onOpenChat}
      />
    );
  }
  return <RoutineList agentId={agentId} source={source} canManage={canManage} onNavigate={onNavigate} />;
}

function RoutineForm({
  initial,
  submitLabel,
  submitting,
  error,
  onSubmit,
  onCancel,
}: {
  initial?: Partial<MemberRoutineInput>;
  submitLabel: string;
  submitting: boolean;
  error: string | null;
  onSubmit: (values: MemberRoutineInput) => void;
  onCancel: () => void;
}) {
  const [name, setName] = useState(initial?.name ?? "");
  const [schedule, setSchedule] = useState(initial?.schedule ?? "0 9 * * 1-5");
  const [timezone, setTimezone] = useState(initial?.timezone ?? defaultTimezone());
  const [delivery, setDelivery] = useState<"thread" | "new_chat">(initial?.delivery ?? "thread");
  const [prompt, setPrompt] = useState(initial?.prompt ?? "");

  const valid = name.trim() !== "" && schedule.trim() !== "" && timezone.trim() !== "" && prompt.trim() !== "";

  return (
    <form
      className="space-y-4 rounded-xl border border-border bg-card p-4"
      onSubmit={(e) => {
        e.preventDefault();
        if (!valid || submitting) return;
        onSubmit({
          name: name.trim(),
          schedule: schedule.trim(),
          timezone: timezone.trim(),
          delivery,
          prompt: prompt.trim(),
        });
      }}
    >
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <label className="space-y-1.5 sm:col-span-2">
          <span className="text-xs font-medium">Name</span>
          <Input
            value={name}
            placeholder="Daily engineering digest"
            maxLength={120}
            onChange={(e) => setName(e.target.value)}
          />
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium">Schedule (5-field cron)</span>
          <Input
            value={schedule}
            placeholder="0 9 * * 1-5"
            className="font-mono"
            onChange={(e) => setSchedule(e.target.value)}
          />
          <span className="block text-xs text-muted-foreground">{humanSchedule(schedule)}</span>
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium">Timezone</span>
          <Input value={timezone} placeholder="UTC" onChange={(e) => setTimezone(e.target.value)} />
        </label>
      </div>

      <div className="flex flex-wrap gap-1.5">
        {SCHEDULE_PRESETS.map((preset) => (
          <Button
            key={preset.cron}
            type="button"
            size="sm"
            variant={schedule.trim() === preset.cron ? "secondary" : "outline"}
            onClick={() => setSchedule(preset.cron)}
          >
            {preset.label}
          </Button>
        ))}
      </div>

      <div className="space-y-1.5">
        <label htmlFor="routine-form-delivery" className="text-xs font-medium">
          Delivery thread
        </label>
        <Select value={delivery} onValueChange={(v) => setDelivery(v === "new_chat" ? "new_chat" : "thread")}>
          <SelectTrigger id="routine-form-delivery" className="w-full sm:w-72">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="thread">One dedicated thread for this routine</SelectItem>
            <SelectItem value="new_chat">New thread for each run</SelectItem>
          </SelectContent>
        </Select>
      </div>

      <label className="block space-y-1.5">
        <span className="text-xs font-medium">Prompt</span>
        <Textarea
          value={prompt}
          rows={5}
          placeholder="Summarize open incidents, highlights, and blockers from the past 24 hours."
          onChange={(e) => setPrompt(e.target.value)}
        />
      </label>

      {error && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}

      <div className="flex items-center justify-end gap-2">
        <Button type="button" variant="ghost" onClick={onCancel} disabled={submitting}>
          Cancel
        </Button>
        <Button type="submit" disabled={!valid || submitting}>
          {submitting && <Loader2 className="animate-spin" />}
          {submitLabel}
        </Button>
      </div>
    </form>
  );
}

function RoutineFormPage({
  onCancel,
  onSaved,
}: {
  agentId: string;
  onCancel: () => void;
  onSaved: (routine: AgentRoutine) => void;
}) {
  const work = import.meta.env.MODE !== "control";
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const handleSubmit = async (values: MemberRoutineInput) => {
    setSubmitting(true);
    setError(null);
    try {
      const created = await createMemberRoutine(values);
      toast.success("Routine created", { description: created.name });
      onSaved(created);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not create routine.");
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <>
      <PageHeader
        variant={work ? "work" : "bar"}
        title="New scheduled task"
        back={{ label: "Scheduled tasks", onClick: onCancel }}
      />
      <div className={work ? "work-page-content pb-8 pt-3" : "py-3"}>
        <RoutineForm
          submitLabel="Create routine"
          submitting={submitting}
          error={error}
          onSubmit={(values) => void handleSubmit(values)}
          onCancel={onCancel}
        />
      </div>
    </>
  );
}

function RoutineList({
  agentId,
  source,
  canManage,
  onNavigate,
}: {
  agentId: string;
  source: ReturnType<typeof useRoutinesSource>;
  canManage: boolean;
  onNavigate: (route: AgentsRoute) => void;
}) {
  const { rows: routines, error: loadError, retry } = source;
  const work = import.meta.env.MODE !== "control";
  const openNew = () => onNavigate({ view: "agent", agentId, tab: "routines", routineId: "new" });

  return (
    <>
      {work && (
        <PageHeader
          variant="work"
          title="Scheduled tasks"
          actions={
            canManage ? (
              <Button size="sm" onClick={openNew}>
                <Plus className="size-4" />
                New routine
              </Button>
            ) : undefined
          }
        />
      )}
      <div className={work ? "work-page-content space-y-4 pb-8" : "space-y-4"}>
        {!work && canManage && (
          <div className="flex justify-end">
            <Button size="sm" onClick={openNew}>
              <Plus className="size-4" />
              New routine
            </Button>
          </div>
        )}
        {loadError !== null && (
          <ErrorState title="Could not load scheduled tasks" message={loadError} onRetry={retry} />
        )}
        {routines === null && loadError === null && <LoadingRows rows={3} />}
        {routines !== null && routines.length === 0 && (
          <EmptyState
            icon={Clock}
            title="No scheduled tasks yet"
            hint="Create a recurring routine to run prompts on a schedule and deliver results to your thread."
            action={
              canManage ? (
                <Button size="sm" onClick={openNew}>
                  <Plus className="size-4" />
                  New routine
                </Button>
              ) : undefined
            }
          />
        )}
        {routines !== null && routines.length > 0 && (
          <div className="overflow-hidden rounded-xl border border-border bg-card">
            {routines.map((routine) => {
              const autoPaused = isAutoPaused(routine);
              return (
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
                      {autoPaused ? (
                        <ToneBadge tone="danger">Auto-paused</ToneBadge>
                      ) : !routine.enabled ? (
                        <ToneBadge tone="neutral">Paused</ToneBadge>
                      ) : null}
                      {routine.owner_user_id && <ToneBadge tone="neutral">Owned by you</ToneBadge>}
                    </span>
                    <span
                      className="mt-0.5 block truncate text-xs text-muted-foreground"
                      title={routine.schedule ?? undefined}
                    >
                      {scheduleLabel(routine)}
                      {routine.enabled && routine.next_run_at ? ` · next ${nextRunLabel(routine.next_run_at)}` : ""}
                    </span>
                  </span>
                  {routine.last_run && routine.last_run.status !== "succeeded" && (
                    <RunStatusBadge status={routine.last_run.status} />
                  )}
                </button>
              );
            })}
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
  memberOwned,
  source,
  canManage,
  onNavigate,
  onOpenChat,
}: {
  agentId: string;
  routineId: string;
  routineRunId?: string;
  memberOwned: boolean;
  source: ReturnType<typeof useRoutinesSource>;
  canManage: boolean;
  onNavigate: (routes: AgentsRoute) => void;
  onOpenChat: (chatId: string) => void;
}) {
  const { rows: routines, error: loadError, retry, upsertLocal, removeLocal } = source;
  const routine = routines?.find((row) => row.id === routineId) ?? null;
  const error = loadError ?? (routines !== null && routine === null ? "This scheduled task no longer exists." : null);
  const [runs, setRuns] = useState<AgentRun[] | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [running, setRunning] = useState(false);
  const [toggling, setToggling] = useState(false);
  const [editing, setEditing] = useState(false);
  const [savingEdit, setSavingEdit] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [openingDelivery, setOpeningDelivery] = useState(false);
  const [deliveryMessage, setDeliveryMessage] = useState<string | null>(null);

  useEffect(() => {
    let live = true;
    setRuns(null);
    const loadRuns = memberOwned ? listMemberRoutineRuns(routineId) : listRoutineRuns(agentId, routineId);
    void loadRuns
      .catch(() => [] as AgentRun[])
      .then((rows) => {
        if (!live) return;
        setRuns((pushed) => (pushed ?? []).reduce((all, run) => upsertRun(all, run), rows));
      });
    return () => {
      live = false;
    };
  }, [agentId, memberOwned, routineId]);

  useAgentRunUpdates((run) => {
    if (run.routine_id !== routineId) return;
    setRuns((rows) => upsertRun(rows ?? [], run));
  });

  const runNow = async () => {
    setRunning(true);
    setActionError(null);
    try {
      const { chat_id } = memberOwned ? await runMemberRoutine(routineId) : await runRoutine(agentId, routineId);
      toast.success("Routine triggered");
      if (chat_id) onOpenChat(chat_id);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not run the scheduled task.");
    } finally {
      setRunning(false);
    }
  };

  const togglePause = async (enable: boolean) => {
    setToggling(true);
    setActionError(null);
    try {
      if (memberOwned) {
        const updated = enable ? await resumeMemberRoutine(routineId) : await pauseMemberRoutine(routineId);
        upsertLocal(updated);
      } else {
        await updateRoutine(agentId, routineId, { enabled: enable });
      }
      toast.success(enable ? "Routine resumed" : "Routine paused");
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not update routine status.");
    } finally {
      setToggling(false);
    }
  };

  const saveEdit = async (values: MemberRoutineInput) => {
    setSavingEdit(true);
    setActionError(null);
    try {
      const updated = await updateMemberRoutine(routineId, values);
      upsertLocal(updated);
      setEditing(false);
      toast.success("Routine updated");
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not update routine.");
    } finally {
      setSavingEdit(false);
    }
  };

  const handleDelete = async () => {
    setDeleting(true);
    setActionError(null);
    try {
      await deleteMemberRoutine(routineId);
      removeLocal(routineId);
      toast.success("Routine deleted");
      onNavigate({ view: "agent", agentId, tab: "routines" });
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not delete routine.");
      setDeleting(false);
    }
  };

  const changeDelivery = async (delivery: AgentRoutine["delivery"]) => {
    setActionError(null);
    setDeliveryMessage(null);
    try {
      if (memberOwned) {
        const updated = await updateMemberRoutine(routineId, { delivery });
        upsertLocal(updated);
      } else {
        await updateRoutine(agentId, routineId, { delivery });
      }
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not change where the task sends messages.");
    }
  };

  const openDeliveryChat = async () => {
    if (routine?.delivery_chat_id) {
      onOpenChat(routine.delivery_chat_id);
      return;
    }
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
  const destinations = {
    label: "Scheduled tasks",
    onClick: () => onNavigate({ view: "agent", agentId, tab: "routines" }),
  } as const;
  const header = (
    <PageHeader variant={work ? "work" : "bar"} title={routine?.name ?? destinations.label} back={destinations} />
  );

  if (error !== null || routine === null) {
    return (
      <>
        {header}
        <div className={work ? "work-page-content pt-3" : "pt-3"}>
          {error !== null ? (
            <ErrorState message={error} onRetry={loadError !== null ? retry : undefined} />
          ) : (
            <LoadingRows rows={3} />
          )}
        </div>
      </>
    );
  }

  const formatDate = (date: string) =>
    new Date(date).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });

  if (routineRunId) {
    const run = runs?.find((item) => item.id === routineRunId);
    const date = run?.started_at ?? run?.created_at;
    return (
      <>
        <PageHeader
          variant="work"
          title={date ? formatDate(date) : "Run"}
          back={{
            label: routine.name,
            onClick: () => onNavigate({ view: "agent", agentId, tab: "routines", routineId }),
          }}
        />
        <div className="work-page-content space-y-3 pb-8 pt-3">
          {runs === null ? (
            <LoadingRows rows={2} />
          ) : run ? (
            <>
              {run.status !== "succeeded" && <RunStatusBadge status={run.status} />}
              {(run.error_message || run.summary) && (
                <div className={`${MD_CLASS} ${MD_TABLE_CLASS} ${WRAP_ANYWHERE}`}>
                  <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents}>
                    {run.error_message || run.summary || ""}
                  </Markdown>
                </div>
              )}
            </>
          ) : (
            <ErrorState message="This run is unavailable." />
          )}
        </div>
      </>
    );
  }

  const autoPaused = isAutoPaused(routine);

  return (
    <>
      {header}
      <div className={work ? "work-page-content space-y-6 pb-8 pt-3" : "space-y-6 py-3"}>
        {autoPaused && (
          <div
            role="alert"
            className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm"
          >
            <div className="flex items-start gap-2.5 text-destructive">
              <AlertTriangle className="mt-0.5 size-4 shrink-0" />
              <div>
                <p className="font-medium">Paused automatically after consecutive failed runs</p>
                <p className="text-xs text-muted-foreground">
                  {routine.consecutive_failures
                    ? `${routine.consecutive_failures} consecutive scheduled runs failed.`
                    : "Review the latest failure below before resuming."}
                </p>
              </div>
            </div>
            {canManage && (
              <Button size="sm" onClick={() => void togglePause(true)} disabled={toggling}>
                {toggling ? <Loader2 className="animate-spin" /> : <Play />}
                Resume
              </Button>
            )}
          </div>
        )}

        {editing ? (
          <RoutineForm
            initial={{
              name: routine.name,
              schedule: routine.schedule ?? "",
              timezone: routine.timezone,
              delivery: routine.delivery,
              prompt: routine.prompt,
            }}
            submitLabel="Save changes"
            submitting={savingEdit}
            error={actionError}
            onSubmit={(values) => void saveEdit(values)}
            onCancel={() => {
              setEditing(false);
              setActionError(null);
            }}
          />
        ) : (
          <>
            <div className="flex flex-wrap items-start justify-between gap-4">
              <dl className="flex flex-wrap gap-x-8 gap-y-3">
                <div>
                  <dt className="text-xs text-muted-foreground">Schedule</dt>
                  <dd className="mt-1 flex flex-wrap items-center gap-2 text-sm" title={routine.schedule ?? undefined}>
                    {scheduleLabel(routine)}
                    {autoPaused ? (
                      <ToneBadge tone="danger">Auto-paused</ToneBadge>
                    ) : !routine.enabled ? (
                      <ToneBadge tone="neutral">Paused</ToneBadge>
                    ) : (
                      <ToneBadge tone="success">Active</ToneBadge>
                    )}
                  </dd>
                </div>
                <div>
                  <dt className="text-xs text-muted-foreground">Next run</dt>
                  <dd className="mt-1 text-sm">
                    {routine.enabled && routine.next_run_at ? nextRunLabel(routine.next_run_at) : "Paused"}
                  </dd>
                </div>
                {routine.owner_user_id && (
                  <div>
                    <dt className="text-xs text-muted-foreground">Ownership</dt>
                    <dd className="mt-1 text-sm">Member-owned</dd>
                  </div>
                )}
              </dl>

              {canManage && (
                <div className="flex flex-wrap items-center gap-2">
                  <Button variant="outline" size="sm" onClick={() => void runNow()} disabled={running}>
                    {running ? <Loader2 className="animate-spin" /> : <Play />}
                    Run now
                  </Button>
                  <Button
                    variant="outline"
                    size="sm"
                    onClick={() => void togglePause(!routine.enabled)}
                    disabled={toggling}
                  >
                    {toggling ? <Loader2 className="animate-spin" /> : routine.enabled ? <Pause /> : <Play />}
                    {routine.enabled ? "Pause" : "Resume"}
                  </Button>
                  <Button variant="outline" size="sm" onClick={() => setEditing(true)}>
                    <Pencil />
                    Edit
                  </Button>
                  <Button
                    variant="ghost"
                    size="sm"
                    className="text-destructive hover:text-destructive"
                    onClick={() => setConfirmDelete(true)}
                  >
                    <Trash2 />
                    Delete
                  </Button>
                </div>
              )}
            </div>

            <div className="flex flex-wrap items-center gap-2.5 text-sm">
              <label htmlFor="routine-delivery" className="text-muted-foreground">
                Delivery thread
              </label>
              <Select
                value={routine.delivery}
                disabled={!canManage}
                onValueChange={(value) => void changeDelivery(value as AgentRoutine["delivery"])}
              >
                <SelectTrigger id="routine-delivery" className="w-fit max-w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="thread">One chat for this task</SelectItem>
                  <SelectItem value="new_chat">A new chat for each message</SelectItem>
                </SelectContent>
              </Select>
              <Button variant="ghost" size="sm" onClick={() => void openDeliveryChat()} disabled={openingDelivery}>
                {openingDelivery && <Loader2 className="animate-spin" />}
                Open thread
              </Button>
              {deliveryMessage && (
                <p role="status" className="basis-full text-xs text-muted-foreground">
                  {deliveryMessage}
                </p>
              )}
            </div>

            <div className="space-y-2">
              <h2 className="text-xs font-medium text-muted-foreground">Prompt</h2>
              <div className={`space-y-3 leading-relaxed ${MD_CLASS} ${MD_TABLE_CLASS} ${WRAP_ANYWHERE}`}>
                <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents}>
                  {routine.prompt}
                </Markdown>
              </div>
            </div>
          </>
        )}

        {actionError && !editing && (
          <p role="alert" className="text-sm text-destructive">
            {actionError}
          </p>
        )}

        <div className="space-y-2">
          <h2 className="text-xs font-medium text-muted-foreground">Recent runs</h2>
          {runs === null ? (
            <LoadingRows rows={2} />
          ) : runs.length === 0 ? (
            <p className="text-sm text-muted-foreground">No runs yet.</p>
          ) : (
            <div className="overflow-hidden rounded-xl border border-border bg-card">
              {runs.map((run) => {
                const date = run.started_at ?? run.created_at;
                return (
                  <button
                    key={run.id}
                    type="button"
                    onClick={() =>
                      onNavigate(
                        work
                          ? { view: "agent", agentId, tab: "routines", routineId, routineRunId: run.id }
                          : { view: "run", runId: run.id },
                      )
                    }
                    className="flex w-full items-center justify-between gap-3 border-b border-border px-3 py-2.5 text-left text-sm outline-none transition-colors last:border-b-0 hover:bg-accent/50"
                  >
                    <span className="min-w-0 truncate">{formatDate(date)}</span>
                    <RunStatusBadge status={run.status} />
                  </button>
                );
              })}
            </div>
          )}
        </div>
      </div>

      <AlertDialog open={confirmDelete} onOpenChange={setConfirmDelete}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete scheduled task?</AlertDialogTitle>
            <AlertDialogDescription>
              &ldquo;{routine.name}&rdquo; will stop running on its schedule. Existing delivery thread history stays
              intact.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={() => void handleDelete()} disabled={deleting}>
              {deleting ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
