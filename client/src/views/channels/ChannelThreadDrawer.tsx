// Channel reply thread drawer (`/channels/<id>/t/<msg_id>`): 44px header,
// pinned root message, live reply stream, and shared EntityComposer.

import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
} from "react";
import {
  AlertCircleIcon,
  Cancel01Icon,
  Robot01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { Spinner } from "@guild/ui/components/spinner";
import { toast } from "sonner";
import {
  listChannelMessages,
  postChannelMessage,
  type ChannelMember,
  type ChannelMessage,
} from "../../lib/api/channels";
import { ResizeHandle, useResizableWidth } from "../../components/ResizeHandle";
import { CAPTION_BUTTONS_INSET, OVERLAY_TITLE_BAR, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import {
  addOptimisticThreadReply,
  applyChannelThreadReplies,
  removeOptimisticThreadReply,
  settleOptimisticThreadReply,
  useChannelThreadReplies,
} from "./channels-store";
import type { ChannelViewViewer } from "./ChannelView";
import { ChannelAttachments } from "./ChannelAttachments";
import {
  ChannelAuthorTrigger,
  ChannelMessageBody,
  navigateInternalPath,
} from "./ChannelMentions";
import {
  EntityComposer,
  type EntityComposerHandle,
  type EntityComposerSendPayload,
} from "./EntityComposer";

export interface DeepLinkHashTarget {
  kind: "msg" | "comment" | "event";
  value: string;
}

function isSystemAuthor(msg: ChannelMessage): boolean {
  return msg.author_user_id === null && (msg.author_profile_id ?? null) === null;
}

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

function parseWindowMsgHash(): string | null {
  if (typeof window === "undefined") return null;
  const m = /^#msg-(.+)$/.exec(window.location.hash);
  if (!m?.[1]) return null;
  try {
    return decodeURIComponent(m[1]);
  } catch {
    return m[1];
  }
}

export function ChannelThreadDrawer({
  channelId,
  rootMessageId,
  rootMessage: rootMessageProp,
  viewer,
  hashTarget = null,
  onClose,
  onOpenTask,
}: {
  channelId: string;
  rootMessageId: string;
  rootMessage: ChannelMessage | null;
  viewer: ChannelViewViewer;
  hashTarget?: DeepLinkHashTarget | null;
  onClose: () => void;
  onOpenTask?: (taskId: string) => void;
}) {
  const { replies, hasMore, loaded } = useChannelThreadReplies(rootMessageId);
  const [fetchedRoot, setFetchedRoot] = useState<ChannelMessage | null>(null);
  const rootMessage = rootMessageProp ?? (fetchedRoot?.id === rootMessageId ? fetchedRoot : null);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const [members, setMembers] = useState<ChannelMember[]>([]);
  const [highlightedMsgId, setHighlightedMsgId] = useState<string | null>(null);

  const scrollerRef = useRef<HTMLDivElement>(null);
  const composerHandleRef = useRef<EntityComposerHandle>(null);
  const pinnedToBottomRef = useRef(true);
  const stableKeysRef = useRef<Map<string, string>>(new Map());
  const lastFetchedCountRef = useRef<string | null>(null);
  const highlightTimerRef = useRef<number | null>(null);
  const lastScrolledHashRef = useRef<string | null>(null);

  const {
    width: drawerWidth,
    isResizing,
    startResize,
    resetWidth,
  } = useResizableWidth({
    storageKey: "guild.channel.threadDrawerWidth",
    defaultWidth: 380,
    min: 280,
    max: 720,
    edge: "left",
  });

  const getActiveMsgTarget = useCallback((): string | null => {
    if (hashTarget?.kind === "msg" && hashTarget.value) {
      return hashTarget.value;
    }
    return parseWindowMsgHash();
  }, [hashTarget]);

  useEffect(() => {
    const hasTarget = Boolean(getActiveMsgTarget());
    pinnedToBottomRef.current = !hasTarget;
    lastScrolledHashRef.current = null;
    setHighlightedMsgId(null);
  }, [rootMessageId, getActiveMsgTarget]);

  useEffect(
    () => () => {
      if (highlightTimerRef.current !== null) {
        window.clearTimeout(highlightTimerRef.current);
      }
    },
    [],
  );

  useEffect(() => {
    const onWindowKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key !== "Escape" || event.defaultPrevented) return;
      onClose();
    };
    window.addEventListener("keydown", onWindowKeyDown);
    return () => window.removeEventListener("keydown", onWindowKeyDown);
  }, [onClose]);

  const expectedReplyCount = rootMessage?.reply_count ?? 0;

  // Seed initial replies over HTTP once, and re-fetch if the root message's
  // reply_count exceeds the replies cached in the store (e.g. when the drawer
  // was opened earlier with 0 replies and a later `channel_state` sync reported
  // new replies without including them). Guarded by `lastFetchedCountRef` so a
  // genuinely smaller server response does not loop.
  useEffect(() => {
    if (!channelId || !rootMessageId) return;
    const missingRoot = !rootMessage;
    const needsFetch = !loaded || missingRoot || expectedReplyCount > replies.length;
    if (!needsFetch) return;

    const fetchKey = `${channelId}:${rootMessageId}:${expectedReplyCount}:${missingRoot ? "noroot" : "root"}`;
    if (loaded && lastFetchedCountRef.current === fetchKey) return;

    let cancelled = false;
    let completed = false;
    lastFetchedCountRef.current = fetchKey;
    void listChannelMessages(channelId, { parentMessageId: rootMessageId })
      .then((page) => {
        if (cancelled) return;
        completed = true;
        if (page.root_message) {
          setFetchedRoot(page.root_message);
        }
        applyChannelThreadReplies(rootMessageId, page.messages, page.has_more);
      })
      .catch(() => {
        // Live socket frames will still populate replies as they arrive.
      });
    return () => {
      cancelled = true;
      if (!completed && lastFetchedCountRef.current === fetchKey) {
        lastFetchedCountRef.current = null;
      }
    };
  }, [channelId, rootMessageId, loaded, rootMessage, expectedReplyCount, replies.length]);

  const scrollAndHighlightMessage = useCallback(
    (target: string): boolean => {
      const container = scrollerRef.current;
      if (!container) return false;
      let el: HTMLElement | null =
        container.querySelector<HTMLElement>(`[id="msg-${CSS.escape(target)}"]`);
      let matchedId = target;
      if (!el && /^\d+$/.test(target)) {
        el = container.querySelector<HTMLElement>(`[data-msg-seq="${target}"]`);
        if (el?.id.startsWith("msg-")) {
          matchedId = el.id.slice("msg-".length);
        } else {
          const seqNum = Number(target);
          if (rootMessage?.seq === seqNum) {
            matchedId = rootMessage.id;
          } else {
            const match = replies.find((r) => r.seq === seqNum);
            if (match) matchedId = match.id;
          }
        }
      }
      if (!el) return false;
      pinnedToBottomRef.current = false;
      el.scrollIntoView({ behavior: "smooth", block: "center" });
      setHighlightedMsgId(matchedId);
      if (highlightTimerRef.current !== null) {
        window.clearTimeout(highlightTimerRef.current);
      }
      highlightTimerRef.current = window.setTimeout(() => {
        highlightTimerRef.current = null;
        setHighlightedMsgId((cur) => (cur === matchedId ? null : cur));
      }, 2000);
      return true;
    },
    [rootMessage, replies],
  );

  // Scroll to & highlight `#msg-<id>` / `#msg-<seq>` targets on load, prop change,
  // `hashchange`, or `popstate`. Pause bottom-pinning while a target is active.
  useEffect(() => {
    if (typeof window === "undefined") return;
    const applyTarget = (force: boolean) => {
      const target = getActiveMsgTarget();
      if (!target) {
        lastScrolledHashRef.current = null;
        return;
      }
      pinnedToBottomRef.current = false;
      const cacheKey = `${rootMessageId}:${target}`;
      if (!force && lastScrolledHashRef.current === cacheKey) return;
      if (scrollAndHighlightMessage(target)) {
        lastScrolledHashRef.current = cacheKey;
      }
    };
    applyTarget(false);
    const onNav = () => applyTarget(true);
    window.addEventListener("hashchange", onNav);
    window.addEventListener("popstate", onNav);
    return () => {
      window.removeEventListener("hashchange", onNav);
      window.removeEventListener("popstate", onNav);
    };
  }, [rootMessageId, loaded, rootMessage, replies, getActiveMsgTarget, scrollAndHighlightMessage]);

  // Auto-scroll synchronously before paint when pinned near the bottom to prevent 1-frame jitter.
  useLayoutEffect(() => {
    const el = scrollerRef.current;
    if (!el || !pinnedToBottomRef.current || getActiveMsgTarget()) return;
    el.scrollTop = el.scrollHeight;
  }, [rootMessageId, replies.length, getActiveMsgTarget]);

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

  const handleSend = useCallback(
    async ({ body, attachments: uploaded }: EntityComposerSendPayload) => {
      const targetChannelId = channelId;
      const targetRootId = rootMessageId;
      const attachmentIds = uploaded.map((a) => a.id);
      const clientMsgId =
        typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
          ? crypto.randomUUID()
          : `tmp-reply-${Date.now()}-${Math.random().toString(36).slice(2)}`;
      const optimistic: ChannelMessage = {
        id: clientMsgId,
        channel_id: targetChannelId,
        seq: 0,
        parent_message_id: targetRootId,
        author_user_id: viewer.id ?? null,
        author_label: viewer.displayName?.trim() || viewer.email,
        author_avatar_url: viewer.avatarUrl ?? null,
        body,
        ...(uploaded.length > 0 ? { attachments: uploaded } : {}),
        created_at: new Date().toISOString(),
      };
      pinnedToBottomRef.current = true;
      addOptimisticThreadReply(targetRootId, optimistic);
      try {
        const confirmed = await postChannelMessage(
          targetChannelId,
          body,
          clientMsgId,
          targetRootId,
          attachmentIds.length > 0 ? attachmentIds : undefined,
        );
        stableKeysRef.current.set(confirmed.id, clientMsgId);
        settleOptimisticThreadReply(targetChannelId, targetRootId, clientMsgId, confirmed);
      } catch (err) {
        removeOptimisticThreadReply(targetRootId, clientMsgId);
        toast.error(err instanceof Error ? err.message : "Could not send reply.");
        throw err;
      }
    },
    [channelId, rootMessageId, viewer],
  );

  const handleMentionHandle = useCallback((handle: string) => {
    composerHandleRef.current?.insertMentionHandle(handle);
  }, []);

  const replyCount = Math.max(rootMessage?.reply_count ?? 0, replies.length);

  return (
    <aside
      aria-label="Thread replies"
      style={{ "--thread-drawer-w": `${drawerWidth}px` } as CSSProperties}
      className="relative flex min-h-0 w-full shrink-0 flex-col border-border/60 bg-background md:w-[var(--thread-drawer-w)] md:max-w-[min(720px,calc(100%-16rem))] md:border-l"
    >
      {/* Left-edge drag resize handle on desktop */}
      <ResizeHandle
        onMouseDown={startResize}
        onDoubleClick={resetWidth}
        isResizing={isResizing}
        ariaLabel="Resize thread drawer"
      />
      {/* 44px thread drawer header */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-3 ${TOP_ROW} ${CAPTION_BUTTONS_INSET} ${OVERLAY_TITLE_BAR ? "max-md:pl-[84px]!" : ""}`}
      >
        <div className="flex min-w-0 items-center gap-1.5">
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
          <article
            id={`msg-${rootMessage.id}`}
            data-msg-seq={rootMessage.seq}
            className={`rounded-md px-1 py-1 transition-colors ${
              highlightedMsgId === rootMessage.id
                ? "bg-blue-500/10 ring-1 ring-inset ring-blue-500/30"
                : ""
            }`}
          >
            <div className="flex gap-2.5">
              <div className="pt-0.5">
                {rootMessage.author_profile_id ? (
                  <span
                    aria-hidden="true"
                    className="flex size-7 shrink-0 items-center justify-center rounded-md bg-blue-500/10 text-blue-600 dark:bg-blue-400/15 dark:text-blue-400"
                  >
                    <Icon icon={Robot01Icon} className="size-4" aria-hidden="true" />
                  </span>
                ) : isSystemAuthor(rootMessage) ? (
                  <span
                    aria-hidden="true"
                    className="flex size-7 shrink-0 items-center justify-center rounded-md border border-amber-500/20 bg-amber-500/10 text-amber-600 dark:bg-amber-400/15 dark:text-amber-400"
                  >
                    <Icon icon={AlertCircleIcon} className="size-4" aria-hidden="true" />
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
                  {isSystemAuthor(rootMessage) ? (
                    <span className="inline-flex items-baseline gap-1.5 text-sm font-medium text-muted-foreground">
                      <span>{rootMessage.author_label}</span>
                      <span className="text-xs font-normal text-muted-foreground/75">· System</span>
                    </span>
                  ) : (
                    <ChannelAuthorTrigger
                      authorLabel={rootMessage.author_label}
                      authorUserId={rootMessage.author_user_id}
                      authorProfileId={rootMessage.author_profile_id}
                      authorAvatarUrl={rootMessage.author_avatar_url}
                      members={members}
                      onMention={handleMentionHandle}
                    />
                  )}
                  {rootMessage.author_profile_id ? (
                    <span className="text-xs text-muted-foreground">
                      Agent ·{" "}
                      <time dateTime={rootMessage.created_at}>
                        {formatMessageTime(rootMessage.created_at)}
                      </time>
                    </span>
                  ) : (
                    <time
                      dateTime={rootMessage.created_at}
                      className="text-xs text-muted-foreground"
                    >
                      {formatMessageTime(rootMessage.created_at)}
                    </time>
                  )}
                </div>
                <ChannelMessageBody
                  body={rootMessage.body}
                  className="mt-0.5"
                  members={members}
                  onNavigatePath={navigateInternalPath}
                  onMention={handleMentionHandle}
                  onOpenTask={onOpenTask}
                />
                <ChannelAttachments attachments={rootMessage.attachments} />
              </div>
            </div>
          </article>
        ) : (
          <div className="pb-1 text-sm text-muted-foreground">
            Loading original message…
          </div>
        )}

        {/* Reply count separator */}
        <div className="flex items-center gap-3 py-3">
          <span className="text-xs text-muted-foreground">
            {replyCount === 0
              ? "No replies yet"
              : replyCount === 1
                ? "1 reply"
                : `${replyCount} replies`}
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
              const systemAuthor = isSystemAuthor(reply);
              const isHighlighted = highlightedMsgId === reply.id;
              return (
                <article
                  key={stableKeysRef.current.get(reply.id) ?? reply.id}
                  id={`msg-${reply.id}`}
                  data-msg-seq={reply.seq}
                  className={`flex gap-2.5 rounded-md px-1 py-0.5 transition-colors ${
                    isHighlighted ? "bg-blue-500/10 ring-1 ring-inset ring-blue-500/30" : ""
                  }`}
                >
                  <div className="pt-0.5">
                    {reply.author_profile_id ? (
                      <span
                        aria-hidden="true"
                        className="flex size-7 shrink-0 items-center justify-center rounded-md bg-blue-500/10 text-blue-600 dark:bg-blue-400/15 dark:text-blue-400"
                      >
                        <Icon icon={Robot01Icon} className="size-4" aria-hidden="true" />
                      </span>
                    ) : systemAuthor ? (
                      <span
                        aria-hidden="true"
                        className="flex size-7 shrink-0 items-center justify-center rounded-md border border-amber-500/20 bg-amber-500/10 text-amber-600 dark:bg-amber-400/15 dark:text-amber-400"
                      >
                        <Icon icon={AlertCircleIcon} className="size-4" aria-hidden="true" />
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
                      {systemAuthor ? (
                        <span className="inline-flex items-baseline gap-1.5 text-sm font-medium text-muted-foreground">
                          <span>{reply.author_label}</span>
                          <span className="text-xs font-normal text-muted-foreground/75">
                            · System
                          </span>
                        </span>
                      ) : (
                        <ChannelAuthorTrigger
                          authorLabel={reply.author_label}
                          authorUserId={reply.author_user_id}
                          authorProfileId={reply.author_profile_id}
                          authorAvatarUrl={reply.author_avatar_url}
                          members={members}
                          onMention={handleMentionHandle}
                        />
                      )}
                      {reply.author_profile_id ? (
                        <span className="text-xs text-muted-foreground">
                          Agent ·{" "}
                          <time dateTime={reply.created_at}>
                            {formatMessageTime(reply.created_at)}
                          </time>
                        </span>
                      ) : (
                        <time
                          dateTime={reply.created_at}
                          className="text-xs text-muted-foreground"
                        >
                          {formatMessageTime(reply.created_at)}
                        </time>
                      )}
                    </div>
                    <ChannelMessageBody
                      body={reply.body}
                      className="mt-0.5"
                      members={members}
                      onNavigatePath={navigateInternalPath}
                      onMention={handleMentionHandle}
                      onOpenTask={onOpenTask}
                    />
                    <ChannelAttachments attachments={reply.attachments} />
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </div>

      {/* Shared hairline thread composer */}
      <EntityComposer
        scopeKey={`${channelId}:${rootMessageId}`}
        channelId={channelId}
        enableAttachments
        variant="drawer"
        placeholder="Reply in thread…"
        ariaLabel="Reply in thread"
        sendAriaLabel="Send reply"
        maxHeight={140}
        onSend={handleSend}
        onMembersChange={setMembers}
        composerRef={composerHandleRef}
      />
    </aside>
  );
}
