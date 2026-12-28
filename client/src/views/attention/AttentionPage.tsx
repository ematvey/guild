// Attention inbox (`/attention`): surfaces blocked threads awaiting human
// approval/answers, unread channels, and actively running threads.

import { useEffect, useMemo, useState } from "react";
import { AtIcon, CheckmarkCircle02Icon, HashtagIcon, LockIcon, Message01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { listChannelMentions, type ChannelMentionItem } from "../../lib/api/channels";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { chatsStore, chatStatusStore } from "../thread/chat-stores";
import { useChannelList } from "../channels/channels-store";

function formatShortActivity(iso: string | null | undefined): string {
  if (!iso) return "";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  const now = new Date();
  const sameDay =
    date.getFullYear() === now.getFullYear() &&
    date.getMonth() === now.getMonth() &&
    date.getDate() === now.getDate();
  if (sameDay) {
    return date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  }
  return date.toLocaleDateString([], { month: "short", day: "numeric" });
}

export function AttentionPage({
  onOpenChat,
  onOpenChannel,
}: {
  onOpenChat: (chatId: string) => void;
  onOpenChannel: (channelId: string, threadRootId?: string | null) => void;
}) {
  const chats = chatsStore.use();
  const status = chatStatusStore.use();
  const channels = useChannelList();
  const [mentions, setMentions] = useState<ChannelMentionItem[]>([]);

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

  const blockedThreads = useMemo(
    () =>
      (chats ?? []).filter((c) => !c.archived && !c.deleted && c.blocked === true),
    [chats],
  );

  const unreadChannels = useMemo(
    () =>
      (channels ?? []).filter((c) => !c.archived && c.unread_count > 0),
    [channels],
  );

  const runningThreads = useMemo(
    () =>
      (chats ?? []).filter(
        (c) => !c.archived && !c.deleted && (status[c.id]?.generating ?? c.generating) === true,
      ),
    [chats, status],
  );

  const needsDecisionCount = blockedThreads.length + mentions.length + unreadChannels.length;

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background text-foreground">
      {/* 44px shared toolbar row */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between border-b border-border/60 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <span className="font-semibold text-foreground">Attention</span>
      </header>

      <div data-scrollable className="min-h-0 flex-1 overflow-y-auto overscroll-none px-4">
        <div className="mx-auto flex w-full max-w-3xl flex-col gap-8 py-6">
          {/* Needs decision */}
          <section aria-labelledby="attention-needs-decision" className="space-y-3">
            <div className="flex items-baseline justify-between gap-2">
              <h2 id="attention-needs-decision" className="text-sm font-semibold text-foreground">
                Needs decision
              </h2>
              {needsDecisionCount > 0 && (
                <span className="tabular-nums text-xs text-muted-foreground">
                  {needsDecisionCount} {needsDecisionCount === 1 ? "item" : "items"}
                </span>
              )}
            </div>

            {needsDecisionCount === 0 ? (
              <div className="flex items-center gap-3 rounded-lg border border-border/60 px-4 py-5 text-sm text-muted-foreground">
                <Icon icon={CheckmarkCircle02Icon} className="size-4 shrink-0 text-emerald-600 dark:text-emerald-400" aria-hidden="true" />
                <span>All caught up. No threads or channels need your input right now.</span>
              </div>
            ) : (
              <div className="divide-y divide-border/60 rounded-lg border border-border/60">
                {blockedThreads.map((chat) => (
                  <div
                    key={chat.id}
                    className="flex items-center gap-3 px-4 py-3 transition-colors hover:bg-muted/30"
                  >
                    <span
                      aria-hidden="true"
                      className="size-1.5 shrink-0 rounded-full bg-amber-500"
                    />
                    <Icon
                      icon={Message01Icon}
                      className="size-4 shrink-0 text-muted-foreground"
                      aria-hidden="true"
                    />
                    <div className="min-w-0 flex-1">
                      <FadeText as="div" className="text-sm font-medium text-foreground">
                        {chat.title?.trim() || "Untitled thread"}
                      </FadeText>
                      <div className="mt-0.5 flex items-center gap-1.5 text-xs">
                        <span className="font-medium text-amber-600 dark:text-amber-400">
                          Waiting for approval or answer
                        </span>
                        {chat.last_activity_at && (
                          <span className="text-muted-foreground">
                            · {formatShortActivity(chat.last_activity_at)}
                          </span>
                        )}
                      </div>
                    </div>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      onClick={() => onOpenChat(chat.id)}
                      className="shrink-0"
                    >
                      Open
                    </Button>
                  </div>
                ))}

                {mentions.map((mention) => (
                  <div
                    key={mention.id}
                    className="flex items-center gap-3 px-4 py-3 transition-colors hover:bg-muted/30"
                  >
                    <span
                      aria-hidden="true"
                      className="size-1.5 shrink-0 rounded-full bg-blue-500"
                    />
                    <Icon
                      icon={AtIcon}
                      className="size-4 shrink-0 text-blue-600 dark:text-blue-400"
                      aria-hidden="true"
                    />
                    <div className="min-w-0 flex-1">
                      <FadeText as="div" className="text-sm font-medium text-foreground">
                        #{mention.channel_name} · @mention from {mention.author_label}
                      </FadeText>
                      <div className="mt-0.5 flex items-center gap-1.5 text-xs text-muted-foreground">
                        {mention.excerpt.trim() !== "" && (
                          <FadeText className="min-w-0 flex-1 text-muted-foreground">
                            {mention.excerpt}
                          </FadeText>
                        )}
                        {mention.created_at && (
                          <span className="shrink-0">
                            {mention.excerpt.trim() !== "" ? "· " : ""}
                            {formatShortActivity(mention.created_at)}
                          </span>
                        )}
                      </div>
                    </div>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      onClick={() => onOpenChannel(mention.channel_id, mention.parent_message_id ?? null)}
                      className="shrink-0"
                    >
                      Open
                    </Button>
                  </div>
                ))}

                {unreadChannels.map((ch) => (
                  <div
                    key={ch.id}
                    className="flex items-center gap-3 px-4 py-3 transition-colors hover:bg-muted/30"
                  >
                    <span
                      aria-hidden="true"
                      className="size-1.5 shrink-0 rounded-full bg-foreground/70"
                    />
                    <Icon
                      icon={ch.visibility === "private" ? LockIcon : HashtagIcon}
                      className="size-4 shrink-0 text-muted-foreground"
                      aria-hidden="true"
                    />
                    <div className="min-w-0 flex-1">
                      <FadeText as="div" className="text-sm font-medium text-foreground">
                        {ch.name}
                      </FadeText>
                      <div className="mt-0.5 flex items-center gap-1.5 text-xs text-muted-foreground">
                        <span className="tabular-nums">
                          {ch.unread_count} unread
                        </span>
                        {ch.last_message_at && (
                          <span>· {formatShortActivity(ch.last_message_at)}</span>
                        )}
                      </div>
                    </div>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      onClick={() => onOpenChannel(ch.id)}
                      className="shrink-0"
                    >
                      Open
                    </Button>
                  </div>
                ))}
              </div>
            )}
          </section>

          {/* Running quietly */}
          <section aria-labelledby="attention-running-quietly" className="space-y-3">
            <div className="flex items-baseline justify-between gap-2">
              <h2 id="attention-running-quietly" className="text-sm font-semibold text-foreground">
                Running quietly
              </h2>
              {runningThreads.length > 0 && (
                <span className="tabular-nums text-xs text-muted-foreground">
                  {runningThreads.length} active
                </span>
              )}
            </div>

            {runningThreads.length === 0 ? (
              <p className="text-sm text-muted-foreground">
                No background runs are currently active.
              </p>
            ) : (
              <div className="divide-y divide-border/60 rounded-lg border border-border/60">
                {runningThreads.map((chat) => (
                  <div
                    key={chat.id}
                    className="flex items-center gap-3 px-4 py-3 transition-colors hover:bg-muted/30"
                  >
                    <span
                      aria-hidden="true"
                      className="size-1.5 shrink-0 rounded-full bg-emerald-500"
                    />
                    <div className="min-w-0 flex-1">
                      <FadeText as="div" className="text-sm font-medium text-foreground">
                        {chat.title?.trim() || "Untitled thread"}
                      </FadeText>
                      <div className="mt-0.5 text-xs text-muted-foreground">
                        Running
                        {chat.last_activity_at ? ` · ${formatShortActivity(chat.last_activity_at)}` : ""}
                      </div>
                    </div>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      onClick={() => onOpenChat(chat.id)}
                      className="shrink-0"
                    >
                      Open
                    </Button>
                  </div>
                ))}
              </div>
            )}
          </section>
        </div>
      </div>
    </div>
  );
}
