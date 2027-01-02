import { useEffect, useMemo, useState } from "react";
import {
  ArrowDown01Icon,
  ArrowRight01Icon,
  GitBranchIcon,
  LinkSquare02Icon,
  SentIcon,
  SquareIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import { Spinner } from "@guild/ui/components/spinner";
import type { ChatSubagentNode } from "../../../lib/api/chats";
import {
  cancelSubagent,
  isActiveSubagentStatus,
  listThreadSubagents,
  steerSubagent,
  type SubagentRunRow,
} from "../../../lib/api/runtime";
import { CHAT_COLUMN_CLASS } from "../blocks";

interface SubagentPanelItem {
  id: string;
  role: string;
  mode: string;
  status: string;
  depth: number;
  childChatId: string | null;
  prompt: string;
  resultSummary?: string;
  errorMessage?: string;
  createdAt?: string;
}

function statusDotClass(status: string): string {
  switch (status) {
    case "spawning":
    case "running":
    case "pending":
    case "queued":
      return "bg-primary animate-pulse";
    case "waiting_approval":
      return "bg-amber-500 animate-pulse";
    case "completed":
    case "succeeded":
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
    case "queued":
      return "Pending";
    case "completed":
    case "succeeded":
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

function previewText(sub: SubagentPanelItem): string {
  if ((sub.status === "failed" || sub.status === "timed_out") && sub.errorMessage?.trim()) {
    return stripMarkdown(sub.errorMessage);
  }
  if ((sub.status === "completed" || sub.status === "succeeded") && sub.resultSummary?.trim()) {
    return stripMarkdown(sub.resultSummary);
  }
  return stripMarkdown(sub.prompt);
}

function normalizeStatus(node: ChatSubagentNode): string {
  const raw = node.run_status?.trim() || node.status?.trim() || "";
  if (raw === "succeeded") return "completed";
  if (raw === "queued") return "pending";
  return raw || "running";
}

function toPanelItems(chatId: string | null, nodes: readonly ChatSubagentNode[]): SubagentPanelItem[] {
  if (!chatId || nodes.length === 0) return [];
  const items: SubagentPanelItem[] = [];
  for (const node of nodes) {
    if (!node.run_id) continue;
    // Skip the open thread's own root node (e.g. when viewing a child subagent thread).
    if (node.thread_id === chatId || node.child_chat_id === chatId) continue;
    const childChatId = node.child_chat_id ?? (node.chat_id && node.chat_id !== chatId ? node.chat_id : null);
    items.push({
      id: node.run_id,
      role: node.role?.trim() || node.agent_name?.trim() || "subagent",
      mode: node.mode?.trim() || "sync",
      status: normalizeStatus(node),
      depth: node.depth,
      childChatId,
      prompt: node.prompt?.trim() || node.title?.trim() || "",
      resultSummary: node.result_summary,
      errorMessage: node.error_message,
      createdAt: node.created_at,
    });
  }
  items.sort((a, b) => {
    if (a.createdAt && b.createdAt && a.createdAt !== b.createdAt) {
      return b.createdAt.localeCompare(a.createdAt);
    }
    if (a.depth !== b.depth) return a.depth - b.depth;
    return a.id.localeCompare(b.id);
  });
  return items;
}

function rowToPanelItem(row: SubagentRunRow): SubagentPanelItem {
  return {
    id: row.id,
    role: row.role?.trim() || "subagent",
    mode: row.mode?.trim() || "sync",
    status: row.status,
    depth: row.depth,
    childChatId: row.child_chat_id ?? null,
    prompt: row.prompt?.trim() || "",
    resultSummary: row.result_text ?? undefined,
    errorMessage: row.error_text ?? undefined,
    createdAt: row.created_at,
  };
}

export function SubagentsPanel({
  chatId,
  nodes,
  readOnly = false,
  onOpenChat,
}: {
  chatId: string | null;
  nodes: readonly ChatSubagentNode[];
  readOnly?: boolean;
  onOpenChat: (childChatId: string) => void;
}) {
  const [expanded, setExpanded] = useState(true);
  const [steerTargetId, setSteerTargetId] = useState<string | null>(null);
  const [steerDraft, setSteerDraft] = useState("");
  const [steeringId, setSteeringId] = useState<string | null>(null);
  const [cancellingId, setCancellingId] = useState<string | null>(null);
  const [showAllCompleted, setShowAllCompleted] = useState(false);
  const [extraCompleted, setExtraCompleted] = useState<SubagentPanelItem[] | null>(null);
  const [loadingOlder, setLoadingOlder] = useState(false);

  // Clear local draft & expansion state when switching threads.
  useEffect(() => {
    setSteerTargetId(null);
    setSteerDraft("");
    setShowAllCompleted(false);
    setExtraCompleted(null);
  }, [chatId]);

  const rootMeta = useMemo(() => {
    if (!chatId) return null;
    return nodes.find((n) => n.thread_id === chatId || n.chat_id === chatId) ?? null;
  }, [chatId, nodes]);

  const baseSubagents = useMemo(() => toPanelItems(chatId, nodes), [chatId, nodes]);
  const subagents = useMemo(() => {
    if (!showAllCompleted || !extraCompleted) return baseSubagents;
    const byId = new Map<string, SubagentPanelItem>();
    for (const item of extraCompleted) byId.set(item.id, item);
    // Live socket items win over fetched older snapshot for active runs.
    for (const item of baseSubagents) byId.set(item.id, item);
    return Array.from(byId.values()).sort((a, b) => {
      const aActive = isActiveSubagentStatus(a.status) ? 0 : 1;
      const bActive = isActiveSubagentStatus(b.status) ? 0 : 1;
      if (aActive !== bActive) return aActive - bActive;
      if (a.createdAt && b.createdAt && a.createdAt !== b.createdAt) {
        return b.createdAt.localeCompare(a.createdAt);
      }
      return a.id.localeCompare(b.id);
    });
  }, [baseSubagents, showAllCompleted, extraCompleted]);

  const activeCount = subagents.filter((s) => isActiveSubagentStatus(s.status)).length;
  const totalCount = Math.max(rootMeta?.total_children ?? 0, subagents.length);
  const hiddenCompletedCount = showAllCompleted ? 0 : (rootMeta?.hidden_completed_count ?? 0);

  const handleToggleOlder = async () => {
    if (!chatId || loadingOlder) return;
    if (showAllCompleted) {
      setShowAllCompleted(false);
      return;
    }
    setLoadingOlder(true);
    try {
      const page = await listThreadSubagents(chatId, { includeAll: true });
      setExtraCompleted(page.subagents.map(rowToPanelItem));
      setShowAllCompleted(true);
    } catch (cause) {
      toast.error("Could not load older subagents", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    } finally {
      setLoadingOlder(false);
    }
  };

  const handleSteer = async (sub: SubagentPanelItem) => {
    const text = steerDraft.trim();
    if (!text || steeringId) return;
    setSteeringId(sub.id);
    try {
      await steerSubagent(sub.id, text);
      setSteerDraft("");
      setSteerTargetId(null);
      toast.success("Steer sent", { description: sub.role || "Subagent" });
    } catch (cause) {
      toast.error("Could not steer subagent", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    } finally {
      setSteeringId(null);
    }
  };

  const handleCancel = async (sub: SubagentPanelItem) => {
    if (cancellingId) return;
    setCancellingId(sub.id);
    try {
      await cancelSubagent(sub.id);
      toast.success("Subagent cancelled", { description: sub.role || "Subagent" });
    } catch (cause) {
      toast.error("Could not cancel subagent", {
        description: cause instanceof Error ? cause.message : String(cause),
      });
    } finally {
      setCancellingId(null);
    }
  };

  if (!chatId || (subagents.length === 0 && totalCount === 0)) return null;

  return (
    <div className="shrink-0 border-b border-border/70 bg-muted/25 px-3 py-1.5 sm:px-4">
      <div className={CHAT_COLUMN_CLASS}>
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          aria-expanded={expanded}
          className="flex w-full items-center justify-between gap-2 py-1 text-left text-sm text-muted-foreground transition-colors hover:text-foreground"
        >
          <span className="flex min-w-0 items-center gap-2">
            {expanded ? (
              <Icon icon={ArrowDown01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
            ) : (
              <Icon icon={ArrowRight01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
            )}
            <Icon icon={GitBranchIcon} className="size-3.5 shrink-0" aria-hidden="true" />
            <span className="font-medium text-foreground">Subagents</span>
            <span className="tabular-nums text-muted-foreground">
              {activeCount > 0 ? `${activeCount} active · ${totalCount} total` : `${totalCount} total`}
            </span>
          </span>
          {activeCount > 0 && (
            <span className="inline-flex items-center gap-1.5 text-sm font-medium text-primary">
              <span className="size-1.5 rounded-full bg-primary animate-pulse" aria-hidden="true" />
              Active
            </span>
          )}
        </button>

        {expanded && (
          <div data-scrollable className="mt-1 max-h-48 space-y-1.5 overflow-y-auto overscroll-none pb-1">
            {subagents.map((sub) => {
              const isActive = isActiveSubagentStatus(sub.status);
              const isSteeringThis = steerTargetId === sub.id;
              const preview = previewText(sub);
              const transcriptHref = sub.childChatId ? `/thread/${encodeURIComponent(sub.childChatId)}` : null;
              const friendlyStatus = statusLabel(sub.status);

              return (
                <div
                  key={sub.id}
                  className="rounded-lg border border-border/80 bg-card/80 px-3 py-2 text-sm shadow-2xs"
                >
                  <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                    <span
                      className={`size-2 shrink-0 rounded-full ${statusDotClass(sub.status)}`}
                      title={friendlyStatus}
                      aria-label={`Status: ${friendlyStatus}`}
                    />
                    <span className="font-medium text-foreground">{sub.role || "subagent"}</span>
                    <span className="font-mono text-sm text-muted-foreground">{sub.mode || "sync"}</span>
                    <span className="text-muted-foreground" aria-hidden="true">
                      ·
                    </span>
                    <span
                      className={`text-sm ${
                        sub.status === "waiting_approval"
                          ? "font-medium text-amber-600 dark:text-amber-400"
                          : "text-muted-foreground"
                      }`}
                    >
                      {friendlyStatus}
                    </span>
                    {sub.depth > 1 && <span className="text-sm text-muted-foreground">depth {sub.depth}</span>}

                    <div className="ml-auto flex shrink-0 items-center gap-1">
                      {transcriptHref && sub.childChatId && (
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
                            onOpenChat(sub.childChatId!);
                          }}
                          className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-sm font-medium text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                        >
                          Open transcript
                          <Icon icon={LinkSquare02Icon} className="size-3" aria-hidden="true" />
                        </a>
                      )}
                      {isActive && !readOnly && (
                        <>
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            className="h-6 px-2 text-sm"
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
                            className="h-6 px-2 text-sm text-destructive hover:text-destructive"
                            onClick={() => void handleCancel(sub)}
                          >
                            {cancellingId === sub.id ? (
                              <Spinner className="size-3" />
                            ) : (
                              <Icon icon={SquareIcon} className="size-2.5 fill-current" />
                            )}
                            Cancel
                          </Button>
                        </>
                      )}
                    </div>
                  </div>

                  {preview && (
                    <FadeText
                      as="p"
                      className={`mt-1 ${
                        sub.status === "failed" || sub.status === "timed_out"
                          ? "text-destructive"
                          : "text-muted-foreground"
                      }`}
                    >
                      {preview}
                    </FadeText>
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
                        className="h-7 flex-1 text-sm"
                        onChange={(e) => setSteerDraft(e.currentTarget.value)}
                      />
                      <Button
                        type="submit"
                        size="sm"
                        disabled={steeringId === sub.id || !steerDraft.trim()}
                        className="h-7 px-2.5 text-sm"
                      >
                        {steeringId === sub.id ? (
                          <Spinner className="size-3" />
                        ) : (
                          <Icon icon={SentIcon} className="size-3" />
                        )}
                        Send
                      </Button>
                    </form>
                  )}
                </div>
              );
            })}

            {(hiddenCompletedCount > 0 || showAllCompleted) && (
              <button
                type="button"
                disabled={loadingOlder}
                onClick={() => void handleToggleOlder()}
                className="block w-full py-1 text-left text-xs text-muted-foreground hover:text-foreground"
              >
                {loadingOlder
                  ? "Loading older completed subagents…"
                  : showAllCompleted
                    ? "Show recent completed only"
                    : `+ ${hiddenCompletedCount} older completed · Show all`}
              </button>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
