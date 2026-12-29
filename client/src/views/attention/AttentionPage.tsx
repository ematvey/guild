// Linear-style split Inbox (`/attention`): unifies tasks needing review or
// blocked, blocked chat threads awaiting approval/answers, channel `@mentions`,
// and unread channels into a master-detail triage surface.

import { useEffect, useMemo, useState } from "react";
import {
  ArrowLeft02Icon,
  AtIcon,
  CheckmarkCircle02Icon,
  HashtagIcon,
  LockIcon,
  Message01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import {
  listChannelMentions,
  type ChannelMentionItem,
  type ChannelSummary,
} from "../../lib/api/channels";
import { listAllTasks, type ChannelTask } from "../../lib/api/channel-tasks";
import type { ChatSummary } from "../../lib/api/chats";
import {
  CAPTION_BUTTONS_INSET,
  CAPTION_BUTTONS_INSET_MOBILE,
  TOP_ROW,
  titleBarDragDeep,
} from "../../lib/titlebar";
import { chatsStore, projectsStore } from "../thread/chat-stores";
import { useChannelList } from "../channels/channels-store";
import { applyGlobalTasks, useAllTasks } from "../channels/channel-tasks-store";
import { TaskStatusIcon, getTaskStatusMeta } from "../channels/ChannelBoardView";
import { ChannelTaskDrawer } from "../channels/ChannelTaskDrawer";

type InboxFilter = "all" | "tasks" | "mentions" | "chats";

type InboxItem =
  | {
      kind: "task";
      key: string;
      category: "tasks";
      timestamp: number;
      isoTime: string;
      task: ChannelTask;
    }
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

const FILTER_TABS: readonly { id: InboxFilter; label: string }[] = [
  { id: "all", label: "All" },
  { id: "tasks", label: "Tasks" },
  { id: "mentions", label: "Mentions" },
  { id: "chats", label: "Chats" },
];

function formatRelativeTime(iso: string | null | undefined): string {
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

export function AttentionPage({
  onOpenChat,
  onOpenChannel,
}: {
  onOpenChat: (chatId: string) => void;
  onOpenChannel: (channelId: string, threadRootId?: string | null) => void;
}) {
  const chats = chatsStore.use();
  const projects = projectsStore.use();
  const channels = useChannelList();
  const { tasks: allTasks, loaded: globalLoaded } = useAllTasks();
  const [mentions, setMentions] = useState<ChannelMentionItem[]>([]);
  const [filter, setFilter] = useState<InboxFilter>("all");
  const [selectedKey, setSelectedKey] = useState<string | null>(null);

  useEffect(() => {
    if (globalLoaded) return;
    let cancelled = false;
    void listAllTasks()
      .then((list) => {
        if (!cancelled) applyGlobalTasks(list);
      })
      .catch(() => {
        /* live socket frames will populate tasks when available */
      });
    return () => {
      cancelled = true;
    };
  }, [globalLoaded]);

  useEffect(() => {
    let cancelled = false;
    void listChannelMentions()
      .then((items) => {
        if (!cancelled) setMentions(items);
      })
      .catch(() => {
        if (!cancelled) setMentions([]);
      });
    return () => {
      cancelled = true;
    };
  }, []);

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
      if (task.status !== "needs_review" && task.status !== "blocked") continue;
      const isoTime = task.updated_at || task.created_at || "";
      list.push({
        kind: "task",
        key: `task:${task.id}`,
        category: "tasks",
        timestamp: Date.parse(isoTime) || 0,
        isoTime,
        task,
      });
    }

    for (const chat of chats ?? []) {
      if (chat.archived || chat.deleted || chat.blocked !== true) continue;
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
  }, [allTasks, chats, mentions, channels]);

  const filteredItems = useMemo(
    () => (filter === "all" ? allItems : allItems.filter((item) => item.category === filter)),
    [allItems, filter],
  );

  const selectedItem = useMemo(
    () => (selectedKey ? (filteredItems.find((item) => item.key === selectedKey) ?? null) : null),
    [filteredItems, selectedKey],
  );

  // Auto-select the first item on desktop when items exist and nothing is selected.
  useEffect(() => {
    if (filteredItems.length === 0) {
      if (selectedKey !== null) setSelectedKey(null);
      return;
    }
    const stillValid = selectedKey !== null && filteredItems.some((item) => item.key === selectedKey);
    if (stillValid) return;
    if (typeof window !== "undefined" && window.innerWidth >= 768) {
      setSelectedKey(filteredItems[0]!.key);
    } else if (selectedKey !== null) {
      setSelectedKey(null);
    }
  }, [filteredItems, selectedKey]);

  const getTaskSubtitle = (task: ChannelTask): string => {
    const statusLabel = getTaskStatusMeta(task.status).label;
    const projectName = task.project_id ? projectById.get(task.project_id) : undefined;
    const channelName = task.channel_id ? channelById.get(task.channel_id)?.name : undefined;
    const context = projectName || (channelName ? `#${channelName}` : "");
    return context ? `${statusLabel} · ${context}` : statusLabel;
  };

  return (
    <div className="flex min-h-0 flex-1 overflow-hidden bg-background text-foreground">
      {/* Left Inbox List Pane */}
      <aside
        aria-label="Inbox items"
        className={`w-full shrink-0 flex-col border-r border-border/60 bg-sidebar/30 md:w-80 lg:w-96 ${
          selectedItem ? "hidden md:flex" : "flex"
        }`}
      >
        {/* 44px TOP_ROW header */}
        <header
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET_MOBILE}`}
        >
          <div className="flex min-w-0 items-baseline gap-2">
            <span className="font-semibold text-foreground">Inbox</span>
            {allItems.length > 0 && (
              <span className="text-xs tabular-nums text-muted-foreground">{allItems.length}</span>
            )}
          </div>
        </header>

        {/* Compact 36px filter strip */}
        <nav
          aria-label="Inbox filter"
          className="flex h-9 shrink-0 items-center gap-1 border-b border-border/50 px-3"
        >
          {FILTER_TABS.map((tab) => {
            const active = filter === tab.id;
            return (
              <button
                key={tab.id}
                type="button"
                aria-current={active ? "page" : undefined}
                onClick={() => setFilter(tab.id)}
                className={`relative px-2 py-1 text-xs transition-colors ${
                  active
                    ? "font-medium text-foreground after:absolute after:inset-x-2 after:-bottom-[5px] after:h-[2px] after:bg-foreground"
                    : "text-muted-foreground hover:text-foreground"
                }`}
              >
                {tab.label}
              </button>
            );
          })}
        </nav>

        {/* Scrollable item list */}
        <div
          data-scrollable
          className="min-h-0 flex-1 overflow-y-auto overscroll-none divide-y divide-border/40"
        >
          {filteredItems.length === 0 ? (
            <div className="flex flex-col items-center justify-center gap-1.5 px-6 py-16 text-center">
              <Icon
                icon={CheckmarkCircle02Icon}
                className="size-5 text-emerald-600 dark:text-emerald-400"
                aria-hidden="true"
              />
              <p className="text-sm font-medium text-foreground">All caught up</p>
              <p className="text-xs text-muted-foreground">
                {filter === "all"
                  ? "Nothing needs your attention right now."
                  : `No ${filter} items right now.`}
              </p>
            </div>
          ) : (
            filteredItems.map((item) => {
              const selected = selectedItem?.key === item.key;
              const relTime = formatRelativeTime(item.isoTime);

              let iconNode: React.ReactNode;
              let titleText: string;
              let subtitleText: string;
              let subtitleClass = "text-muted-foreground";

              if (item.kind === "task") {
                iconNode = <TaskStatusIcon status={item.task.status} className="size-4 shrink-0" />;
                titleText = item.task.title;
                subtitleText = getTaskSubtitle(item.task);
              } else if (item.kind === "mention") {
                iconNode = (
                  <Icon
                    icon={AtIcon}
                    className="size-4 shrink-0 text-blue-600 dark:text-blue-400"
                    aria-hidden="true"
                  />
                );
                titleText = item.mention.excerpt.trim() || `Mention in #${item.mention.channel_name}`;
                subtitleText = `#${item.mention.channel_name} · ${item.mention.author_label}`;
              } else if (item.kind === "chat") {
                iconNode = (
                  <Icon
                    icon={Message01Icon}
                    className="size-4 shrink-0 text-amber-600 dark:text-amber-400"
                    aria-hidden="true"
                  />
                );
                titleText = item.chat.title?.trim() || "Untitled thread";
                subtitleText = "Waiting for approval";
                subtitleClass = "text-amber-600 dark:text-amber-400";
              } else {
                iconNode = (
                  <Icon
                    icon={item.channel.visibility === "private" ? LockIcon : HashtagIcon}
                    className="size-4 shrink-0 text-muted-foreground"
                    aria-hidden="true"
                  />
                );
                titleText = item.channel.name;
                subtitleText = `${item.channel.unread_count} unread ${
                  item.channel.unread_count === 1 ? "message" : "messages"
                }`;
              }

              return (
                <button
                  key={item.key}
                  type="button"
                  aria-current={selected ? "true" : undefined}
                  onClick={() => setSelectedKey(item.key)}
                  className={`flex w-full items-start gap-2.5 px-3.5 py-3 text-left transition-colors ${
                    selected ? "bg-accent/50" : "hover:bg-accent/30"
                  }`}
                >
                  <span className="mt-0.5 flex shrink-0 items-center justify-center">
                    {iconNode}
                  </span>
                  <div className="min-w-0 flex-1">
                    <div className="flex items-baseline justify-between gap-2">
                      <FadeText className="min-w-0 flex-1 text-sm font-medium text-foreground">
                        {titleText}
                      </FadeText>
                      {relTime && (
                        <span className="shrink-0 text-xs tabular-nums text-muted-foreground">
                          {relTime}
                        </span>
                      )}
                    </div>
                    <FadeText className={`mt-0.5 block text-xs ${subtitleClass}`}>
                      {subtitleText}
                    </FadeText>
                  </div>
                </button>
              );
            })
          )}
        </div>
      </aside>

      {/* Right Detail Pane */}
      <section
        aria-label="Inbox detail"
        className={`min-h-0 min-w-0 flex-1 flex-col bg-background ${
          selectedItem ? "flex" : "hidden md:flex"
        }`}
      >
        {selectedItem === null ? (
          <>
            <header
              {...titleBarDragDeep}
              className={`flex shrink-0 items-center border-b border-border/50 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
            />
            <div className="m-auto flex max-w-sm flex-col items-center gap-2 px-6 text-center">
              <Icon
                icon={CheckmarkCircle02Icon}
                className="size-6 text-emerald-600 dark:text-emerald-400"
                aria-hidden="true"
              />
              <h2 className="text-base font-semibold text-foreground">All caught up</h2>
              <p className="text-sm text-muted-foreground">
                Nothing needs your attention right now.
              </p>
            </div>
          </>
        ) : selectedItem.kind === "task" ? (
          <ChannelTaskDrawer
            taskId={selectedItem.task.id}
            channelId={selectedItem.task.channel_id}
            tasks={allTasks}
            embedded
            fullScreen
            onClose={() => setSelectedKey(null)}
            onOpenChat={onOpenChat}
            onOpenSourceMessage={(msgId) => {
              if (selectedItem.task.channel_id) {
                onOpenChannel(selectedItem.task.channel_id, msgId);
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
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label="Back to inbox"
                  title="Back to inbox"
                  onClick={() => setSelectedKey(null)}
                  className="size-7 text-muted-foreground hover:text-foreground md:hidden"
                >
                  <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
                </Button>
                <Icon
                  icon={HashtagIcon}
                  className="size-4 shrink-0 text-muted-foreground"
                  aria-hidden="true"
                />
                <FadeText className="min-w-0 font-semibold text-foreground">
                  {selectedItem.mention.channel_name}
                </FadeText>
              </div>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                onClick={() =>
                  onOpenChannel(
                    selectedItem.mention.channel_id,
                    selectedItem.mention.parent_message_id ?? null,
                  )
                }
                className="h-7 shrink-0 text-xs"
              >
                Open in channel
              </Button>
            </header>
            <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none">
              <div className="mx-auto flex w-full max-w-2xl flex-col gap-5 px-6 py-8">
                <div className="flex items-center gap-2 text-xs text-muted-foreground">
                  <Icon
                    icon={AtIcon}
                    className="size-4 shrink-0 text-blue-600 dark:text-blue-400"
                    aria-hidden="true"
                  />
                  <span className="font-medium text-foreground">
                    {selectedItem.mention.author_label}
                  </span>
                  <span>mentioned you in #{selectedItem.mention.channel_name}</span>
                  {selectedItem.mention.created_at && (
                    <span>· {formatFullTimestamp(selectedItem.mention.created_at)}</span>
                  )}
                </div>
                <div className="rounded-lg border border-border/60 bg-muted/20 px-4 py-3.5 text-sm leading-relaxed text-foreground whitespace-pre-wrap">
                  {selectedItem.mention.excerpt.trim() || "No message preview available."}
                </div>
                <div>
                  <Button
                    type="button"
                    size="sm"
                    onClick={() =>
                      onOpenChannel(
                        selectedItem.mention.channel_id,
                        selectedItem.mention.parent_message_id ?? null,
                      )
                    }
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
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label="Back to inbox"
                  title="Back to inbox"
                  onClick={() => setSelectedKey(null)}
                  className="size-7 text-muted-foreground hover:text-foreground md:hidden"
                >
                  <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
                </Button>
                <Icon
                  icon={selectedItem.channel.visibility === "private" ? LockIcon : HashtagIcon}
                  className="size-4 shrink-0 text-muted-foreground"
                  aria-hidden="true"
                />
                <FadeText className="min-w-0 font-semibold text-foreground">
                  {selectedItem.channel.name}
                </FadeText>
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
                  <h2 className="text-lg font-semibold text-foreground">
                    #{selectedItem.channel.name}
                  </h2>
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
                  <Button
                    type="button"
                    size="sm"
                    onClick={() => onOpenChannel(selectedItem.channel.id)}
                  >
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
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label="Back to inbox"
                  title="Back to inbox"
                  onClick={() => setSelectedKey(null)}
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
                onClick={() => onOpenChat(selectedItem.chat.id)}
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
                  <p className="text-sm text-amber-600 dark:text-amber-400">
                    Waiting for approval or answer
                  </p>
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
                    onClick={() => onOpenChat(selectedItem.chat.id)}
                  >
                    Open thread
                  </Button>
                </div>
              </div>
            </div>
          </>
        )}
      </section>
    </div>
  );
}
