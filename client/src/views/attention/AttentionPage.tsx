// Inbox detail surface (`/attention`): displays the selected task, channel
// `@mention`, unread channel, or blocked chat thread. The Inbox list and filter
// strip live in the shared resizable `ThreadSidebar`.

import { useCallback, useEffect, useMemo, useState } from "react";
import {
  ArrowLeft02Icon,
  AtIcon,
  CheckmarkCircle02Icon,
  HashtagIcon,
  InboxIcon,
  LockIcon,
  Message01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { useIsMobile } from "@guild/ui/hooks/use-mobile";
import type { ChannelMentionItem, ChannelSummary } from "../../lib/api/channels";
import { listBoards, type Board } from "../../lib/api/boards";
import { listAllTasks, type ChannelTask } from "../../lib/api/channel-tasks";
import type { ChatSummary } from "../../lib/api/chats";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { setSyncedBoards, useSyncedBoards } from "../../lib/workspace-sync-store";
import { chatsStore, projectsStore } from "../thread/chat-stores";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";
import type { RouteHashTarget } from "../thread/route";
import { useChannelList } from "../channels/channels-store";
import { applyGlobalTasks, channelTasksStore, useAllTasks } from "../channels/channel-tasks-store";
import { formatTaskIdentifier, getTaskStatusMeta } from "../channels/ChannelBoardView";
import { ChannelMessageBody, navigateInternalPath } from "../channels/ChannelMentions";
import { ChannelTaskDrawer } from "../channels/ChannelTaskDrawer";
import { markInboxMentionReadLocal, refreshInboxMentions, useInboxMentions } from "./inbox-mentions-store";

import { useMemberProfile } from "../../lib/profile-store";
import { decisionTarget, taskInboxItems, type TaskInboxItem } from "./task-inbox";

export { refreshInboxMentions };

export type InboxFilter = "all" | "tasks" | "mentions" | "chats";

export type InboxItem =
  | TaskInboxItem
  | {
      kind: "chat";
      key: string;
      category: "chats";
      timestamp: number;
      isoTime: string;
      chat: ChatSummary;
    }
  | {
      kind: "mention";
      key: string;
      category: "mentions";
      timestamp: number;
      isoTime: string;
      mention: ChannelMentionItem;
    }
  | {
      kind: "channel";
      key: string;
      category: "chats";
      timestamp: number;
      isoTime: string;
      channel: ChannelSummary;
    };

export const INBOX_FILTER_TABS: readonly { id: InboxFilter; label: string }[] = [
  { id: "all", label: "All" },
  { id: "tasks", label: "Tasks" },
  { id: "mentions", label: "Mentions" },
  { id: "chats", label: "Chats" },
];

export function formatInboxRelativeTime(iso: string | null | undefined): string {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "";
  const diffSec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (diffSec < 60) return "now";
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin}m`;
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return `${diffHr}h`;
  const diffDay = Math.floor(diffHr / 24);
  if (diffDay < 14) return `${diffDay}d`;
  return new Date(ts).toLocaleDateString([], { month: "short", day: "numeric" });
}

function formatFullTimestamp(iso: string | null | undefined): string {
  if (!iso) return "";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  return (
    date.toLocaleDateString([], { month: "short", day: "numeric" }) +
    " · " +
    date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })
  );
}

function openChannelWithOptionalHash(
  onOpenChannel: (channelId: string, threadRootId?: string | null) => void,
  channelId: string,
  threadRootId: string | null,
  hash: string | null,
): void {
  if (!hash) {
    onOpenChannel(channelId, threadRootId);
    return;
  }
  const normalized = hash.startsWith("#") ? hash : `#${hash}`;
  const base = `/channels/${encodeURIComponent(channelId)}`;
  const path = threadRootId ? `${base}/t/${encodeURIComponent(threadRootId)}${normalized}` : `${base}${normalized}`;
  navigateInternalPath(path);
}

function extractMessageHash(item: {
  message_seq?: number | null;
  seq?: number | null;
  comment_id?: string | null;
  message_id?: string | null;
}): string | null {
  const seq = item.message_seq ?? item.seq;
  if (typeof seq === "number" && Number.isSafeInteger(seq) && seq >= 1) {
    return `#msg-${seq}`;
  }
  if (item.comment_id) {
    return `#comment-${encodeURIComponent(item.comment_id)}`;
  }
  if (item.message_id) {
    return `#msg-${encodeURIComponent(item.message_id)}`;
  }
  return null;
}

function extractMessageSeq(item: { message_seq?: number | null; seq?: number | null }): number | null {
  const seq = item.message_seq ?? item.seq;
  return typeof seq === "number" && Number.isSafeInteger(seq) && seq >= 1 ? seq : null;
}

/** Shared Inbox data hook used by both `ThreadSidebar` and `AttentionPage`. */
export function useInboxItems(filter: InboxFilter, active = true) {
  const memberId = useMemberProfile()?.id;
  const chats = chatsStore.use();
  const projects = projectsStore.use();
  const channels = useChannelList();
  const { tasks: allTasks, loaded: globalLoaded } = useAllTasks();
  const { items: mentions, loaded: mentionsLoaded } = useInboxMentions();
  const syncedBoards = useSyncedBoards();
  const boards = syncedBoards ?? [];

  useEffect(() => {
    if (!active || globalLoaded) return;
    let cancelled = false;
    void listAllTasks()
      .then((list) => {
        if (!cancelled && !channelTasksStore.get().globalLoaded) applyGlobalTasks(list);
      })
      .catch(() => {
        /* live socket frames will populate tasks when available */
      });
    return () => {
      cancelled = true;
    };
  }, [active, globalLoaded]);

  useEffect(() => {
    if (!active) return;
    if (!mentionsLoaded) {
      refreshInboxMentions();
    }
  }, [active, mentionsLoaded]);

  useEffect(() => {
    if (!active || syncedBoards !== null) return;
    let cancelled = false;
    void listBoards()
      .then((rows) => {
        if (!cancelled) setSyncedBoards(Array.isArray(rows) ? rows : []);
      })
      .catch(() => {
        /* ignore */
      });
    return () => {
      cancelled = true;
    };
  }, [active, syncedBoards]);

  const boardById = useMemo(() => {
    const map = new Map<string, Board>();
    for (const b of boards) map.set(b.id, b);
    return map;
  }, [boards]);

  const projectById = useMemo(() => {
    const map = new Map<string, string>();
    for (const p of projects ?? []) map.set(p.id, p.name);
    return map;
  }, [projects]);

  const channelById = useMemo(() => {
    const map = new Map<string, ChannelSummary>();
    for (const ch of channels ?? []) map.set(ch.id, ch);
    return map;
  }, [channels]);

  const allItems = useMemo<InboxItem[]>(() => {
    const list: InboxItem[] = [];

    for (const task of allTasks) {
      for (const item of taskInboxItems(task, memberId)) list.push(item);
    }

    for (const chat of chats ?? []) {
      if (chat.archived || chat.deleted || chat.internal || chat.blocked !== true) continue;
      const isoTime = chat.last_activity_at || chat.created_at || "";
      list.push({
        kind: "chat",
        key: `chat:${chat.id}`,
        category: "chats",
        timestamp: Date.parse(isoTime) || 0,
        isoTime,
        chat,
      });
    }

    for (const mention of mentions) {
      const isoTime = mention.created_at || "";
      list.push({
        kind: "mention",
        key: `mention:${mention.id}`,
        category: "mentions",
        timestamp: Date.parse(isoTime) || 0,
        isoTime,
        mention,
      });
    }

    for (const ch of channels ?? []) {
      if (ch.archived || ch.unread_count <= 0) continue;
      const isoTime = ch.last_message_at || ch.updated_at || ch.created_at || "";
      list.push({
        kind: "channel",
        key: `channel:${ch.id}`,
        category: "chats",
        timestamp: Date.parse(isoTime) || 0,
        isoTime,
        channel: ch,
      });
    }

    list.sort((a, b) => b.timestamp - a.timestamp);
    return list;
  }, [allTasks, chats, mentions, channels, memberId]);

  const filteredItems = useMemo(
    () => (filter === "all" ? allItems : allItems.filter((item) => item.category === filter)),
    [allItems, filter],
  );

  const getTaskSubtitle = useCallback(
    (task: ChannelTask): string => {
      const statusLabel = getTaskStatusMeta(task.status).label;
      const taskBoardId = (task as ChannelTask & { board_id?: string | null }).board_id;
      const board = taskBoardId ? boardById.get(taskBoardId) : undefined;
      const taskIdent = formatTaskIdentifier(task);
      if (board) {
        const boardLabel = board.board_key ? `${board.board_key} ${board.name}` : board.name;
        return taskIdent ? `${boardLabel} / ${taskIdent} / ${statusLabel}` : `${boardLabel} / ${statusLabel}`;
      }
      const projectName = task.project_id ? projectById.get(task.project_id) : undefined;
      const channelName = task.channel_id ? channelById.get(task.channel_id)?.name : undefined;
      const context = projectName || (channelName ? `#${channelName}` : "");
      if (context && taskIdent) return `${context} / ${taskIdent} / ${statusLabel}`;
      if (context) return `${statusLabel} · ${context}`;
      return taskIdent ? `${taskIdent} / ${statusLabel}` : statusLabel;
    },
    [boardById, projectById, channelById],
  );

  return {
    allItems,
    filteredItems,
    allTasks,
    boardById,
    chats,
    channels,
    globalLoaded,
    mentionsLoaded,
    getTaskSubtitle,
  };
}

export function AttentionPage({
  selectedItemKey = null,
  onSelectItemKey,
  filter = "all",
  hashTarget = null,
  onOpenInbox,
  onOpenChat,
  onOpenChannel,
}: {
  selectedItemKey?: string | null;
  onSelectItemKey?: (key: string | null, opts?: { replace?: boolean }) => void;
  filter?: InboxFilter;
  hashTarget?: RouteHashTarget | null;
  onOpenInbox?: () => void;
  onOpenChat: (chatId: string, messageSeq?: number | null) => void;
  onOpenChannel: (channelId: string, threadRootId?: string | null) => void;
}) {
  const isMobile = useIsMobile();
  const [localSelectedKey, setLocalSelectedKey] = useState<string | null>(selectedItemKey);
  const selectedKey = onSelectItemKey ? selectedItemKey : localSelectedKey;
  const setSelectedKey = (key: string | null, opts?: { replace?: boolean }) => {
    if (onSelectItemKey) {
      onSelectItemKey(key, opts);
    } else {
      setLocalSelectedKey(key);
    }
  };

  const { filteredItems, allTasks, boardById, chats, channels, globalLoaded, mentionsLoaded } = useInboxItems(
    filter,
    true,
  );

  // Keep an active answer mounted when a concurrent response removes its Inbox
  // row. Only retain a reference to the Task while it remains visible.
  const [draft, setDraft] = useState<{ key: string; taskId: string } | null>(null);
  const selectedItem = useMemo(() => {
    const current = filteredItems.find((item) => item.key === selectedKey);
    if (current) return current;
    // Keep a read mention open at its permalink while the task is still visible.
    const mentionTaskId = /^task-mention:([^:]+):[^:]+$/.exec(selectedKey ?? "")?.[1];
    const taskId = mentionTaskId ?? (draft?.key === selectedKey ? draft?.taskId : null);
    const task = taskId && allTasks.find((task) => task.id === taskId);
    return task && selectedKey ? { kind: "task" as const, key: selectedKey, task } : null;
  }, [filteredItems, selectedKey, draft, allTasks]);
  useEffect(() => {
    if (draft && draft.key !== selectedKey) setDraft(null);
  }, [draft, selectedKey]);

  const handleOpenTaskPreservingBoard = useCallback(
    (targetTaskId: string) => {
      const target = (allTasks.find((t) => t.id === targetTaskId) ?? channelTasksStore.get().byId[targetTaskId]) as
        | (ChannelTask & { board_id?: string | null })
        | undefined;
      if (target?.board_id) {
        navigateInternalPath(
          `/boards/${encodeURIComponent(target.board_id)}/tasks/${encodeURIComponent(targetTaskId)}`,
        );
      } else if (target?.channel_id) {
        navigateInternalPath(
          `/channels/${encodeURIComponent(target.channel_id)}/board/${encodeURIComponent(targetTaskId)}`,
        );
      } else {
        navigateInternalPath(`/tasks/${encodeURIComponent(targetTaskId)}`);
      }
    },
    [allTasks],
  );

  // Wait until both global tasks and mentions have loaded before pruning or
  // auto-selecting so deep-linked URLs (`/attention/task:<id>`, `/attention/mention:<id>`)
  // are never wiped on reload.
  useEffect(() => {
    if (!globalLoaded || !mentionsLoaded) return;
    if (selectedKey?.startsWith("chat:") && chats === null) return;
    if (selectedKey?.startsWith("channel:") && channels === null) return;
    if (selectedItem) return;
    if (filteredItems.length === 0) {
      if (selectedKey !== null) setSelectedKey(null, { replace: true });
      return;
    }
    if (typeof window !== "undefined" && window.innerWidth >= 768) {
      setSelectedKey(filteredItems[0]!.key, { replace: true });
    } else if (selectedKey !== null) {
      setSelectedKey(null, { replace: true });
    }
  }, [globalLoaded, mentionsLoaded, chats, channels, filteredItems, selectedKey, selectedItem]);

  const handleBackToInbox = () => {
    setSelectedKey(null);
    if (isMobile) onOpenInbox?.();
  };

  const isLoading = !globalLoaded || !mentionsLoaded;

  return (
    <section
      aria-label="Inbox detail"
      className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-background text-foreground"
    >
      {selectedItem === null ? (
        <>
          <header
            {...titleBarDragDeep}
            className={`flex shrink-0 items-center gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
          >
            <MobileShellHeaderLeading />
            <span className="text-sm font-semibold text-foreground md:hidden">Inbox</span>
          </header>
          {isLoading ? (
            <div className="flex-1" />
          ) : filteredItems.length > 0 ? (
            <div className="m-auto flex max-w-sm flex-col items-center gap-2.5 px-6 text-center">
              <Icon icon={InboxIcon} className="size-6 text-muted-foreground" aria-hidden="true" />
              <h2 className="text-base font-semibold text-foreground">Select an item</h2>
              <p className="text-sm text-muted-foreground">Pick an item from Inbox to review it here.</p>
              {onOpenInbox && (
                <Button type="button" variant="outline" size="sm" onClick={onOpenInbox} className="mt-1 md:hidden">
                  Open Inbox
                </Button>
              )}
            </div>
          ) : (
            <div className="m-auto flex max-w-sm flex-col items-center gap-2 px-6 text-center">
              <Icon
                icon={CheckmarkCircle02Icon}
                className="size-6 text-emerald-600 dark:text-emerald-400"
                aria-hidden="true"
              />
              <h2 className="text-base font-semibold text-foreground">All caught up</h2>
              <p className="text-sm text-muted-foreground">
                {filter === "all" ? "Nothing needs your attention right now." : `No ${filter} items right now.`}
              </p>
            </div>
          )}
        </>
      ) : selectedItem.kind === "task" ? (
        <ChannelTaskDrawer
          key={selectedItem.key}
          onDecisionDraftChange={(active) => {
            setDraft((prev) =>
              active
                ? { key: selectedItem.key, taskId: selectedItem.task.id }
                : prev?.key === selectedItem.key
                  ? null
                  : prev,
            );
          }}
          taskId={selectedItem.task.id}
          channelId={selectedItem.task.channel_id}
          board={(() => {
            const bId = (selectedItem.task as ChannelTask & { board_id?: string | null }).board_id;
            return bId ? (boardById.get(bId) ?? null) : null;
          })()}
          tasks={allTasks}
          loaded={globalLoaded}
          hashTarget={hashTarget ?? decisionTarget(selectedItem.key)}
          embedded={!isMobile}
          onClose={handleBackToInbox}
          onOpenTask={handleOpenTaskPreservingBoard}
          onOpenChat={onOpenChat}
          onOpenSourceMessage={(msgId) => {
            if (selectedItem.task.channel_id) {
              openChannelWithOptionalHash(
                onOpenChannel,
                selectedItem.task.channel_id,
                msgId,
                msgId ? `#msg-${encodeURIComponent(msgId)}` : null,
              );
            }
          }}
        />
      ) : selectedItem.kind === "mention" ? (
        <>
          <header
            {...titleBarDragDeep}
            className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
          >
            <div className="flex min-w-0 items-center gap-2">
              <MobileShellHeaderLeading />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label="Back to inbox"
                title="Back to inbox"
                onClick={handleBackToInbox}
                className="size-7 text-muted-foreground hover:text-foreground md:hidden"
              >
                <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
              </Button>
              <Icon icon={HashtagIcon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
              <FadeText className="min-w-0 font-semibold text-foreground">{selectedItem.mention.channel_name}</FadeText>
            </div>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => {
                markInboxMentionReadLocal(selectedItem.mention.id);
                openChannelWithOptionalHash(
                  onOpenChannel,
                  selectedItem.mention.channel_id,
                  selectedItem.mention.parent_message_id ?? null,
                  extractMessageHash(
                    selectedItem.mention as ChannelMentionItem & {
                      message_seq?: number | null;
                      seq?: number | null;
                      comment_id?: string | null;
                    },
                  ),
                );
              }}
              className="h-7 shrink-0 text-xs"
            >
              Open in channel
            </Button>
          </header>
          <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
            <div className="mx-auto flex w-full max-w-2xl flex-col gap-5 px-6 py-8">
              <div className="flex items-center gap-2 text-xs text-muted-foreground">
                <Icon icon={AtIcon} className="size-4 shrink-0 text-blue-600 dark:text-blue-400" aria-hidden="true" />
                <span className="font-medium text-foreground">{selectedItem.mention.author_label}</span>
                <span>mentioned you in #{selectedItem.mention.channel_name}</span>
                {selectedItem.mention.created_at && (
                  <span>· {formatFullTimestamp(selectedItem.mention.created_at)}</span>
                )}
              </div>
              <div className="rounded-lg border border-border/60 bg-muted/20 px-4 py-3.5 text-sm leading-relaxed text-foreground">
                <ChannelMessageBody body={selectedItem.mention.excerpt.trim() || "No message preview available."} />
              </div>
              <div>
                <Button
                  type="button"
                  size="sm"
                  onClick={() => {
                    markInboxMentionReadLocal(selectedItem.mention.id);
                    openChannelWithOptionalHash(
                      onOpenChannel,
                      selectedItem.mention.channel_id,
                      selectedItem.mention.parent_message_id ?? null,
                      extractMessageHash(
                        selectedItem.mention as ChannelMentionItem & {
                          message_seq?: number | null;
                          seq?: number | null;
                          comment_id?: string | null;
                        },
                      ),
                    );
                  }}
                >
                  {selectedItem.mention.parent_message_id
                    ? "Open thread in channel"
                    : `Open in #${selectedItem.mention.channel_name}`}
                </Button>
              </div>
            </div>
          </div>
        </>
      ) : selectedItem.kind === "channel" ? (
        <>
          <header
            {...titleBarDragDeep}
            className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
          >
            <div className="flex min-w-0 items-center gap-2">
              <MobileShellHeaderLeading />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label="Back to inbox"
                title="Back to inbox"
                onClick={handleBackToInbox}
                className="size-7 text-muted-foreground hover:text-foreground md:hidden"
              >
                <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
              </Button>
              <Icon
                icon={selectedItem.channel.visibility === "private" ? LockIcon : HashtagIcon}
                className="size-4 shrink-0 text-muted-foreground"
                aria-hidden="true"
              />
              <FadeText className="min-w-0 font-semibold text-foreground">{selectedItem.channel.name}</FadeText>
            </div>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => onOpenChannel(selectedItem.channel.id)}
              className="h-7 shrink-0 text-xs"
            >
              Open #{selectedItem.channel.name}
            </Button>
          </header>
          <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
            <div className="mx-auto flex w-full max-w-2xl flex-col gap-4 px-6 py-8">
              <div className="space-y-1">
                <h2 className="text-lg font-semibold text-foreground">#{selectedItem.channel.name}</h2>
                <p className="text-sm text-muted-foreground">
                  {selectedItem.channel.unread_count} unread{" "}
                  {selectedItem.channel.unread_count === 1 ? "message" : "messages"}
                  {selectedItem.channel.last_message_at
                    ? ` · Last activity ${formatFullTimestamp(selectedItem.channel.last_message_at)}`
                    : ""}
                </p>
                {selectedItem.channel.topic?.trim() && (
                  <p className="pt-2 text-sm text-foreground/85">{selectedItem.channel.topic}</p>
                )}
              </div>
              <div>
                <Button type="button" size="sm" onClick={() => onOpenChannel(selectedItem.channel.id)}>
                  Open #{selectedItem.channel.name}
                </Button>
              </div>
            </div>
          </div>
        </>
      ) : (
        <>
          <header
            {...titleBarDragDeep}
            className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
          >
            <div className="flex min-w-0 items-center gap-2">
              <MobileShellHeaderLeading />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label="Back to inbox"
                title="Back to inbox"
                onClick={handleBackToInbox}
                className="size-7 text-muted-foreground hover:text-foreground md:hidden"
              >
                <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
              </Button>
              <Icon
                icon={Message01Icon}
                className="size-4 shrink-0 text-amber-600 dark:text-amber-400"
                aria-hidden="true"
              />
              <FadeText className="min-w-0 font-semibold text-foreground">
                {selectedItem.chat.title?.trim() || "Untitled thread"}
              </FadeText>
            </div>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() =>
                onOpenChat(
                  selectedItem.chat.id,
                  extractMessageSeq(
                    selectedItem.chat as ChatSummary & {
                      message_seq?: number | null;
                      seq?: number | null;
                    },
                  ),
                )
              }
              className="h-7 shrink-0 text-xs"
            >
              Open thread
            </Button>
          </header>
          <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
            <div className="mx-auto flex w-full max-w-2xl flex-col gap-4 px-6 py-8">
              <div className="space-y-1">
                <h2 className="text-lg font-semibold text-foreground">
                  {selectedItem.chat.title?.trim() || "Untitled thread"}
                </h2>
                <p className="text-sm text-amber-600 dark:text-amber-400">Waiting for approval or answer</p>
                {selectedItem.chat.last_activity_at && (
                  <p className="text-xs text-muted-foreground">
                    Last activity {formatFullTimestamp(selectedItem.chat.last_activity_at)}
                  </p>
                )}
              </div>
              <div>
                <Button
                  type="button"
                  size="sm"
                  onClick={() =>
                    onOpenChat(
                      selectedItem.chat.id,
                      extractMessageSeq(
                        selectedItem.chat as ChatSummary & {
                          message_seq?: number | null;
                          seq?: number | null;
                        },
                      ),
                    )
                  }
                >
                  Open thread
                </Button>
              </div>
            </div>
          </div>
        </>
      )}
    </section>
  );
}
