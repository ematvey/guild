import { useEffect, useRef, useState } from "react";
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
import { reviewTask, type ChannelTask } from "../../lib/api/channel-tasks";
import {
  addSwarmPeer,
  getSwarmInstance,
  setSwarmInstancePaused,
  updateSwarmPeer,
  type SwarmInstance,
  type SwarmPeer,
  type SwarmStatus,
} from "../../lib/api/swarms";

interface ProfileOption {
  id: string;
  slug: string;
  label: string;
}

function swarmStatusDotClass(status: SwarmStatus): string {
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

function swarmStatusLabel(status: SwarmStatus): string {
  switch (status) {
    case "working":
      return "working";
    case "paused":
      return "paused";
    case "done":
      return "stopped";
    case "failed":
      return "failed";
    default:
      return "idle";
  }
}

export function TaskReviewBar({ task }: { task: ChannelTask; swarm?: SwarmInstance | null }) {
  const [busy, setBusy] = useState(false);
  const [requesting, setRequesting] = useState(false);
  const [feedback, setFeedback] = useState("");
  const feedbackRef = useRef<HTMLTextAreaElement>(null);

  useEffect(() => {
    if (requesting) feedbackRef.current?.focus();
  }, [requesting]);

  if (task.status !== "needs_review") return null;

  async function submit(action: "approve" | "request_changes") {
    if (busy) return;
    setBusy(true);
    try {
      await reviewTask(task.id, action, feedback.trim());
      toast.success(action === "approve" ? "Approved and completed" : "Changes requested");
      setFeedback("");
      setRequesting(false);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "Could not update task");
    } finally {
      setBusy(false);
    }
  }

  return (
    <section
      aria-label="Review sign-off"
      className="min-w-0 space-y-2 border-t border-border/50 pt-3 text-xs [overflow-wrap:anywhere]"
    >
      <p className="font-medium">Ready for review</p>
      {requesting && (
        <textarea
          ref={feedbackRef}
          aria-label="Review feedback"
          rows={2}
          className="w-full rounded-md border-0 bg-muted/50 px-2.5 py-2 text-xs text-foreground outline-none"
          disabled={busy}
          value={feedback}
          onChange={(e) => setFeedback(e.target.value)}
          placeholder="Describe the changes needed…"
        />
      )}
      <div className="flex flex-wrap justify-end gap-2">
        <Button
          size="sm"
          variant="ghost"
          disabled={busy}
          onClick={() => {
            setRequesting(!requesting);
            setFeedback("");
          }}
        >
          {requesting ? "Cancel" : "Request changes"}
        </Button>
        {requesting ? (
          <Button size="sm" disabled={busy || !feedback.trim()} onClick={() => void submit("request_changes")}>
            Send feedback
          </Button>
        ) : (
          <Button size="sm" disabled={busy} onClick={() => void submit("approve")}>
            <Icon icon={CheckmarkCircle02Icon} className="size-3.5" aria-hidden="true" />
            Approve &amp; complete
          </Button>
        )}
      </div>
    </section>
  );
}

export function TaskSwarmRoster({
  instanceId,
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
  taskId?: string;
  instanceId?: string | null;
  swarm: SwarmInstance | null;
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
  const [showAllDormant, setShowAllDormant] = useState(false);
  const [expandedPeers, setExpandedPeers] = useState<SwarmPeer[] | null>(null);
  const [loadingDormant, setLoadingDormant] = useState(false);

  const resolvedInstanceId = swarm?.id || instanceId || "";

  useEffect(() => {
    setShowAllDormant(false);
    setExpandedPeers(null);
  }, [resolvedInstanceId]);

  const basePeers = swarm?.peers ?? [];
  const peers = showAllDormant && expandedPeers ? expandedPeers : basePeers;
  const totalPeers = swarm?.total_peers ?? basePeers.length;
  const dormantCount = swarm?.dormant_count ?? 0;
  const workingCount = peers.filter((p) => p.status === "working" || p.working).length;

  const handleToggleDormant = async () => {
    if (!resolvedInstanceId || loadingDormant) return;
    if (showAllDormant) {
      setShowAllDormant(false);
      return;
    }
    setLoadingDormant(true);
    try {
      const full = await getSwarmInstance(resolvedInstanceId, { includeDormant: true });
      setExpandedPeers(full.peers);
      setShowAllDormant(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not load dormant participants");
    } finally {
      setLoadingDormant(false);
    }
  };

  const handleToggleSwarmPause = async () => {
    if (!swarm || !resolvedInstanceId || busy) return;
    setBusy(true);
    try {
      await setSwarmInstancePaused(resolvedInstanceId, !swarm.paused);
      onReload();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update swarm state");
    } finally {
      setBusy(false);
    }
  };

  const handleTogglePeerPause = async (p: SwarmPeer) => {
    if (!resolvedInstanceId || busy) return;
    setBusy(true);
    try {
      const next: SwarmStatus = p.status === "paused" ? "idle" : "paused";
      await updateSwarmPeer(resolvedInstanceId, p.id || p.handle, next);
      onReload();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update participant");
    } finally {
      setBusy(false);
    }
  };

  const handleSpawnPeer = async () => {
    if (!addingProfile || !resolvedInstanceId || busy) return;
    setBusy(true);
    try {
      await addSwarmPeer(resolvedInstanceId, {
        profile_id: addingProfile.id,
        handle: workerHandle.trim() || undefined,
        brief: workerBrief.trim(),
        start: true,
      });
      setAddingProfile(null);
      setWorkerHandle("");
      setWorkerBrief("");
      onReload();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not add participant");
    } finally {
      setBusy(false);
    }
  };

  const resolvedSwarmTitle = swarm?.slug?.trim() || swarmInstanceSlug?.trim() || "";

  if (peers.length === 0 && !assignedAgentLabel && !resolvedSwarmTitle) return null;

  return (
    <section aria-label="Swarm roster" className="border-t border-border/50 pt-3">
      <div className="flex flex-wrap items-center justify-between gap-1">
        <div className="flex min-w-0 flex-[1_1_11rem] items-center gap-1.5 text-xs text-muted-foreground">
          <FadeText
            className={`min-w-0 font-medium ${
              resolvedSwarmTitle ? "font-mono text-foreground" : "text-muted-foreground"
            }`}
          >
            {resolvedSwarmTitle || "Swarm"}
          </FadeText>
          {totalPeers > 0 ? (
            <span className="shrink-0 tabular-nums text-muted-foreground/75">
              {" · "}
              {swarm?.paused ? "paused" : `${workingCount} working`}
            </span>
          ) : assignedAgentLabel ? (
            <span className="shrink-0 tabular-nums text-muted-foreground/75">
              {" · "}
              {isAssignedWorking ? "1 working" : "1 active"}
            </span>
          ) : null}
        </div>

        <div className="flex shrink-0 items-center gap-1">
          {resolvedInstanceId && swarm && totalPeers > 0 && (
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
          {resolvedInstanceId && profiles.length > 0 && (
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
                  <span>Add participant</span>
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="max-h-64 w-56 overflow-y-auto">
                <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">
                  Add participant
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
              aria-label="Cancel add participant"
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
            aria-label="Participant handle"
            className="w-full border-0 bg-transparent text-xs text-foreground placeholder:text-muted-foreground shadow-none outline-none"
          />
          <textarea
            rows={2}
            value={workerBrief}
            onChange={(e) => setWorkerBrief(e.target.value)}
            placeholder="Optional instructions for this participant…"
            aria-label="Participant brief"
            className="w-full resize-none border-0 bg-transparent text-xs leading-relaxed text-foreground placeholder:text-muted-foreground shadow-none outline-none"
          />
          <div className="flex justify-end">
            <Button
              type="button"
              size="sm"
              disabled={busy}
              onClick={() => void handleSpawnPeer()}
              className="h-6 px-2.5 text-xs"
            >
              Add participant
            </Button>
          </div>
        </div>
      )}

      {peers.length === 0 && assignedAgentLabel && (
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

      {peers.length === 0 && !assignedAgentLabel && !addingProfile && (
        <p className="mt-2 text-xs text-muted-foreground/75">No participants yet.</p>
      )}

      {peers.length > 0 && (
        <ul className="mt-2 divide-y divide-border/40">
          {peers.map((p) => {
            const metaParts = [swarmStatusLabel(p.status), p.model_override || p.model_route, p.harness].filter(
              Boolean,
            );
            return (
              <li
                key={p.id || p.handle}
                className={`group flex flex-wrap items-center justify-between gap-x-2 py-1.5 text-xs ${p.dormant ? "opacity-70" : ""}`}
              >
                <div className="flex min-w-0 flex-[1_1_13rem] items-center gap-2">
                  <span
                    aria-hidden="true"
                    className={`size-1.5 shrink-0 rounded-full ${swarmStatusDotClass(p.status)}`}
                  />
                  <div className="min-w-0 flex-1">
                    <FadeText className="font-medium text-foreground" title={`@${p.handle}`}>
                      @{p.handle}
                    </FadeText>
                    <FadeText className="text-muted-foreground" title={metaParts.join(" · ")}>
                      {metaParts.join(" · ")}
                    </FadeText>
                  </div>
                </div>

                <div className="ml-auto flex shrink-0 items-center gap-1">
                  {p.status !== "done" && p.status !== "failed" && (
                    <button
                      type="button"
                      title={`Steer @${p.handle}`}
                      aria-label={`Steer @${p.handle}`}
                      onClick={() => onSteerHandle(p.handle)}
                      className="inline-flex size-8 sm:size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent/60 hover:text-foreground"
                    >
                      <Icon icon={AtIcon} className="size-3" aria-hidden="true" />
                    </button>
                  )}
                  {p.status !== "done" && (
                    <button
                      type="button"
                      disabled={busy}
                      title={p.status === "paused" ? `Resume @${p.handle}` : `Pause @${p.handle}`}
                      aria-label={p.status === "paused" ? `Resume @${p.handle}` : `Pause @${p.handle}`}
                      onClick={() => void handleTogglePeerPause(p)}
                      className="inline-flex size-8 sm:size-6 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent/60 hover:text-foreground"
                    >
                      <Icon icon={p.status === "paused" ? PlayIcon : PauseIcon} className="size-3" aria-hidden="true" />
                    </button>
                  )}
                  {p.chat_id && (
                    <button
                      type="button"
                      onClick={() => onOpenChat(p.chat_id!)}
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

      {dormantCount > 0 && resolvedInstanceId && (
        <button
          type="button"
          disabled={loadingDormant}
          onClick={() => void handleToggleDormant()}
          className="mt-2 text-xs text-muted-foreground hover:text-foreground"
        >
          {loadingDormant
            ? "Loading dormant participants…"
            : showAllDormant
              ? "Hide dormant"
              : `+ ${dormantCount} dormant · Show all`}
        </button>
      )}
    </section>
  );
}
