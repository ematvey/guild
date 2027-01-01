import { useEffect, useRef, useState } from "react";
import {
  Add01Icon,
  ArrowDown01Icon,
  ArrowRight02Icon,
  AtIcon,
  Cancel01Icon,
  CheckmarkCircle02Icon,
  PauseIcon,
  PlayIcon,
  Robot01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { toast } from "sonner";
import {
  addTaskSwarmMember,
  reviewTask,
  steerTaskSwarm,
  setTaskSwarmPaused,
  updateTaskSwarmMember,
  type ChannelTask,
  type TaskSwarmMember,
  type TaskSwarmState,
  type TaskSwarmStatus,
} from "../../lib/api/channel-tasks";

interface ProfileOption {
  id: string;
  slug: string;
  label: string;
}

function swarmStatusDotClass(status: TaskSwarmStatus): string {
  switch (status) {
    case "working":
      return "bg-blue-500 animate-pulse";
    case "paused":
      return "bg-amber-500";
    case "done":
      return "bg-emerald-500";
    case "failed":
      return "bg-destructive";
    default:
      return "bg-muted-foreground/50";
  }
}

function swarmStatusLabel(status: TaskSwarmStatus): string {
  switch (status) {
    case "working":
      return "working";
    case "paused":
      return "paused";
    case "done":
      return "done";
    case "failed":
      return "failed";
    default:
      return "idle";
  }
}

export function TaskReviewBar({ task, swarm }: { task: ChannelTask; swarm: TaskSwarmState | null }) {
  const [busy, setBusy] = useState(false);
  const [recipient, setRecipient] = useState("lead");
  const [draft, setDraft] = useState("");
  const [requesting, setRequesting] = useState(false);
  const [target, setTarget] = useState("");
  const [feedback, setFeedback] = useState("");
  const [base, setBase] = useState<number | null>(null);
  const feedbackRef = useRef<HTMLTextAreaElement>(null);
  useEffect(() => {
    if (requesting) feedbackRef.current?.focus();
  }, [requesting, target]);

  const review = swarm?.review;
  if (!review) return null;
  const { assignments, revisions, revision } = review;
  const eligible = swarm.members.filter((m) => m.status !== "done" && m.status !== "failed");
  const active = eligible.filter(
    (m) => recipient === "task" || (recipient === "lead" ? m.role === "lead" : m.id === recipient),
  );
  const results = assignments.filter((a) => a.state === "completed");
  const outdated = results.filter(
    (a) => a.stale_since !== null && !results.some((n) => n.worker === a.worker && n.stale_since === null),
  );
  const queued = revisions.some((r) =>
    r.recipients.some((m) => m.turn === null && m.status !== "done" && m.status !== "failed"),
  );
  const changed = base !== null && revision !== base;
  const steering = eligible.length > 0;
  const scopes = [
    { id: "lead", label: "Lead only" },
    { id: "task", label: "Entire task" },
    ...eligible.filter((m) => m.role === "worker").map((m) => ({ id: m.id, label: `Worker · @${m.handle}` })),
  ];
  const reviewable = task.status === "needs_review";
  if (!steering && !reviewable && !assignments.length && !revisions.length) return null;
  async function submit(action: "steer" | "approve" | "request_changes") {
    if (busy || changed) return;
    setBusy(true);
    try {
      if (action === "steer") {
        const worker = recipient !== "lead" && recipient !== "task";
        await steerTaskSwarm(
          task.id,
          worker ? "worker" : recipient === "task" ? "task" : "lead",
          worker ? recipient : undefined,
          draft.trim(),
          revision,
        );
        setDraft("");
        toast.success("Instruction queued");
      } else {
        await reviewTask(
          task.id,
          action,
          feedback.trim(),
          revision,
          action === "request_changes" && target ? target : undefined,
        );
        toast.success(action === "approve" ? "Approved and completed" : "Changes requested");
        setFeedback("");
        setTarget("");
        setRequesting(false);
      }
      setBase(null);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "Could not update task");
    } finally {
      setBusy(false);
    }
  }
  const input = "w-full rounded-md border-0 bg-muted/50 px-2.5 py-2 text-xs text-foreground outline-none";
  return (
    <section
      aria-label="Task direction and evidence"
      className="min-w-0 space-y-3 border-t border-border/50 pt-3 text-xs [overflow-wrap:anywhere]"
    >
      {assignments.length > 0 && (
        <details open={reviewable} className="space-y-1.5">
          <summary className="cursor-pointer font-medium">
            Assignments and evidence{" "}
            <span className="font-normal tabular-nums text-muted-foreground">
              · {results.length} of {assignments.length} complete
            </span>
          </summary>
          {assignments.map((a) => {
            const source = assignments.find((x) => x.id === a.source_assignment);
            return (
              <details key={a.id} className="group/assignment border-b border-border/40 py-1.5">
                <summary className="flex cursor-pointer list-none items-start gap-1.5 [&::-webkit-details-marker]:hidden">
                  <Icon
                    icon={ArrowRight02Icon}
                    className="mt-0.5 size-3 shrink-0 text-muted-foreground transition-transform group-open/assignment:rotate-90"
                    aria-hidden="true"
                  />
                  <span className="min-w-0 flex-1">
                    <span className="flex items-baseline gap-2">
                      <FadeText className="font-medium" title={`@${a.worker}`}>
                        @{a.worker}
                      </FadeText>
                      <span className="shrink-0 text-muted-foreground">{a.state.replaceAll("_", " ")}</span>
                    </span>
                    <FadeText className="text-muted-foreground group-open/assignment:whitespace-pre-wrap group-open/assignment:text-foreground">
                      {a.brief}
                    </FadeText>
                    {a.stale_since !== null && (
                      <span className="text-amber-700 dark:text-amber-400">Predates revision {a.stale_since}</span>
                    )}
                  </span>
                </summary>
                <div className="mt-2 space-y-1.5 pl-4 leading-relaxed">
                  <p className="text-muted-foreground" title={`Assignment ${a.id}`}>
                    Reports to @{a.supervisor}
                    {source && ` · checks @${source.worker}’s result`}
                    {a.acknowledged && " · acknowledged"}
                  </p>
                  {a.state === "completed" &&
                    a.result != null &&
                    (typeof a.result === "string" ? (
                      <p className="whitespace-pre-wrap">{a.result}</p>
                    ) : (
                      <pre className="whitespace-pre-wrap font-mono text-xs">{JSON.stringify(a.result, null, 2)}</pre>
                    ))}
                  {a.state === "completed" && reviewable && review.can_review && (
                    <Button
                      size="sm"
                      variant="ghost"
                      className="-ml-2 h-auto max-w-full whitespace-normal px-2 text-left text-xs"
                      disabled={busy}
                      onClick={() => {
                        setTarget(a.id);
                        setRequesting(true);
                        setBase(revision);
                      }}
                    >
                      Request changes to this result
                    </Button>
                  )}
                </div>
              </details>
            );
          })}
        </details>
      )}
      {revisions.length > 0 && (
        <details className="space-y-2">
          <summary className="cursor-pointer font-medium">
            Direction history{" "}
            <span className="font-normal tabular-nums text-muted-foreground">
              · {revisions.length}
              {queued && " · Delivery pending"}
            </span>
          </summary>
          {revisions.map((r) => (
            <details key={r.revision} className="space-y-1">
              <summary className="cursor-pointer text-muted-foreground">
                {r.author} ·{" "}
                {{ worker: "Worker", lead: "Lead", task: "Entire task", changes: "Changes requested" }[r.scope]} ·
                Revision {r.revision} · {new Date(r.created_at).toLocaleString()}
              </summary>
              <p className="whitespace-pre-wrap break-words leading-relaxed">{r.message}</p>
              <p className="text-muted-foreground">
                {r.recipients
                  .map(
                    (m) =>
                      `@${m.handle} · ${m.turn === null ? (m.status === "paused" ? "paused, queued" : m.status === "failed" || m.status === "done" ? "not delivered" : "queued") : `claimed for turn ${m.turn}`}`,
                  )
                  .join(" / ")}
              </p>
            </details>
          ))}
        </details>
      )}
      {steering && (
        <details className="space-y-2">
          <summary className="cursor-pointer font-medium">Steer work</summary>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button
                variant="ghost"
                size="sm"
                className="-ml-1.5 h-7 max-w-full gap-1 px-1.5 text-xs"
                aria-label="Instruction scope"
                disabled={busy}
              >
                <FadeText>{scopes.find((scope) => scope.id === recipient)?.label ?? "Choose recipient"}</FadeText>
                <Icon icon={ArrowDown01Icon} className="size-3 text-muted-foreground" aria-hidden="true" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="max-h-64 w-56 overflow-y-auto">
              {scopes.map((scope) => (
                <DropdownMenuItem key={scope.id} onSelect={() => setRecipient(scope.id)}>
                  <FadeText title={scope.label}>{scope.label}</FadeText>
                  {recipient === scope.id && (
                    <Icon
                      icon={CheckmarkCircle02Icon}
                      className="ml-auto size-3.5 text-muted-foreground"
                      aria-hidden="true"
                    />
                  )}
                </DropdownMenuItem>
              ))}
            </DropdownMenuContent>
          </DropdownMenu>
          <p className="text-muted-foreground">
            {active.length
              ? active.map((m) => `@${m.handle}${m.status === "paused" ? " (paused)" : ""}`).join(", ")
              : "No active recipient"}
            {recipient === "task"
              ? " · Future workers inherit this change. Earlier results will need review."
              : " · Applies to this recipient’s next turn."}
          </p>
          <textarea
            rows={2}
            className={input}
            disabled={busy}
            value={draft}
            aria-label="Steering instruction"
            placeholder="What should change?"
            onChange={(e) => {
              setBase(base ?? revision);
              setDraft(e.target.value);
            }}
          />
          <Button
            size="sm"
            disabled={busy || !draft.trim() || !active.length || changed || requesting}
            onClick={() => void submit("steer")}
          >
            Send instruction
          </Button>
        </details>
      )}
      {changed && (
        <p role="alert" className="text-amber-700 dark:text-amber-400">
          The evidence changed. Review the latest version.{" "}
          <button type="button" className="underline" onClick={() => setBase(revision)}>
            Use latest version
          </button>
        </p>
      )}
      {reviewable && (
        <section aria-label="Review sign-off" className="space-y-2 border-t border-border/50 pt-3">
          <p className="font-medium">
            {review.can_review ? "Ready for review" : "Waiting for the designated reviewer"}
          </p>
          {review.can_review && (
            <>
              {queued && <p>Waiting for queued instructions to reach the team.</p>}
              {requesting && (
                <p>
                  {target
                    ? `Requesting changes to @${results.find((a) => a.id === target)?.worker}’s result`
                    : "Requesting changes to the task"}
                </p>
              )}
              {(requesting || outdated.length > 0) && (
                <textarea
                  ref={feedbackRef}
                  aria-label="Review feedback"
                  rows={2}
                  className={input}
                  disabled={busy}
                  value={feedback}
                  onChange={(e) => {
                    setBase(base ?? revision);
                    setFeedback(e.target.value);
                  }}
                  placeholder={
                    requesting
                      ? "Describe the changes needed"
                      : "Explain why earlier evidence still applies, or request changes."
                  }
                />
              )}
              <div className="flex flex-wrap justify-end gap-2">
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={busy}
                  onClick={() => {
                    setRequesting(!requesting);
                    setBase(requesting ? null : revision);
                    setFeedback("");
                    setTarget("");
                  }}
                >
                  {requesting ? "Cancel" : "Request changes"}
                </Button>
                {requesting ? (
                  <Button
                    size="sm"
                    disabled={busy || !feedback.trim() || changed}
                    onClick={() => void submit("request_changes")}
                  >
                    Send feedback
                  </Button>
                ) : (
                  <Button
                    size="sm"
                    disabled={busy || queued || changed || Boolean(outdated.length && !feedback.trim())}
                    onClick={() => void submit("approve")}
                  >
                    <Icon icon={CheckmarkCircle02Icon} className="size-3.5" aria-hidden="true" />
                    Approve &amp; complete
                  </Button>
                )}
              </div>
            </>
          )}
        </section>
      )}
    </section>
  );
}

export function TaskSwarmRoster({
  taskId,
  swarm,
  swarmInstanceSlug,
  profiles,
  assignedAgentLabel,
  assignedChatId,
  isAssignedWorking,
  onReload,
  onOpenChat,
  openDecisions,
  onSteerHandle,
}: {
  taskId: string;
  swarm: TaskSwarmState | null;
  swarmInstanceSlug?: string | null;
  profiles: ProfileOption[];
  assignedAgentLabel?: string;
  assignedChatId?: string | null;
  isAssignedWorking?: boolean;
  onReload: () => void;
  onOpenChat: (chatId: string) => void;
  openDecisions?: ChannelTask["open_decisions"];
  onSteerHandle: (handle: string) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [addingProfile, setAddingProfile] = useState<ProfileOption | null>(null);
  const [workerHandle, setWorkerHandle] = useState("");
  const [workerBrief, setWorkerBrief] = useState("");

  const members = swarm?.members ?? [];
  const activeCount = members.filter((m) => m.status === "working" || m.status === "idle").length;

  const handleToggleSwarmPause = async () => {
    if (!swarm || busy) return;
    setBusy(true);
    try {
      await setTaskSwarmPaused(taskId, !swarm.paused);
      onReload();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update swarm state");
    } finally {
      setBusy(false);
    }
  };

  const handleToggleMemberPause = async (m: TaskSwarmMember) => {
    if (busy) return;
    setBusy(true);
    try {
      const next: TaskSwarmStatus = m.status === "paused" ? "idle" : "paused";
      await updateTaskSwarmMember(taskId, m.id, next);
      onReload();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update worker");
    } finally {
      setBusy(false);
    }
  };

  const handleSpawnWorker = async () => {
    if (!addingProfile || busy) return;
    setBusy(true);
    try {
      await addTaskSwarmMember(taskId, {
        profile_id: addingProfile.id,
        handle: workerHandle.trim() || undefined,
        role: "worker",
        brief: workerBrief.trim(),
        start: Boolean(workerBrief.trim()),
      });
      setAddingProfile(null);
      setWorkerHandle("");
      setWorkerBrief("");
      onReload();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not add worker");
    } finally {
      setBusy(false);
    }
  };

  const resolvedSwarmTitle = swarmInstanceSlug?.trim() || "";

  if (members.length === 0 && !assignedAgentLabel && !resolvedSwarmTitle && profiles.length === 0) return null;

  return (
    <section aria-label="Swarm roster" className="border-t border-border/50 pt-4">
      <div className="flex items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
          <FadeText
            className={`min-w-0 font-medium ${
              resolvedSwarmTitle ? "font-mono text-foreground" : "text-muted-foreground"
            }`}
          >
            {resolvedSwarmTitle || "Swarm"}
          </FadeText>
          {members.length > 0 ? (
            <span className="shrink-0 tabular-nums text-muted-foreground/75">
              {" · "}
              {swarm?.paused ? "paused" : `${activeCount} active`}
              {swarm && swarm.max_turns > 0 ? ` · ${swarm.total_turns}/${swarm.max_turns} turns` : ""}
            </span>
          ) : assignedAgentLabel ? (
            <span className="shrink-0 tabular-nums text-muted-foreground/75">
              {" · "}
              {isAssignedWorking ? "1 working" : "1 active"}
            </span>
          ) : null}
        </div>

        <div className="flex shrink-0 items-center gap-1">
          {members.length > 0 && swarm && (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={busy}
              onClick={() => void handleToggleSwarmPause()}
              className="h-6 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
            >
              <Icon icon={swarm.paused ? PlayIcon : PauseIcon} className="size-3" aria-hidden="true" />
              <span>{swarm.paused ? "Resume" : "Pause"}</span>
            </Button>
          )}
          {profiles.length > 0 && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  disabled={busy}
                  className="h-6 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                >
                  <Icon icon={Add01Icon} className="size-3" aria-hidden="true" />
                  <span>Add worker</span>
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="max-h-64 w-56 overflow-y-auto">
                <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">
                  Spawn agent onto task
                </DropdownMenuLabel>
                {profiles.map((p) => (
                  <DropdownMenuItem
                    key={p.id}
                    onSelect={() => {
                      setAddingProfile(p);
                      setWorkerHandle("");
                      setWorkerBrief("");
                    }}
                  >
                    <Icon
                      icon={Robot01Icon}
                      className="size-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                      aria-hidden="true"
                    />
                    <FadeText className="min-w-0 flex-1">{p.label}</FadeText>
                  </DropdownMenuItem>
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
          )}
        </div>
      </div>

      {addingProfile && (
        <div className="mt-2.5 space-y-2 rounded-lg bg-[var(--chat-composer-background,var(--secondary))] p-2.5">
          <div className="flex items-center justify-between gap-2 text-xs">
            <span className="font-medium text-foreground">Add {addingProfile.label}</span>
            <button
              type="button"
              onClick={() => setAddingProfile(null)}
              aria-label="Cancel add worker"
              className="text-muted-foreground hover:text-foreground"
            >
              <Icon icon={Cancel01Icon} className="size-3.5" aria-hidden="true" />
            </button>
          </div>
          <input
            type="text"
            value={workerHandle}
            onChange={(e) => setWorkerHandle(e.target.value)}
            placeholder="Handle (optional, e.g. worker-1)"
            aria-label="Worker handle"
            className="w-full border-0 bg-transparent text-xs text-foreground placeholder:text-muted-foreground shadow-none outline-none"
          />
          <textarea
            rows={2}
            value={workerBrief}
            onChange={(e) => setWorkerBrief(e.target.value)}
            placeholder="Brief / slice for this worker (leave blank to add idle)…"
            aria-label="Worker brief"
            className="w-full resize-none border-0 bg-transparent text-xs leading-relaxed text-foreground placeholder:text-muted-foreground shadow-none outline-none"
          />
          <div className="flex justify-end">
            <Button
              type="button"
              size="sm"
              disabled={busy}
              onClick={() => void handleSpawnWorker()}
              className="h-6 px-2.5 text-xs"
            >
              {workerBrief.trim() ? "Spawn & start" : "Add to roster"}
            </Button>
          </div>
        </div>
      )}

      {members.length === 0 && assignedAgentLabel && (
        <ul className="mt-2 divide-y divide-border/40">
          <li className="group flex items-center justify-between gap-2 py-1.5 text-xs">
            <div className="flex min-w-0 flex-1 items-center gap-2">
              <span
                aria-hidden="true"
                className={`size-1.5 shrink-0 rounded-full ${
                  isAssignedWorking ? "animate-pulse bg-blue-500" : "bg-muted-foreground/50"
                }`}
              />
              <FadeText className="min-w-0 font-medium text-foreground">{assignedAgentLabel}</FadeText>
              <span className="shrink-0 text-muted-foreground">{isAssignedWorking ? "Working…" : "Idle"}</span>
            </div>

            {assignedChatId && (
              <div className="flex shrink-0 items-center gap-1">
                <button
                  type="button"
                  onClick={() => onOpenChat(assignedChatId)}
                  className="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 text-left font-medium text-blue-600 whitespace-nowrap transition-colors hover:bg-accent/60 dark:text-blue-400"
                >
                  <span>Open thread</span>
                  <Icon icon={ArrowRight02Icon} className="size-3 shrink-0" aria-hidden="true" />
                </button>
              </div>
            )}
          </li>
        </ul>
      )}

      {members.length === 0 && !assignedAgentLabel && !addingProfile && (
        <p className="mt-2 text-xs text-muted-foreground/75">
          No swarm workers yet. Click Add worker to spawn agents onto this task.
        </p>
      )}

      {members.length > 0 && (
        <ul className="mt-2 divide-y divide-border/40">
          {members.map((m) => {
            const question = openDecisions?.find((decision) => decision.worker_handle === m.handle);
            const metaParts = [
              question ? "Awaiting decision" : swarmStatusLabel(m.status),
              m.role,
              question && m.status === "paused" ? "paused" : null,
              m.model_override || m.model_route,
              m.harness,
            ].filter(Boolean);
            return (
              <li key={m.id} className="group flex items-center justify-between gap-2 py-1.5 text-xs">
                <div className="flex min-w-0 flex-1 items-center gap-2">
                  <span
                    aria-hidden="true"
                    className={`size-1.5 shrink-0 rounded-full ${question ? "bg-amber-500" : swarmStatusDotClass(m.status)}`}
                  />
                  <div className="min-w-0 flex-1">
                    <FadeText className="font-medium text-foreground" title={`@${m.handle}`}>
                      @{m.handle}
                    </FadeText>
                    <FadeText className="text-muted-foreground" title={metaParts.join(" · ")}>
                      {metaParts.join(" · ")}
                    </FadeText>
                  </div>
                </div>

                <div className="flex shrink-0 items-center gap-1">
                  {m.status !== "done" && m.status !== "failed" && (
                    <button
                      type="button"
                      title={`Steer @${m.handle}`}
                      aria-label={`Steer @${m.handle}`}
                      onClick={() => onSteerHandle(m.handle)}
                      className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent/60 hover:text-foreground"
                    >
                      <Icon icon={AtIcon} className="size-3" aria-hidden="true" />
                    </button>
                  )}
                  {m.status !== "done" && (
                    <button
                      type="button"
                      disabled={busy}
                      title={m.status === "paused" ? `Resume @${m.handle}` : `Pause @${m.handle}`}
                      aria-label={m.status === "paused" ? `Resume @${m.handle}` : `Pause @${m.handle}`}
                      onClick={() => void handleToggleMemberPause(m)}
                      className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent/60 hover:text-foreground"
                    >
                      <Icon icon={m.status === "paused" ? PlayIcon : PauseIcon} className="size-3" aria-hidden="true" />
                    </button>
                  )}
                  {m.chat_id && (
                    <button
                      type="button"
                      onClick={() => onOpenChat(m.chat_id!)}
                      className="inline-flex items-center gap-0.5 rounded-md px-1.5 py-0.5 font-medium text-blue-600 transition-colors hover:bg-accent/60 dark:text-blue-400"
                    >
                      <span>Thread</span>
                      <Icon icon={ArrowRight02Icon} className="size-3" aria-hidden="true" />
                    </button>
                  )}
                </div>
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}
