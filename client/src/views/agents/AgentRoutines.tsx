import Markdown from "react-markdown";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, mdComponents, WRAP_ANYWHERE } from "../markdown";
import { useCallback, useEffect, useState } from "react";
import { AlertTriangle, Clock, Ellipsis, Loader2, Pencil, Play, Plus, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { PageHeader } from "../../components/page-header";
import { Button } from "@guild/ui/components/button";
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
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { EmptyState } from "@guild/ui/components/empty-state";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { nextRunLabel } from "../../lib/relative-time";
import { createChat, sendChatNoStream } from "../../lib/api/chats";
import { listWorkProfiles, type WorkProfileRow } from "../../lib/api/runtime";
import {
  createAgentThread,
  deleteMemberRoutine,
  getScheduledTaskDeliveryChat,
  listMemberRoutineRuns,
  listMemberRoutines,
  listRoutineRuns,
  pauseMemberRoutine,
  resumeMemberRoutine,
  runMemberRoutine,
  runRoutine,
  sendAgentTurn,
  updateMemberRoutine,
  updateRoutine,
  type AgentRoutine,
  type AgentRun,
} from "./agents-api";
import {
  upsertRun,
  useAgentConnectionEpoch,
  useAgentRoutines,
  useAgentRunUpdates,
  useMemberRoutines,
} from "./agents-store";
import type { AgentsRoute } from "./agents-route";
import { ErrorState, LoadingRows, RunStatusBadge, ToneBadge } from "./agent-ui";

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

export function isAutoPaused(routine: AgentRoutine): boolean {
  return !routine.enabled && (Boolean(routine.auto_paused_at) || (routine.consecutive_failures ?? 0) >= 3);
}

interface RoutinesSource {
  rows: AgentRoutine[] | null;
  error: string | null;
  retry: () => void;
  upsertFallback: (next: AgentRoutine) => void;
  removeFallback: (id: string) => void;
}

function useMemberRoutinesSource(): RoutinesSource {
  // Live: the member socket pushes `routine_list` on connect and whenever a
  // routine is created, changed, scheduled, auto-paused or deleted.
  const liveRows = useMemberRoutines();
  const epoch = useAgentConnectionEpoch();
  const [seedRows, setSeedRows] = useState<AgentRoutine[] | null>(null);
  const [seedError, setSeedError] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);

  const needsSeed = liveRows === null;
  useEffect(() => {
    if (!needsSeed) return;
    let active = true;
    setSeedError(null);
    void listMemberRoutines()
      .then((rows) => {
        if (active) setSeedRows(rows);
      })
      .catch((err: unknown) => {
        if (active) setSeedError(err instanceof Error ? err.message : "Could not load scheduled tasks.");
      });
    return () => {
      active = false;
    };
  }, [needsSeed, epoch, attempt]);

  // Keep the HTTP fallback fresh while waiting for the first `routine_list` frame.
  useAgentRunUpdates((run) => {
    if (liveRows !== null || !run.routine_id) return;
    setSeedRows((prev) => (prev ? prev.map((r) => (r.id === run.routine_id ? { ...r, last_run: run } : r)) : prev));
  });

  const retry = useCallback(() => {
    setSeedError(null);
    setAttempt((n) => n + 1);
  }, []);

  // Once the socket has pushed `routine_list`, it owns the view: HTTP seeds or
  // fallback state never overwrite live WebSocket state.
  return {
    rows: liveRows ?? seedRows,
    error: liveRows !== null ? null : seedError,
    retry,
    upsertFallback: (next: AgentRoutine) => {
      if (liveRows !== null) return;
      setSeedRows((prev) => {
        const list = prev ?? [];
        const idx = list.findIndex((item) => item.id === next.id);
        return idx >= 0 ? list.map((item, i) => (i === idx ? next : item)) : [next, ...list];
      });
    },
    removeFallback: (id: string) => {
      if (liveRows !== null) return;
      setSeedRows((prev) => (prev ? prev.filter((item) => item.id !== id) : prev));
    },
  };
}

function useAgentRoutinesSource(agentId: string): RoutinesSource {
  const slice = useAgentRoutines(agentId);
  return {
    rows: slice.rows,
    error: slice.error,
    retry: slice.retry,
    upsertFallback: () => {},
    removeFallback: () => {},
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
  const [workProfiles, setWorkProfiles] = useState<WorkProfileRow[]>([]);
  const [createProfileId, setCreateProfileId] = useState<string>("");
  const defaultRoutineProfileId =
    (workProfiles.find((p) => p.is_default_routine) ?? workProfiles.find((p) => p.is_default_thread) ?? workProfiles[0])
      ?.id ?? "";

  useEffect(() => {
    if (!memberOwned) {
      setWorkProfiles([]);
      return;
    }
    let active = true;
    void listWorkProfiles()
      .then((res) => {
        if (!active) return;
        const list = Array.isArray(res?.profiles) ? res.profiles : [];
        setWorkProfiles(list);
        const def = list.find((p) => p.is_default_routine) ?? list.find((p) => p.is_default_thread) ?? list[0];
        setCreateProfileId((cur) => (cur && list.some((p) => p.id === cur) ? cur : (def?.id ?? "")));
      })
      .catch(() => {
        if (active) setWorkProfiles([]);
      });
    return () => {
      active = false;
    };
  }, [memberOwned]);

  /** Routines are written in chat: open a fresh thread and hand the agent the
   *  intent, so the schedule, prompt and later changes all live in the
   *  transcript instead of a form. */
  const startRoutineThread = async (title: string, message: string, profileId?: string) => {
    if (memberOwned) {
      const chatId = profileId ? await createChat(title, null, profileId) : await createChat(title);
      if (!chatId) throw new Error("Could not create a chat for this scheduled task.");
      await sendChatNoStream(chatId, undefined, message);
      onOpenChat(chatId);
      return;
    }
    const row = await createAgentThread(agentId, title);
    await sendAgentTurn(agentId, { thread_id: row.id, message });
    onOpenChat(row.chat_id);
  };

  const selectedCreateProfileId = workProfiles.length > 0 ? createProfileId || defaultRoutineProfileId : "";

  const newRoutine = () =>
    startRoutineThread(
      "New scheduled task",
      "I want to create a scheduled task. Ask me what it should do, how often it should run " +
        "(for example weekdays at 09:00), and the timezone. Once I answer, create it with " +
        "create_routine and show me the human-readable schedule.",
      selectedCreateProfileId || undefined,
    );

  const editRoutine = (routine: AgentRoutine) => {
    const current =
      routine.kind === "once"
        ? `once on ${routine.run_at ? new Date(routine.run_at).toLocaleString() : "an unset date"}`
        : `${humanSchedule(routine.schedule ?? "")} (${routine.timezone})`;
    return startRoutineThread(
      `Edit scheduled task: ${routine.name}`,
      `I want to change the scheduled task "${routine.name}" (${routine.id}). Its current schedule is ` +
        `${current}. Ask me what to change, then update it with update_routine. If I ask to remove ` +
        "it, use delete_routine. Describe schedule changes in plain language, not cron.",
      routine.profile_id || selectedCreateProfileId || undefined,
    );
  };

  const props = {
    agentId,
    routineId,
    routineRunId,
    memberOwned,
    canManage,
    profiles: workProfiles,
    selectedProfileId: selectedCreateProfileId,
    onSelectProfileId: setCreateProfileId,
    onNavigate,
    onNewRoutine: newRoutine,
    onEditRoutine: editRoutine,
    onOpenChat,
  };

  return memberOwned ? <MemberRoutinesView {...props} /> : <AgentScopedRoutinesView {...props} />;
}

interface RoutinesViewProps {
  agentId: string;
  routineId?: string;
  routineRunId?: string;
  memberOwned: boolean;
  canManage: boolean;
  profiles: WorkProfileRow[];
  selectedProfileId: string;
  onSelectProfileId: (profileId: string) => void;
  onNavigate: (route: AgentsRoute) => void;
  onNewRoutine: () => Promise<void>;
  onEditRoutine: (routine: AgentRoutine) => Promise<void>;
  onOpenChat: (chatId: string) => void;
}

function MemberRoutinesView(props: RoutinesViewProps) {
  const source = useMemberRoutinesSource();
  return <AgentRoutines {...props} source={source} />;
}

function AgentScopedRoutinesView(props: RoutinesViewProps) {
  const source = useAgentRoutinesSource(props.agentId);
  return <AgentRoutines {...props} source={source} />;
}

function AgentRoutines({
  agentId,
  routineId,
  routineRunId,
  memberOwned,
  source,
  canManage,
  profiles,
  selectedProfileId,
  onSelectProfileId,
  onNavigate,
  onNewRoutine,
  onEditRoutine,
  onOpenChat,
}: RoutinesViewProps & { source: RoutinesSource }) {
  if (routineId && routineId !== "new") {
    return (
      <RoutineDetail
        agentId={agentId}
        routineId={routineId}
        routineRunId={routineRunId}
        memberOwned={memberOwned}
        source={source}
        canManage={canManage}
        profiles={profiles}
        onNavigate={onNavigate}
        onEditRoutine={onEditRoutine}
        onOpenChat={onOpenChat}
      />
    );
  }
  return (
    <RoutineList
      agentId={agentId}
      memberOwned={memberOwned}
      source={source}
      canManage={canManage}
      profiles={profiles}
      selectedProfileId={selectedProfileId}
      onSelectProfileId={onSelectProfileId}
      onNavigate={onNavigate}
      onNewRoutine={onNewRoutine}
    />
  );
}

function RoutineList({
  agentId,
  memberOwned,
  source,
  canManage,
  profiles,
  selectedProfileId,
  onSelectProfileId,
  onNavigate,
  onNewRoutine,
}: {
  agentId: string;
  memberOwned: boolean;
  source: RoutinesSource;
  canManage: boolean;
  profiles: WorkProfileRow[];
  selectedProfileId: string;
  onSelectProfileId: (profileId: string) => void;
  onNavigate: (route: AgentsRoute) => void;
  onNewRoutine: () => Promise<void>;
}) {
  const { rows: routines, error: loadError, retry } = source;
  const [error, setError] = useState<string | null>(null);
  const [starting, setStarting] = useState(false);

  const start = async () => {
    setStarting(true);
    setError(null);
    try {
      await onNewRoutine();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not open a chat for this scheduled task.");
    } finally {
      setStarting(false);
    }
  };

  const work = import.meta.env.MODE !== "control";
  const create = canManage && (
    <Button
      variant={work ? "ghost" : "default"}
      size={work ? "icon" : "sm"}
      aria-label="New scheduled task"
      title={work ? "New scheduled task" : undefined}
      onClick={() => void start()}
      disabled={starting}
    >
      {starting ? <Loader2 className="animate-spin" /> : <Plus />}
      {!work && "New scheduled task"}
    </Button>
  );

  return (
    <>
      {work && <PageHeader variant="work" title="Scheduled tasks" actions={create || undefined} />}
      <div className={work ? "work-page-content space-y-4 pb-8" : "space-y-4"}>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p className="text-sm text-muted-foreground">Create or change scheduled tasks in chat.</p>
          <div className="flex flex-wrap items-center gap-2">
            {memberOwned && canManage && profiles.length > 0 && (
              <div className="flex items-center gap-2">
                <label htmlFor="routine-create-profile" className="text-xs text-muted-foreground">
                  Profile
                </label>
                <Select value={selectedProfileId} onValueChange={onSelectProfileId} disabled={starting}>
                  <SelectTrigger
                    id="routine-create-profile"
                    aria-label="Task profile"
                    className="h-8 w-fit max-w-48 text-xs"
                  >
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {profiles.map((p) => (
                      <SelectItem key={p.id} value={p.id}>
                        {p.label || p.slug}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            )}
            {!work && create}
          </div>
        </div>
        {error !== null && <ErrorState title="Could not open a chat for this scheduled task" message={error} />}
        {loadError !== null && (
          <ErrorState title="Could not load scheduled tasks" message={loadError} onRetry={retry} />
        )}
        {routines === null && loadError === null && <LoadingRows rows={3} />}
        {routines !== null && routines.length === 0 && (
          <EmptyState
            icon={Clock}
            title="No scheduled tasks yet"
            hint={
              canManage
                ? "Start a chat with the agent and describe what should run, when, and in which timezone."
                : undefined
            }
          />
        )}
        {routines !== null && routines.length > 0 && (
          <div className="overflow-hidden rounded-xl border border-border bg-card">
            {routines.map((routine) => {
              const autoPaused = isAutoPaused(routine);
              const lastRunPreview = stripMarkdown(routine.last_run?.error_message || routine.last_run?.summary);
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
                      {routine.kind === "once" && <ToneBadge tone="info">Reminder</ToneBadge>}
                    </span>
                    <span
                      className="mt-0.5 block truncate text-xs text-muted-foreground"
                      title={routine.schedule ?? undefined}
                    >
                      {scheduleLabel(routine)}
                      {routine.enabled && routine.next_run_at ? ` · next ${nextRunLabel(routine.next_run_at)}` : ""}
                    </span>
                    {lastRunPreview && (
                      <span
                        className={`mt-0.5 block truncate text-xs ${
                          routine.last_run?.status === "failed" ? "text-destructive" : "text-muted-foreground/80"
                        }`}
                        title={lastRunPreview}
                      >
                        {lastRunPreview}
                      </span>
                    )}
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
  profiles,
  onNavigate,
  onEditRoutine,
  onOpenChat,
}: {
  agentId: string;
  routineId: string;
  routineRunId?: string;
  memberOwned: boolean;
  source: RoutinesSource;
  canManage: boolean;
  profiles: WorkProfileRow[];
  onNavigate: (routes: AgentsRoute) => void;
  onEditRoutine: (routine: AgentRoutine) => Promise<void>;
  onOpenChat: (chatId: string) => void;
}) {
  const { rows: routines, error: loadError, retry, upsertFallback, removeFallback } = source;
  const routine = routines?.find((row) => row.id === routineId) ?? null;
  const error = loadError ?? (routines !== null && routine === null ? "This scheduled task no longer exists." : null);
  const [runs, setRuns] = useState<AgentRun[] | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [running, setRunning] = useState(false);
  const [editing, setEditing] = useState(false);
  const [changingSchedule, setChangingSchedule] = useState(false);
  const [changingProfile, setChangingProfile] = useState(false);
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
      if (chat_id) onOpenChat(chat_id);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not run the scheduled task.");
    } finally {
      setRunning(false);
    }
  };

  const changeDelivery = async (delivery: AgentRoutine["delivery"]) => {
    setActionError(null);
    setDeliveryMessage(null);
    try {
      if (memberOwned) {
        const updated = await updateMemberRoutine(routineId, { delivery });
        upsertFallback(updated);
      } else {
        await updateRoutine(agentId, routineId, { delivery });
      }
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not change where the task sends messages.");
    }
  };

  const changeProfile = async (profileId: string) => {
    if (!memberOwned) return;
    setChangingProfile(true);
    setActionError(null);
    try {
      const updated = await updateMemberRoutine(routineId, { profile_id: profileId });
      upsertFallback(updated);
      toast.success("Routine profile updated");
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not change the task profile.");
    } finally {
      setChangingProfile(false);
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

  const toggleSchedule = async (enable?: boolean) => {
    if (!routine) return;
    const nextEnabled = enable ?? !routine.enabled;
    setChangingSchedule(true);
    setActionError(null);
    try {
      if (memberOwned) {
        const updated = nextEnabled ? await resumeMemberRoutine(routineId) : await pauseMemberRoutine(routineId);
        upsertFallback(updated);
      } else {
        await updateRoutine(agentId, routineId, { enabled: nextEnabled });
      }
      toast.success(nextEnabled ? "Routine resumed" : "Routine paused");
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not change the schedule status.");
    } finally {
      setChangingSchedule(false);
    }
  };

  const edit = async () => {
    if (!routine) return;
    setEditing(true);
    setActionError(null);
    try {
      await onEditRoutine(routine);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not open a chat for this scheduled task.");
    } finally {
      setEditing(false);
    }
  };

  const handleDelete = async () => {
    setDeleting(true);
    setActionError(null);
    try {
      await deleteMemberRoutine(routineId);
      removeFallback(routineId);
      toast.success("Routine deleted");
      onNavigate({ view: "agent", agentId, tab: "routines" });
    } catch (err) {
      setActionError(err instanceof Error ? err.message : "Could not delete the scheduled task.");
      setDeleting(false);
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
  const defaultRoutineProfile =
    profiles.find((p) => p.is_default_routine) ?? profiles.find((p) => p.is_default_thread) ?? profiles[0];
  const effectiveProfileId = routine.profile_id || defaultRoutineProfile?.id || "";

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
              <Button size="sm" onClick={() => void toggleSchedule(true)} disabled={changingSchedule}>
                {changingSchedule ? <Loader2 className="animate-spin" /> : <Play />}
                Resume
              </Button>
            )}
          </div>
        )}

        <div className="flex flex-wrap items-start justify-between gap-4">
          <dl className="flex flex-wrap gap-x-8 gap-y-3">
            <div>
              <dt className="text-muted-foreground">Schedule</dt>
              <dd className="mt-1 flex flex-wrap items-center gap-2" title={routine.schedule ?? undefined}>
                {scheduleLabel(routine)}
                {autoPaused ? (
                  <ToneBadge tone="danger">Auto-paused</ToneBadge>
                ) : !routine.enabled ? (
                  <ToneBadge tone="neutral">Paused</ToneBadge>
                ) : null}
              </dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Next run</dt>
              <dd className="mt-1">
                {routine.enabled && routine.next_run_at
                  ? nextRunLabel(routine.next_run_at)
                  : routine.enabled
                    ? "Not scheduled"
                    : "Paused"}
              </dd>
            </div>
          </dl>
          {canManage && (
            <div className="flex items-center gap-1">
              <Button variant="outline" onClick={() => void runNow()} disabled={running}>
                {running ? <Loader2 className="animate-spin" /> : <Play />}
                Run now
              </Button>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label="Scheduled task actions"
                    title="Scheduled task actions"
                  >
                    <Ellipsis />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem onSelect={() => void edit()} disabled={editing}>
                    <Pencil /> Edit in chat
                  </DropdownMenuItem>
                  {routine.kind === "cron" && (
                    <DropdownMenuItem onSelect={() => void toggleSchedule()} disabled={changingSchedule}>
                      {routine.enabled ? "Pause schedule" : "Resume schedule"}
                    </DropdownMenuItem>
                  )}
                  {memberOwned && (
                    <DropdownMenuItem
                      className="text-destructive focus:text-destructive"
                      onSelect={() => setConfirmDelete(true)}
                    >
                      <Trash2 /> Delete
                    </DropdownMenuItem>
                  )}
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-2.5">
          <label htmlFor="routine-delivery" className="text-muted-foreground">
            Messages go to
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
          <Button variant="ghost" onClick={() => void openDeliveryChat()} disabled={openingDelivery}>
            {openingDelivery && <Loader2 className="animate-spin" />}
            Open
          </Button>
          {deliveryMessage && (
            <p role="status" className="basis-full text-muted-foreground">
              {deliveryMessage}
            </p>
          )}
        </div>

        {memberOwned && profiles.length > 0 && (
          <div className="flex flex-wrap items-center gap-2.5">
            <label htmlFor="routine-profile" className="text-muted-foreground">
              Profile
            </label>
            <Select
              value={effectiveProfileId}
              disabled={!canManage || changingProfile}
              onValueChange={(value) => void changeProfile(value)}
            >
              <SelectTrigger id="routine-profile" aria-label="Task profile" className="w-fit max-w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {routine.profile_id && !profiles.some((p) => p.id === routine.profile_id) && (
                  <SelectItem value={routine.profile_id}>Assigned profile</SelectItem>
                )}
                {profiles.map((p) => (
                  <SelectItem key={p.id} value={p.id}>
                    {p.label || p.slug}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        )}

        <div className="space-y-2">
          <h2 className="text-muted-foreground">Prompt</h2>
          <div className={`space-y-3 leading-relaxed ${MD_CLASS} ${MD_TABLE_CLASS} ${WRAP_ANYWHERE}`}>
            <Markdown remarkPlugins={CHAT_MD_PLUGINS} components={mdComponents}>
              {routine.prompt}
            </Markdown>
          </div>
        </div>

        {actionError !== null && (
          <p role="alert" className="text-destructive">
            {actionError}
          </p>
        )}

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
                const runPreview = stripMarkdown(run.error_message || run.summary);
                return (
                  <li key={run.id}>
                    <button
                      type="button"
                      className="flex w-full items-center justify-between gap-3 rounded-md px-2 py-2.5 text-left hover:bg-accent focus-visible:ring-1 focus-visible:ring-ring"
                      onClick={() =>
                        onNavigate(
                          work
                            ? { view: "agent", agentId, tab: "routines", routineId, routineRunId: run.id }
                            : { view: "run", runId: run.id },
                        )
                      }
                    >
                      <span className="min-w-0 flex-1">
                        <time className="block" dateTime={date}>
                          {formatDate(date)}
                        </time>
                        {runPreview && (
                          <span
                            className={`mt-0.5 block truncate text-xs ${
                              run.status === "failed" ? "text-destructive" : "text-muted-foreground"
                            }`}
                            title={runPreview}
                          >
                            {runPreview}
                          </span>
                        )}
                      </span>
                      {run.status !== "succeeded" && <RunStatusBadge status={run.status} />}
                    </button>
                  </li>
                );
              })}
            </ul>
          )}
        </section>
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
