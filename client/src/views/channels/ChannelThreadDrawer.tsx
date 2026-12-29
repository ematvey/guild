// Channel reply thread drawer (`/channels/<id>/t/<msg_id>`): 44px header,
// pinned root message, live reply stream, and minimal neutral reply composer.

import { useCallback, useEffect, useLayoutEffect, useRef, useState, type CSSProperties, type KeyboardEvent, type MouseEvent as ReactMouseEvent } from "react";
import {
  ArrowLeft02Icon,
  ArrowUp02Icon,
  AtIcon,
  Attachment01Icon,
  Cancel01Icon,
  HashtagIcon,
  Robot01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import { listChannelMessages, postChannelMessage, type ChannelMessage } from "../../lib/api/channels";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { isImeEnter } from "../thread/route";
import {
  addOptimisticThreadReply,
  applyChannelThreadReplies,
  removeOptimisticThreadReply,
  settleOptimisticThreadReply,
  useChannelThreadReplies,
} from "./channels-store";
import type { ChannelViewViewer } from "./ChannelView";
import {
  ChannelAttachments,
  ChannelComposerAttachments,
  useChannelComposerAttachments,
} from "./ChannelAttachments";
import {
  ChannelAuthorTrigger,
  ChannelComposerBackdrop,
  ChannelMentionPopover,
  ChannelMessageBody,
  navigateInternalPath,
  useChannelMentions,
} from "./ChannelMentions";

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
  const [cursorPos, setCursorPos] = useState(0);
  const [sending, setSending] = useState(false);

  const scrollerRef = useRef<HTMLDivElement>(null);
  const composerRef = useRef<HTMLTextAreaElement>(null);
  const backdropRef = useRef<HTMLDivElement>(null);
  const pinnedToBottomRef = useRef(true);
  const stableKeysRef = useRef<Map<string, string>>(new Map());
  const attachments = useChannelComposerAttachments(channelId, `${channelId}:${rootMessageId}`);
  const mentions = useChannelMentions({
    channelId,
    draft,
    cursorPos,
    setDraft,
    setCursorPos,
    textareaRef: composerRef,
    maxHeight: 140,
  });
  const [drawerWidth, setDrawerWidth] = useState<number>(() => {
    try {
      const saved = Number(localStorage.getItem("guild.channel.threadDrawerWidth"));
      if (Number.isFinite(saved) && saved >= 280 && saved <= 720) return saved;
    } catch {}
    return 380;
  });

  const startResize = useCallback((event: ReactMouseEvent<HTMLDivElement>) => {
    event.preventDefault();
    const startX = event.clientX;
    const startW = drawerWidth;
    const onMove = (e: MouseEvent) => {
      const next = Math.max(280, Math.min(720, startW + (startX - e.clientX)));
      setDrawerWidth(next);
    };
    const onUp = (e: MouseEvent) => {
      window.removeEventListener("mousemove", onMove);
      window.removeEventListener("mouseup", onUp);
      const finalW = Math.max(280, Math.min(720, startW + (startX - e.clientX)));
      try {
        localStorage.setItem("guild.channel.threadDrawerWidth", String(Math.round(finalW)));
      } catch {}
    };
    window.addEventListener("mousemove", onMove);
    window.addEventListener("mouseup", onUp);
  }, [drawerWidth]);

  useEffect(() => {
    pinnedToBottomRef.current = true;
    setDraft("");
    setCursorPos(0);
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

  // Auto-scroll synchronously before paint when pinned near the bottom to prevent 1-frame jitter.
  useLayoutEffect(() => {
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
    if (sending || attachments.hasUploading) return;
    const rawBody = draft.trim();
    const body = mentions.resolveOutgoingBody(rawBody);
    const uploaded = attachments.uploadedAttachments;
    if (body === "" && uploaded.length === 0) return;
    const taken = attachments.takeForSend();
    const attachmentIds = uploaded.map((a) => a.id);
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
      ...(uploaded.length > 0 ? { attachments: uploaded } : {}),
      created_at: new Date().toISOString(),
    };
    setDraft("");
    setCursorPos(0);
    mentions.resetDismissed();
    if (composerRef.current) {
      composerRef.current.style.height = "auto";
    }
    pinnedToBottomRef.current = true;
    addOptimisticThreadReply(rootMessageId, optimistic);
    setSending(true);
    try {
      const confirmed = await postChannelMessage(
        channelId,
        body,
        clientMsgId,
        rootMessageId,
        attachmentIds.length > 0 ? attachmentIds : undefined,
      );
      stableKeysRef.current.set(confirmed.id, clientMsgId);
      settleOptimisticThreadReply(channelId, rootMessageId, clientMsgId, confirmed);
      attachments.releaseTaken(taken);
    } catch (err) {
      removeOptimisticThreadReply(rootMessageId, clientMsgId);
      setDraft(body);
      attachments.restoreFailedSend(taken);
      toast.error(err instanceof Error ? err.message : "Could not send reply.");
    } finally {
      setSending(false);
    }
  }, [channelId, rootMessageId, sending, draft, viewer, attachments, mentions]);

  const handleKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (mentions.handleKeyDown(event)) return;
    if (event.key === "Enter" && !event.shiftKey && !isImeEnter(event)) {
      event.preventDefault();
      void handleSend();
    }
  };

  const replyCount = Math.max(rootMessage?.reply_count ?? 0, replies.length);

  return (
    <aside
      aria-label="Thread replies"
      style={{ "--thread-drawer-w": `${drawerWidth}px` } as CSSProperties}
      className="relative flex min-h-0 w-full shrink-0 flex-col border-border/60 bg-background md:w-[var(--thread-drawer-w)] md:border-l"
    >
      {/* Left-edge drag resize handle on desktop */}
      <div
        role="separator"
        aria-orientation="vertical"
        aria-label="Resize thread drawer"
        onMouseDown={startResize}
        className="absolute inset-y-0 -left-1 z-20 hidden w-2 cursor-col-resize transition-colors hover:bg-ring/40 active:bg-ring/60 md:block"
      />
      {/* 44px thread drawer header */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-3 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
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
          <div className="pb-1">
            <div className="flex gap-2.5">
              <div className="pt-0.5">
                {rootMessage.author_profile_id ? (
                  <span
                    aria-hidden="true"
                    className="flex size-7 shrink-0 items-center justify-center rounded-md bg-blue-500/10 text-blue-600 dark:bg-blue-400/15 dark:text-blue-400"
                  >
                    <Icon icon={Robot01Icon} className="size-4" aria-hidden="true" />
                  </span>
                ) : (
                  <Avatar
                    src={rootMessage.author_avatar_url}
                    name={rootMessage.author_label}
                    className="size-7 rounded-md text-xs"
                  />
                )}
              </div>
              <div className="min-w-0 flex-1">
                <div className="flex items-baseline gap-2">
                  <ChannelAuthorTrigger
                    authorLabel={rootMessage.author_label}
                    authorUserId={rootMessage.author_user_id}
                    authorProfileId={rootMessage.author_profile_id}
                    authorAvatarUrl={rootMessage.author_avatar_url}
                    members={mentions.people}
                    onMention={mentions.insertMentionHandle}
                  />
                  {rootMessage.author_profile_id ? (
                    <span className="text-xs text-muted-foreground">
                      Agent ·{" "}
                      <time dateTime={rootMessage.created_at}>{formatMessageTime(rootMessage.created_at)}</time>
                    </span>
                  ) : (
                    <time dateTime={rootMessage.created_at} className="text-xs text-muted-foreground">
                      {formatMessageTime(rootMessage.created_at)}
                    </time>
                  )}
                </div>
                <ChannelMessageBody
                  body={rootMessage.body}
                  className="mt-0.5"
                  members={mentions.people}
                  onNavigatePath={navigateInternalPath}
                  onMention={mentions.insertMentionHandle}
                />
                <ChannelAttachments attachments={rootMessage.attachments} />
              </div>
            </div>
          </div>
        ) : (
          <div className="pb-1 text-sm text-muted-foreground">
            Loading original message…
          </div>
        )}

        {/* Reply count separator */}
        <div className="flex items-center gap-3 py-3">
          <span className="text-xs text-muted-foreground">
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
            {replies.map((reply) => (
              <article
                key={stableKeysRef.current.get(reply.id) ?? reply.id}
                className="flex gap-2.5 rounded-md px-1 py-0.5"
              >
                  <div className="pt-0.5">
                    {reply.author_profile_id ? (
                      <span
                        aria-hidden="true"
                        className="flex size-7 shrink-0 items-center justify-center rounded-md bg-blue-500/10 text-blue-600 dark:bg-blue-400/15 dark:text-blue-400"
                      >
                        <Icon icon={Robot01Icon} className="size-4" aria-hidden="true" />
                      </span>
                    ) : (
                      <Avatar
                        src={reply.author_avatar_url}
                        name={reply.author_label}
                        className="size-7 rounded-md text-xs"
                      />
                    )}
                  </div>
                  <div className="min-w-0 flex-1">
                    <div className="flex items-baseline gap-2">
                      <ChannelAuthorTrigger
                        authorLabel={reply.author_label}
                        authorUserId={reply.author_user_id}
                        authorProfileId={reply.author_profile_id}
                        authorAvatarUrl={reply.author_avatar_url}
                        members={mentions.people}
                        onMention={mentions.insertMentionHandle}
                      />
                      {reply.author_profile_id ? (
                        <span className="text-xs text-muted-foreground">
                          Agent ·{" "}
                          <time dateTime={reply.created_at}>{formatMessageTime(reply.created_at)}</time>
                        </span>
                      ) : (
                        <time dateTime={reply.created_at} className="text-xs text-muted-foreground">
                          {formatMessageTime(reply.created_at)}
                        </time>
                      )}
                    </div>
                    <ChannelMessageBody
                      body={reply.body}
                      className="mt-0.5"
                      members={mentions.people}
                      onNavigatePath={navigateInternalPath}
                      onMention={mentions.insertMentionHandle}
                    />
                    <ChannelAttachments attachments={reply.attachments} />
                  </div>
              </article>
            ))}
          </div>
        )}
      </div>

      {/* Slack-style hairline thread composer */}
      <div className="shrink-0 px-3 pb-3 pt-1">
        <div className="relative">
          <ChannelMentionPopover
            open={mentions.isOpen}
            options={mentions.options}
            activeIndex={mentions.activeIndex}
            onHoverIndex={mentions.setActiveIndex}
            onSelect={mentions.selectOption}
          />
          <div
            {...attachments.dragHandlers}
            className={`rounded-xl border border-border/70 bg-card/50 transition-colors ${
              attachments.isDragging ? "border-dashed border-foreground/40 bg-accent/40" : ""
            }`}
          >
            <input
              ref={attachments.fileInputRef}
              type="file"
              multiple
              onChange={attachments.handleFileInputChange}
              className="hidden"
              aria-hidden="true"
              tabIndex={-1}
            />
            <ChannelComposerAttachments
              items={attachments.staged}
              onRemove={attachments.removeAttachment}
            />
            <div className="relative">
              <ChannelComposerBackdrop
                draft={draft}
                members={mentions.people}
                backdropRef={backdropRef}
                className="px-3 pb-1 pt-2 font-sans text-base leading-6"
              />
              <textarea
                ref={composerRef}
                rows={1}
                value={draft}
                onChange={(e) => {
                  setDraft(e.target.value);
                  setCursorPos(e.target.selectionStart ?? e.target.value.length);
                  mentions.resetDismissed();
                  autoResizeComposer();
                  if (backdropRef.current) backdropRef.current.scrollTop = e.currentTarget.scrollTop;
                }}
                onScroll={(e) => {
                  if (backdropRef.current) backdropRef.current.scrollTop = e.currentTarget.scrollTop;
                }}
                onSelect={(e) => {
                  setCursorPos(e.currentTarget.selectionStart ?? draft.length);
                }}
                onPaste={attachments.handlePaste}
                onKeyDown={handleKeyDown}
                placeholder="Reply in thread…"
                aria-label="Reply in thread"
                className="relative z-10 min-h-9 max-h-36 w-full resize-none border-0 bg-transparent px-3 pb-1 pt-2 font-sans text-base leading-6 text-foreground placeholder:text-muted-foreground shadow-none outline-none"
              />
            </div>
            <div className="flex items-center justify-between px-1.5 pb-1.5 pt-1">
              <div className="flex items-center gap-0.5">
                <Button
                  type="button"
                  size="icon"
                  variant="ghost"
                  aria-label="Attach files"
                  title="Attach files"
                  onClick={() => attachments.openFilePicker()}
                  className="size-7 shrink-0 rounded-md text-muted-foreground hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-9"
                >
                  <Icon icon={Attachment01Icon} className="size-4" aria-hidden="true" />
                </Button>
                <Button
                  type="button"
                  size="icon"
                  variant="ghost"
                  aria-label="Mention person, agent, project, or space"
                  title="Mention (@)"
                  onClick={() => mentions.triggerMention()}
                  className="size-7 shrink-0 rounded-md text-muted-foreground hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-9"
                >
                  <Icon icon={AtIcon} className="size-4" aria-hidden="true" />
                </Button>
                <Button
                  type="button"
                  size="icon"
                  variant="ghost"
                  aria-label="Reference channel"
                  title="Reference channel (#)"
                  onClick={() => mentions.triggerChannelReference()}
                  className="size-7 shrink-0 rounded-md text-muted-foreground hover:bg-foreground/10 hover:text-foreground pointer-coarse:size-9"
                >
                  <Icon icon={HashtagIcon} className="size-4" aria-hidden="true" />
                </Button>
              </div>
              <Button
                type="button"
                size="icon"
                disabled={
                  (draft.trim() === "" && attachments.uploadedAttachments.length === 0) ||
                  attachments.hasUploading ||
                  sending
                }
                aria-label="Send reply"
                title="Send reply"
                onClick={() => void handleSend()}
                className="size-7 shrink-0 rounded-lg bg-foreground text-background hover:bg-foreground/90 disabled:opacity-35 pointer-coarse:size-9"
              >
                <Icon icon={ArrowUp02Icon} className="size-4" aria-hidden="true" />
              </Button>
            </div>
          </div>
        </div>
      </div>
    </aside>
  );
}
