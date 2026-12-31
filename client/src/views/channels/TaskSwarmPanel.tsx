// Design A Task Swarm Roster + Review Sign-Off Bar rendered inside ChannelTaskDrawer.
// Follows DESIGN.md & docs/work-ui.md strictly: zero pill badges, 6px semantic status
// dots, Hugeicons at 1.85 stroke, FadeText overflow, borderless inputs.

import { useState } from "react";
import {
  Add01Icon,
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
  setTaskSwarmPaused,
  updateTaskSwarmMember,
  type ChannelTask,
  type TaskSwarmMember,
  type TaskSwarmState,
  type TaskSwarmStatus,
} from "../../lib/api/channel-tasks";
import { upsertChannelTask } from "./channel-tasks-store";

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

export function TaskReviewBar({
  task,
  onReviewed,
}: {
  task: ChannelTask;
  onReviewed?: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [requesting, setRequesting] = useState(false);
  const [feedback, setFeedback] = useState("");

  if (task.status !== "needs_review") return null;

  const handleApprove = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const updated = await reviewTask(task.id, "approve");
      upsertChannelTask(updated);
      toast.success("Approved and completed");
      onReviewed?.();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not approve task");
    } finally {
      setBusy(false);
    }
  };

  const handleRequestChanges = async () => {
    const trimmed = feedback.trim();
    if (!trimmed || busy) return;
    setBusy(true);
    try {
      const updated = await reviewTask(task.id, "request_changes", trimmed);
      upsertChannelTask(updated);
      setFeedback("");
      setRequesting(false);
      toast.success("Changes requested — Lead notified");
      onReviewed?.();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not request changes");
    } finally {
      setBusy(false);
    }
  };

  return (
    <section
      aria-label="Review sign-off"
      className="space-y-2.5 border-y border-border/50 py-3"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2 text-xs">
          <span
            aria-hidden="true"
            className="size-1.5 shrink-0 rounded-full bg-violet-500"
          />
          <span className="font-medium text-foreground">Ready for review</span>
        </div>
        <div className="flex items-center gap-1.5">
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={busy}
            onClick={() => setRequesting((v) => !v)}
            className="h-7 px-2.5 text-xs text-muted-foreground hover:text-foreground"
          >
            Request changes
          </Button>
          <Button
            type="button"
            size="sm"
            disabled={busy}
            onClick={() => void handleApprove()}
            className="h-7 gap-1.5 px-2.5 text-xs"
          >
            <Icon icon={CheckmarkCircle02Icon} className="size-3.5" aria-hidden="true" />
            <span>Approve & complete</span>
          </Button>
        </div>
      </div>

      {requesting && (
        <div className="space-y-2 rounded-lg bg-[var(--chat-composer-background,var(--secondary))] p-2.5">
          <textarea
            rows={2}
            value={feedback}
            onChange={(e) => setFeedback(e.target.value)}
            placeholder="Describe the changes needed — this posts to the task board and wakes the Lead…"
            aria-label="Review feedback"
            className="w-full resize-none border-0 bg-transparent text-xs leading-relaxed text-foreground placeholder:text-muted-foreground shadow-none outline-none"
          />
          <div className="flex items-center justify-end gap-1.5">
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={busy}
              onClick={() => {
                setRequesting(false);
                setFeedback("");
              }}
              className="h-6 px-2 text-xs text-muted-foreground"
            >
              Cancel
            </Button>
            <Button
              type="button"
              size="sm"
              disabled={busy || !feedback.trim()}
              onClick={() => void handleRequestChanges()}
              className="h-6 px-2.5 text-xs"
            >
              Send feedback
            </Button>
          </div>
        </div>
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
  onSteerHandle: (handle: string) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [addingProfile, setAddingProfile] = useState<ProfileOption | null>(null);
  const [workerHandle, setWorkerHandle] = useState("");
  const [workerBrief, setWorkerBrief] = useState("");

  const members = swarm?.members ?? [];
  const activeCount = members.filter(
    (m) => m.status === "working" || m.status === "idle",
  ).length;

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
              {swarm && swarm.max_turns > 0
                ? ` · ${swarm.total_turns}/${swarm.max_turns} turns`
                : ""}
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
              <Icon
                icon={swarm.paused ? PlayIcon : PauseIcon}
                className="size-3"
                aria-hidden="true"
              />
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
            <span className="font-medium text-foreground">
              Add {addingProfile.label}
            </span>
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
              <FadeText className="min-w-0 font-medium text-foreground">
                {assignedAgentLabel}
              </FadeText>
              <span className="shrink-0 text-muted-foreground">
                {isAssignedWorking ? "Working…" : "Idle"}
              </span>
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
            const metaParts = [
              m.role,
              m.model_override || m.model_route,
              m.harness,
              swarmStatusLabel(m.status),
            ].filter(Boolean);
            return (
              <li
                key={m.id}
                className="group flex items-center justify-between gap-2 py-1.5 text-xs"
              >
                <div className="flex min-w-0 flex-1 items-center gap-2">
                  <span
                    aria-hidden="true"
                    className={`size-1.5 shrink-0 rounded-full ${swarmStatusDotClass(m.status)}`}
                  />
                  <span className="shrink-0 font-medium text-foreground">
                    @{m.handle}
                  </span>
                  <FadeText className="min-w-0 flex-1 text-muted-foreground">
                    {metaParts.join(" · ")}
                  </FadeText>
                </div>

                <div className="flex shrink-0 items-center gap-1">
                  <button
                    type="button"
                    title={`Steer @${m.handle}`}
                    aria-label={`Steer @${m.handle}`}
                    onClick={() => onSteerHandle(m.handle)}
                    className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent/60 hover:text-foreground"
                  >
                    <Icon icon={AtIcon} className="size-3" aria-hidden="true" />
                  </button>
                  {m.status !== "done" && (
                    <button
                      type="button"
                      disabled={busy}
                      title={m.status === "paused" ? `Resume @${m.handle}` : `Pause @${m.handle}`}
                      aria-label={m.status === "paused" ? `Resume @${m.handle}` : `Pause @${m.handle}`}
                      onClick={() => void handleToggleMemberPause(m)}
                      className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent/60 hover:text-foreground"
                    >
                      <Icon
                        icon={m.status === "paused" ? PlayIcon : PauseIcon}
                        className="size-3"
                        aria-hidden="true"
                      />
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
