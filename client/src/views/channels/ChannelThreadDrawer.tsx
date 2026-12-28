// Channel reply thread drawer (`/channels/<id>/t/<msg_id>`): 44px header,
// pinned root message, live reply stream, and minimal neutral reply composer.

import { useCallback, useEffect, useRef, useState, type KeyboardEvent } from "react";
import Markdown from "react-markdown";
import { ArrowLeft02Icon, ArrowUp02Icon, Cancel01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import { listChannelMessages, postChannelMessage, type ChannelMessage } from "../../lib/api/channels";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, chatUrlTransform, mdComponents } from "../markdown";
import { isImeEnter } from "../thread/route";
import {
  addOptimisticThreadReply,
  applyChannelThreadReplies,
  removeOptimisticThreadReply,
  settleOptimisticThreadReply,
  useChannelThreadReplies,
} from "./channels-store";
import type { ChannelViewViewer } from "./ChannelView";

function formatMessageTime(iso: string): string {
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
  return (
    date.toLocaleDateString([], { month: "short", day: "numeric" }) +
    " " +
    date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })
  );
}

export function ChannelThreadDrawer({
  channelId,
  rootMessageId,
  rootMessage,
  viewer,
  onClose,
}: {
  channelId: string;
  rootMessageId: string;
  rootMessage: ChannelMessage | null;
  viewer: ChannelViewViewer;
  onClose: () => void;
}) {
  const { replies, hasMore, loaded } = useChannelThreadReplies(rootMessageId);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const [draft, setDraft] = useState("");
  const [sending, setSending] = useState(false);

  const scrollerRef = useRef<HTMLDivElement>(null);
  const composerRef = useRef<HTMLTextAreaElement>(null);
  const pinnedToBottomRef = useRef(true);

  useEffect(() => {
    pinnedToBottomRef.current = true;
    setDraft("");
  }, [rootMessageId]);

  // Seed initial replies over HTTP once if not yet loaded in the store.
  useEffect(() => {
    if (!channelId || !rootMessageId || loaded) return;
    let cancelled = false;
    void listChannelMessages(channelId, { parentMessageId: rootMessageId })
      .then((page) => {
        if (cancelled) return;
        applyChannelThreadReplies(rootMessageId, page.messages, page.has_more);
      })
      .catch(() => {
        // Live socket frames will still populate replies as they arrive.
      });
    return () => {
      cancelled = true;
    };
  }, [channelId, rootMessageId, loaded]);

  // Auto-scroll when pinned near the bottom.
  useEffect(() => {
    const el = scrollerRef.current;
    if (!el || !pinnedToBottomRef.current) return;
    el.scrollTop = el.scrollHeight;
  }, [rootMessageId, replies.length]);

  const handleScroll = useCallback(() => {
    const el = scrollerRef.current;
    if (!el) return;
    const distanceFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    pinnedToBottomRef.current = distanceFromBottom < 80;
  }, []);

  const handleLoadOlder = useCallback(async () => {
    if (loadingOlder || !hasMore) return;
    const oldest = replies.find((m) => m.seq > 0);
    if (!oldest) return;
    const scroller = scrollerRef.current;
    const prevHeight = scroller?.scrollHeight ?? 0;
    const prevTop = scroller?.scrollTop ?? 0;
    setLoadingOlder(true);
    try {
      const page = await listChannelMessages(channelId, {
        parentMessageId: rootMessageId,
        beforeSeq: oldest.seq,
      });
      applyChannelThreadReplies(rootMessageId, page.messages, page.has_more);
      requestAnimationFrame(() => {
        if (!scroller) return;
        scroller.scrollTop = prevTop + (scroller.scrollHeight - prevHeight);
      });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not load older replies.");
    } finally {
      setLoadingOlder(false);
    }
  }, [channelId, rootMessageId, loadingOlder, hasMore, replies]);

  const autoResizeComposer = useCallback(() => {
    const el = composerRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 140)}px`;
  }, []);

  const handleSend = useCallback(async () => {
    if (sending) return;
    const body = draft.trim();
    if (body === "") return;
    const clientMsgId =
      typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
        ? crypto.randomUUID()
        : `tmp-reply-${Date.now()}-${Math.random().toString(36).slice(2)}`;
    const optimistic: ChannelMessage = {
      id: clientMsgId,
      channel_id: channelId,
      seq: 0,
      parent_message_id: rootMessageId,
      author_user_id: viewer.id ?? null,
      author_label: viewer.displayName?.trim() || viewer.email,
      author_avatar_url: viewer.avatarUrl ?? null,
      body,
      created_at: new Date().toISOString(),
    };
    setDraft("");
    requestAnimationFrame(() => {
      if (composerRef.current) composerRef.current.style.height = "auto";
    });
    pinnedToBottomRef.current = true;
    addOptimisticThreadReply(rootMessageId, optimistic);
    setSending(true);
    try {
      const confirmed = await postChannelMessage(channelId, body, clientMsgId, rootMessageId);
      settleOptimisticThreadReply(channelId, rootMessageId, clientMsgId, confirmed);
    } catch (err) {
      removeOptimisticThreadReply(rootMessageId, clientMsgId);
      setDraft(body);
      toast.error(err instanceof Error ? err.message : "Could not send reply.");
    } finally {
      setSending(false);
    }
  }, [channelId, rootMessageId, sending, draft, viewer]);

  const handleKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (event.key === "Enter" && !event.shiftKey && !isImeEnter(event)) {
      event.preventDefault();
      void handleSend();
    }
  };

  const replyCount = Math.max(rootMessage?.reply_count ?? 0, replies.length);

  return (
    <aside
      aria-label="Thread replies"
      className="flex min-h-0 w-full shrink-0 flex-col border-border/60 bg-background md:w-[360px] md:border-l lg:w-[400px]"
    >
      {/* 44px thread drawer header */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/60 px-3 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-1.5">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label="Back to channel"
            title="Back to channel"
            onClick={onClose}
            className="size-7 text-muted-foreground hover:text-foreground md:hidden"
          >
            <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />
          </Button>
          <span className="text-sm font-semibold text-foreground">Thread</span>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          aria-label="Close thread"
          title="Close thread"
          onClick={onClose}
          className="size-7 text-muted-foreground hover:text-foreground"
        >
          <Icon icon={Cancel01Icon} className="size-4" aria-hidden="true" />
        </Button>
      </header>

      {/* Scrollable root message + replies */}
      <div
        ref={scrollerRef}
        data-scrollable
        onScroll={handleScroll}
        className="min-h-0 flex-1 overflow-y-auto overscroll-none px-4 py-4"
      >
        {/* Pinned root message */}
        {rootMessage ? (
          <div className="border-b border-border/60 pb-4">
            <div className="flex gap-2.5">
              <div className="pt-0.5">
                <Avatar
                  src={rootMessage.author_avatar_url}
                  name={rootMessage.author_label}
                  className="size-7 rounded-md text-xs"
                />
              </div>
              <div className="min-w-0 flex-1">
                <div className="flex items-baseline gap-2">
                  <span className="text-sm font-semibold text-foreground">{rootMessage.author_label}</span>
                  <time dateTime={rootMessage.created_at} className="text-xs text-muted-foreground">
                    {formatMessageTime(rootMessage.created_at)}
                  </time>
                </div>
                <div className={`${MD_CLASS} ${MD_TABLE_CLASS} mt-0.5 leading-[1.7] text-foreground`}>
                  <Markdown
                    remarkPlugins={CHAT_MD_PLUGINS}
                    components={mdComponents}
                    urlTransform={chatUrlTransform}
                  >
                    {rootMessage.body}
                  </Markdown>
                </div>
              </div>
            </div>
          </div>
        ) : (
          <div className="border-b border-border/60 pb-3 text-sm text-muted-foreground">
            Loading original message…
          </div>
        )}

        {/* Reply count separator */}
        <div className="flex items-center gap-3 py-3">
          <span className="text-xs font-medium text-muted-foreground">
            {replyCount === 0 ? "No replies yet" : replyCount === 1 ? "1 reply" : `${replyCount} replies`}
          </span>
          <div className="h-px flex-1 bg-border/60" aria-hidden="true" />
        </div>

        {hasMore && (
          <div className="mb-3 flex justify-center">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={loadingOlder}
              onClick={() => void handleLoadOlder()}
              className="text-muted-foreground hover:text-foreground"
            >
              {loadingOlder ? (
                <>
                  <Spinner className="size-3.5" />
                  Loading older…
                </>
              ) : (
                "Load older replies"
              )}
            </Button>
          </div>
        )}

        {!loaded && replies.length === 0 ? (
          <div className="flex items-center justify-center py-8 text-muted-foreground">
            <Spinner className="size-4" />
          </div>
        ) : (
          <div className="space-y-3">
            {replies.map((reply) => {
              const pending = reply.seq <= 0;
              return (
                <article
                  key={reply.id}
                  className={`flex gap-2.5 rounded-md px-1 py-0.5 ${pending ? "opacity-70" : ""}`}
                >
                  <div className="pt-0.5">
                    <Avatar
                      src={reply.author_avatar_url}
                      name={reply.author_label}
                      className="size-7 rounded-md text-xs"
                    />
                  </div>
                  <div className="min-w-0 flex-1">
                    <div className="flex items-baseline gap-2">
                      <span className="text-sm font-semibold text-foreground">{reply.author_label}</span>
                      <time dateTime={reply.created_at} className="text-xs text-muted-foreground">
                        {formatMessageTime(reply.created_at)}
                      </time>
                    </div>
                    <div className={`${MD_CLASS} ${MD_TABLE_CLASS} mt-0.5 leading-[1.7] text-foreground`}>
                      <Markdown
                        remarkPlugins={CHAT_MD_PLUGINS}
                        components={mdComponents}
                        urlTransform={chatUrlTransform}
                      >
                        {reply.body}
                      </Markdown>
                    </div>
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </div>

      {/* Minimal neutral thread composer */}
      <div className="shrink-0 px-3 pb-3 pt-2">
        <div className="flex items-end gap-2 rounded-xl border border-border bg-background px-3 py-2">
          <textarea
            ref={composerRef}
            rows={1}
            value={draft}
            onChange={(e) => {
              setDraft(e.target.value);
              autoResizeComposer();
            }}
            onKeyDown={handleKeyDown}
            placeholder="Reply in thread…"
            aria-label="Reply in thread"
            className="max-h-36 min-h-6 flex-1 resize-none border-0 bg-transparent py-0.5 text-base text-foreground placeholder:text-muted-foreground outline-none"
          />
          <Button
            type="button"
            size="icon"
            variant={draft.trim() ? "default" : "ghost"}
            disabled={!draft.trim() || sending}
            aria-label="Send reply"
            title="Send reply"
            onClick={() => void handleSend()}
            className="size-8 shrink-0 rounded-lg"
          >
            <Icon icon={ArrowUp02Icon} className="size-4" aria-hidden="true" />
          </Button>
        </div>
      </div>
    </aside>
  );
}
