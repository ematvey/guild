import { useCallback, useEffect, useRef, useState } from "react";
import { ChevronDown, ChevronRight, ExternalLink, GitBranch, Loader2, Send, Square } from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import {
  cancelSubagent,
  isActiveSubagentStatus,
  listThreadSubagents,
  steerSubagent,
  type SubagentRunRow,
} from "../../../lib/api/runtime";
import { CHAT_COLUMN_CLASS } from "../blocks";

const POLL_INTERVAL_MS = 3000;

function statusDotClass(status: string): string {
  switch (status) {
    case "spawning":
    case "running":
    case "pending":
      return "bg-primary animate-pulse";
    case "waiting_approval":
      return "bg-amber-500 animate-pulse";
    case "completed":
      return "bg-emerald-500";
    case "failed":
    case "timed_out":
      return "bg-destructive";
    default:
      return "bg-muted-foreground/50";
  }
}

function statusLabel(status: string): string {
  switch (status) {
    case "spawning":
      return "Starting";
    case "waiting_approval":
      return "Waiting for approval";
    case "running":
      return "Running";
    case "pending":
      return "Pending";
    case "completed":
      return "Completed";
    case "failed":
      return "Failed";
    case "cancelled":
      return "Cancelled";
    case "timed_out":
      return "Timed out";
    default:
      return status;
  }
}

function previewText(sub: SubagentRunRow): string {
  if ((sub.status === "failed" || sub.status === "timed_out") && sub.error_text?.trim()) {
    return stripMarkdown(sub.error_text);
  }
  if (sub.status === "completed" && sub.result_text?.trim()) return stripMarkdown(sub.result_text);
  return stripMarkdown(sub.prompt);
}

export function SubagentsPanel({
  chatId,
  busy = false,
  refreshSignal = 0,
  readOnly = false,
  onOpenChat,
}: {
  chatId: string | null;
  busy?: boolean;
  refreshSignal?: number;
  readOnly?: boolean;
  onOpenChat: (childChatId: string) => void;
}) {
  const [subagents, setSubagents] = useState<SubagentRunRow[]>([]);
  const [expanded, setExpanded] = useState(true);
  const [steerTargetId, setSteerTargetId] = useState<string | null>(null);
  const [steerDraft, setSteerDraft] = useState("");
  const [steeringId, setSteeringId] = useState<string | null>(null);
  const [cancellingId, setCancellingId] = useState<string | null>(null);
  const activeChatRef = useRef<string | null>(chatId);
  activeChatRef.current = chatId;

  const fetchSubagents = useCallback(async (targetChatId: string) => {
    try {
      const res = await listThreadSubagents(targetChatId);
      if (activeChatRef.current !== targetChatId) return;
      setSubagents(Array.isArray(res?.subagents) ? res.subagents : []);
    } catch {
      // Quietly ignore transient errors or threads that do not exist yet.
    }
  }, []);

  // Clear stale rows when switching threads.
  useEffect(() => {
    setSteerTargetId(null);
    setSteerDraft("");
    setSubagents([]);
  }, [chatId]);

  // Fetch on mount, chat switch, or when turn/subagent activity changes.
  useEffect(() => {
    if (!chatId) return;
    void fetchSubagents(chatId);
  }, [chatId, busy, refreshSignal, fetchSubagents]);

  const activeCount = subagents.filter((s) => isActiveSubagentStatus(s.status)).length;
  const hasActive = activeCount > 0;

  // Poll every 3s ONLY while at least one subagent is active (spawning, running, waiting_approval, or pending).
  useEffect(() => {
    if (!chatId || !hasActive) return;
    const timer = window.setInterval(() => {
      void fetchSubagents(chatId);
    }, POLL_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [chatId, hasActive, fetchSubagents]);

  const handleSteer = async (sub: SubagentRunRow) => {
    const text = steerDraft.trim();
    if (!text || steeringId) return;
    setSteeringId(sub.id);
    try {
      await steerSubagent(sub.id, text);
      setSteerDraft("");
      setSteerTargetId(null);
      toast.success("Steer sent", { description: sub.role || "Subagent" });
      if (chatId) void fetchSubagents(chatId);
    } catch (cause) {
      toast.error("Could not steer subagent", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    } finally {
      setSteeringId(null);
    }
  };

  const handleCancel = async (sub: SubagentRunRow) => {
    if (cancellingId) return;
    setCancellingId(sub.id);
    try {
      await cancelSubagent(sub.id);
      toast.success("Subagent cancelled", { description: sub.role || "Subagent" });
      if (chatId) await fetchSubagents(chatId);
    } catch (cause) {
      toast.error("Could not cancel subagent", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    } finally {
      setCancellingId(null);
    }
  };

  if (!chatId || subagents.length === 0) return null;

  return (
    <div className="shrink-0 border-b border-border/70 bg-muted/25 px-3 py-1.5 sm:px-4">
      <div className={CHAT_COLUMN_CLASS}>
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          aria-expanded={expanded}
          className="flex w-full items-center justify-between gap-2 py-1 text-left text-xs text-muted-foreground transition-colors hover:text-foreground"
        >
          <span className="flex min-w-0 items-center gap-2">
            {expanded ? (
              <ChevronDown className="size-3.5 shrink-0" aria-hidden="true" />
            ) : (
              <ChevronRight className="size-3.5 shrink-0" aria-hidden="true" />
            )}
            <GitBranch className="size-3.5 shrink-0" aria-hidden="true" />
            <span className="font-medium text-foreground">Subagents</span>
            <span className="tabular-nums text-muted-foreground">
              {activeCount > 0 ? `${activeCount} active · ${subagents.length} total` : `${subagents.length} total`}
            </span>
          </span>
          {activeCount > 0 && (
            <span className="inline-flex items-center gap-1.5 text-2xs font-medium text-primary">
              <span className="size-1.5 rounded-full bg-primary animate-pulse" aria-hidden="true" />
              Active
            </span>
          )}
        </button>

        {expanded && (
          <div className="mt-1 space-y-1.5 pb-1">
            {subagents.map((sub) => {
              const isActive = isActiveSubagentStatus(sub.status);
              const isSteeringThis = steerTargetId === sub.id;
              const preview = previewText(sub);
              const transcriptHref = sub.child_chat_id ? `/thread/${encodeURIComponent(sub.child_chat_id)}` : null;
              const friendlyStatus = statusLabel(sub.status);

              return (
                <div
                  key={sub.id}
                  className="rounded-lg border border-border/80 bg-card/80 px-3 py-2 text-xs shadow-2xs"
                >
                  <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                    <span
                      className={`size-2 shrink-0 rounded-full ${statusDotClass(sub.status)}`}
                      title={friendlyStatus}
                      aria-label={`Status: ${friendlyStatus}`}
                    />
                    <span className="font-medium text-foreground">{sub.role || "subagent"}</span>
                    <Badge variant="outline" className="h-4 px-1.5 font-mono text-2xs">
                      {sub.mode || "sync"}
                    </Badge>
                    {sub.status === "spawning" || sub.status === "waiting_approval" ? (
                      <Badge
                        variant={sub.status === "waiting_approval" ? "secondary" : "outline"}
                        className={`h-4 px-1.5 text-2xs ${
                          sub.status === "waiting_approval"
                            ? "border-amber-500/30 bg-amber-500/15 text-amber-700 dark:text-amber-300"
                            : ""
                        }`}
                      >
                        {friendlyStatus}
                      </Badge>
                    ) : (
                      <span className="text-2xs text-muted-foreground">{friendlyStatus}</span>
                    )}
                    {sub.depth > 1 && <span className="text-2xs text-muted-foreground">depth {sub.depth}</span>}

                    <div className="ml-auto flex shrink-0 items-center gap-1">
                      {transcriptHref && sub.child_chat_id && (
                        <a
                          href={transcriptHref}
                          onClick={(event) => {
                            if (
                              event.button !== 0 ||
                              event.ctrlKey ||
                              event.metaKey ||
                              event.shiftKey ||
                              event.altKey
                            ) {
                              return;
                            }
                            event.preventDefault();
                            onOpenChat(sub.child_chat_id!);
                          }}
                          className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-2xs font-medium text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                        >
                          Open transcript
                          <ExternalLink className="size-3" aria-hidden="true" />
                        </a>
                      )}
                      {isActive && !readOnly && (
                        <>
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            className="h-6 px-2 text-2xs"
                            onClick={() => {
                              setSteerTargetId(isSteeringThis ? null : sub.id);
                              setSteerDraft("");
                            }}
                          >
                            Steer
                          </Button>
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            disabled={cancellingId === sub.id}
                            className="h-6 px-2 text-2xs text-destructive hover:text-destructive"
                            onClick={() => void handleCancel(sub)}
                          >
                            {cancellingId === sub.id ? (
                              <Loader2 className="size-3 animate-spin" />
                            ) : (
                              <Square className="size-2.5 fill-current" />
                            )}
                            Cancel
                          </Button>
                        </>
                      )}
                    </div>
                  </div>

                  {preview && (
                    <p
                      className={`mt-1 line-clamp-1 ${
                        sub.status === "failed" || sub.status === "timed_out"
                          ? "text-destructive"
                          : "text-muted-foreground"
                      }`}
                      title={preview}
                    >
                      {preview}
                    </p>
                  )}

                  {isActive && isSteeringThis && !readOnly && (
                    <form
                      className="mt-2 flex items-center gap-1.5"
                      onSubmit={(event) => {
                        event.preventDefault();
                        void handleSteer(sub);
                      }}
                    >
                      <Input
                        autoFocus
                        value={steerDraft}
                        disabled={steeringId === sub.id}
                        placeholder={`Send guidance to ${sub.role || "subagent"}…`}
                        className="h-7 flex-1 text-xs"
                        onChange={(e) => setSteerDraft(e.currentTarget.value)}
                      />
                      <Button
                        type="submit"
                        size="sm"
                        disabled={steeringId === sub.id || !steerDraft.trim()}
                        className="h-7 px-2.5 text-xs"
                      >
                        {steeringId === sub.id ? (
                          <Loader2 className="size-3 animate-spin" />
                        ) : (
                          <Send className="size-3" />
                        )}
                        Send
                      </Button>
                    </form>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}
