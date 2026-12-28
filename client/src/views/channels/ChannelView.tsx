// Channel surface (`/channels` and `/channels/<id>`): 44px shared toolbar row
// with single down-chevron channel menu, grouped Markdown message stream, and
// minimal neutral composer.

import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import Markdown from "react-markdown";
import {
  Add01Icon,
  ArrowDown01Icon,
  ArrowUp02Icon,
  Delete02Icon,
  HashtagIcon,
  LockIcon,
  PencilEdit01Icon,
  UserMultiple02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import { Spinner } from "@guild/ui/components/spinner";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@guild/ui/components/alert-dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { toast } from "sonner";
import {
  deleteChannel,
  getChannel,
  listChannelMessages,
  markChannelRead,
  postChannelMessage,
  updateChannel,
  type ChannelMessage,
  type ChannelSummary,
} from "../../lib/api/channels";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { CHAT_MD_PLUGINS, MD_CLASS, MD_TABLE_CLASS, chatUrlTransform, mdComponents } from "../markdown";
import { AccessPanel } from "../access/AccessPanel";
import { isImeEnter } from "../thread/route";
import {
  addOptimisticChannelMessage,
  applyChannelState,
  markChannelReadLocal,
  prependChannelMessages,
  removeChannelSummary,
  removeOptimisticChannelMessage,
  settleOptimisticChannelMessage,
  upsertChannelSummary,
  useChannelList,
  useChannelMessages,
} from "./channels-store";

const GROUP_WINDOW_MS = 5 * 60 * 1000;

function visibilityLabel(visibility: ChannelSummary["visibility"]): string {
  if (visibility === "org") return "Org-wide";
  if (visibility === "shared") return "Shared";
  return "Private";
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
  return date.toLocaleDateString([], { month: "short", day: "numeric" }) +
    " " +
    date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}

function formatShortTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  return date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}

function isSameAuthorBurst(prev: ChannelMessage, curr: ChannelMessage): boolean {
  const prevAuthor = prev.author_user_id ?? `label:${prev.author_label}`;
  const currAuthor = curr.author_user_id ?? `label:${curr.author_label}`;
  if (prevAuthor !== currAuthor) return false;
  const prevMs = Date.parse(prev.created_at);
  const currMs = Date.parse(curr.created_at);
  if (Number.isNaN(prevMs) || Number.isNaN(currMs)) return false;
  return currMs - prevMs >= 0 && currMs - prevMs <= GROUP_WINDOW_MS;
}

export interface ChannelViewViewer {
  id?: string | null;
  email: string;
  displayName?: string | null;
  avatarUrl?: string | null;
  role: string;
}

export function ChannelView({
  channelId,
  viewer,
  onNavigateChannelsHome,
  onOpenCreateChannel,
}: {
  channelId: string | null;
  viewer: ChannelViewViewer;
  onNavigateChannelsHome: () => void;
  onOpenCreateChannel: () => void;
}) {
  const channels = useChannelList();
  const { messages, hasMore, loaded } = useChannelMessages(channelId);
  const channel = useMemo(
    () => (channelId ? (channels?.find((c) => c.id === channelId) ?? null) : null),
    [channels, channelId],
  );

  const [loadingOlder, setLoadingOlder] = useState(false);
  const [draft, setDraft] = useState("");
  const [sending, setSending] = useState(false);
  const [accessOpen, setAccessOpen] = useState(false);
  const [editOpen, setEditOpen] = useState(false);
  const [editName, setEditName] = useState("");
  const [editTopic, setEditTopic] = useState("");
  const [editBusy, setEditBusy] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [deleteBusy, setDeleteBusy] = useState(false);

  const scrollerRef = useRef<HTMLDivElement>(null);
  const composerRef = useRef<HTMLTextAreaElement>(null);
  const pinnedToBottomRef = useRef(true);
  const lastMarkedSeqRef = useRef<Record<string, number>>({});

  // Seed initial channel state over HTTP once if the socket sync has not
  // populated this channel yet. Live updates arrive over WebSocket frames.
  useEffect(() => {
    if (!channelId || loaded) return;
    let cancelled = false;
    void Promise.all([getChannel(channelId), listChannelMessages(channelId)])
      .then(([summary, page]) => {
        if (cancelled) return;
        applyChannelState({
          channel: summary,
          messages: page.messages,
          has_more: page.has_more,
        });
      })
      .catch(() => {
        // Socket sync will still hydrate or surface an error if unreachable.
      });
    return () => {
      cancelled = true;
    };
  }, [channelId, loaded]);

  // Reset composer and scroll pin when switching channels.
  useEffect(() => {
    pinnedToBottomRef.current = true;
    setAccessOpen(false);
    setEditOpen(false);
    setDeleteOpen(false);
  }, [channelId]);

  // Keep scrolled to the newest message while pinned near the bottom.
  useEffect(() => {
    const el = scrollerRef.current;
    if (!el || !pinnedToBottomRef.current) return;
    el.scrollTop = el.scrollHeight;
  }, [channelId, messages.length]);

  // Advance read cursor when viewing the newest confirmed message.
  useEffect(() => {
    if (!channelId) return;
    const newestConfirmed = [...messages].reverse().find((m) => m.seq > 0);
    const targetSeq = Math.max(newestConfirmed?.seq ?? 0, channel?.last_seq ?? 0);
    if (targetSeq <= 0) return;
    if ((lastMarkedSeqRef.current[channelId] ?? 0) >= targetSeq) return;
    if (typeof document !== "undefined" && document.visibilityState !== "visible") return;
    lastMarkedSeqRef.current[channelId] = targetSeq;
    markChannelReadLocal(channelId, targetSeq);
    void markChannelRead(channelId, targetSeq).catch(() => {
      // Allow retry on next update if the POST failed.
      if (lastMarkedSeqRef.current[channelId] === targetSeq) {
        delete lastMarkedSeqRef.current[channelId];
      }
    });
  }, [channelId, messages, channel?.last_seq]);

  const handleScroll = useCallback(() => {
    const el = scrollerRef.current;
    if (!el) return;
    const distanceFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    pinnedToBottomRef.current = distanceFromBottom < 80;
  }, []);

  const handleLoadOlder = useCallback(async () => {
    if (!channelId || loadingOlder || !hasMore) return;
    const oldest = messages.find((m) => m.seq > 0);
    if (!oldest) return;
    const scroller = scrollerRef.current;
    const prevHeight = scroller?.scrollHeight ?? 0;
    const prevTop = scroller?.scrollTop ?? 0;
    setLoadingOlder(true);
    try {
      const page = await listChannelMessages(channelId, { beforeSeq: oldest.seq });
      prependChannelMessages(channelId, page.messages, page.has_more);
      requestAnimationFrame(() => {
        if (!scroller) return;
        scroller.scrollTop = prevTop + (scroller.scrollHeight - prevHeight);
      });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not load older messages.");
    } finally {
      setLoadingOlder(false);
    }
  }, [channelId, loadingOlder, hasMore, messages]);

  const autoResizeComposer = useCallback(() => {
    const el = composerRef.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 180)}px`;
  }, []);

  const handleSend = useCallback(async () => {
    if (!channelId || sending) return;
    const body = draft.trim();
    if (body === "") return;
    const clientMsgId =
      typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
        ? crypto.randomUUID()
        : `tmp-${Date.now()}-${Math.random().toString(36).slice(2)}`;
    const optimistic: ChannelMessage = {
      id: clientMsgId,
      channel_id: channelId,
      seq: 0,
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
    addOptimisticChannelMessage(channelId, optimistic);
    setSending(true);
    try {
      const confirmed = await postChannelMessage(channelId, body, clientMsgId);
      settleOptimisticChannelMessage(channelId, clientMsgId, confirmed);
    } catch (err) {
      removeOptimisticChannelMessage(channelId, clientMsgId);
      setDraft(body);
      toast.error(err instanceof Error ? err.message : "Could not send message.");
    } finally {
      setSending(false);
    }
  }, [channelId, sending, draft, viewer]);

  const handleComposerKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (event.key === "Enter" && !event.shiftKey && !isImeEnter(event)) {
      event.preventDefault();
      void handleSend();
    }
  };

  const openEditDialog = () => {
    if (!channel) return;
    setEditName(channel.name);
    setEditTopic(channel.topic);
    setEditOpen(true);
  };

  const handleSaveEdit = async (event: FormEvent) => {
    event.preventDefault();
    if (!channel || editBusy) return;
    const trimmedName = editName.trim().replace(/^#+/, "");
    if (!trimmedName) return;
    setEditBusy(true);
    try {
      const updated = await updateChannel(channel.id, {
        name: trimmedName,
        topic: editTopic.trim(),
      });
      upsertChannelSummary(updated);
      setEditOpen(false);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update channel.");
    } finally {
      setEditBusy(false);
    }
  };

  const handleDeleteChannel = async () => {
    if (!channel || deleteBusy) return;
    setDeleteBusy(true);
    try {
      await deleteChannel(channel.id);
      removeChannelSummary(channel.id);
      setDeleteOpen(false);
      onNavigateChannelsHome();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not delete channel.");
    } finally {
      setDeleteBusy(false);
    }
  };

  // Empty state: `/channels` with no channel selected.
  if (channelId === null) {
    return (
      <div className="flex min-h-0 flex-1 flex-col bg-background text-foreground">
        <header
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center justify-between border-b border-border/60 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
        >
          <div className="flex min-w-0 items-center gap-1.5">
            <span className="font-semibold text-foreground">Channels</span>
            <Button
              type="button"
              variant="ghost"
              size="icon"
              aria-label="Create channel"
              title="Create channel"
              onClick={onOpenCreateChannel}
              className="size-7 text-muted-foreground hover:text-foreground"
            >
              <Icon icon={Add01Icon} className="size-4" aria-hidden="true" />
            </Button>
          </div>
        </header>
        <div className="m-auto flex max-w-sm flex-col items-center gap-3 px-6 text-center">
          <div className="flex size-10 items-center justify-center rounded-lg bg-muted/60 text-muted-foreground">
            <Icon icon={HashtagIcon} className="size-5" aria-hidden="true" />
          </div>
          <div className="space-y-1">
            <h1 className="text-lg font-semibold text-foreground">Channels</h1>
            <p className="text-sm text-muted-foreground">
              Pick a channel from the sidebar or create a new one for your team.
            </p>
          </div>
          <Button type="button" size="sm" onClick={onOpenCreateChannel}>
            <Icon icon={Add01Icon} className="size-4" aria-hidden="true" />
            Create channel
          </Button>
        </div>
      </div>
    );
  }

  const canEdit =
    channel !== null &&
    (channel.access_level === "owner" || channel.access_level === "edit" || viewer.role === "admin");
  const canDelete =
    channel !== null && (channel.access_level === "owner" || viewer.role === "admin");
  const channelName = channel?.name ?? "channel";
  const isPrivate = channel?.visibility === "private";
  const memberCountText =
    channel !== null ? `${channel.member_count} ${channel.member_count === 1 ? "member" : "members"}` : null;

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background text-foreground">
      {/* 44px shared toolbar row */}
      <header
        {...titleBarDragDeep}
        className={`flex shrink-0 items-center gap-1.5 border-b border-border/60 px-4 ${TOP_ROW} ${CAPTION_BUTTONS_INSET}`}
      >
        <div className="flex min-w-0 items-center gap-1.5">
          <button
            type="button"
            onClick={onNavigateChannelsHome}
            className="shrink-0 text-sm text-muted-foreground transition-colors hover:text-foreground"
          >
            Channels
          </button>
          <span className="shrink-0 text-muted-foreground/60" aria-hidden="true">
            /
          </span>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                aria-label={`Channel menu for ${channelName}`}
                className="flex min-w-0 items-center gap-1 rounded-md px-1.5 py-1 text-sm font-semibold text-foreground transition-colors hover:bg-accent/60"
              >
                <Icon
                  icon={isPrivate ? LockIcon : HashtagIcon}
                  className="size-3.5 shrink-0 text-muted-foreground"
                  aria-hidden="true"
                />
                <FadeText className="min-w-0 max-w-[32ch] whitespace-nowrap">{channelName}</FadeText>
                <Icon
                  icon={ArrowDown01Icon}
                  className="size-3.5 shrink-0 text-muted-foreground"
                  aria-hidden="true"
                />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="w-72">
              {channel !== null && (
                <>
                  <div className="space-y-1 px-2.5 py-2">
                    {channel.topic.trim() !== "" && (
                      <p className="text-sm text-foreground">{channel.topic}</p>
                    )}
                    <p className="text-xs text-muted-foreground">
                      {memberCountText} · {visibilityLabel(channel.visibility)}
                    </p>
                  </div>
                  <DropdownMenuSeparator />
                </>
              )}
              <DropdownMenuItem onSelect={() => setAccessOpen(true)}>
                <Icon icon={UserMultiple02Icon} className="size-4" aria-hidden="true" />
                Access &amp; members
              </DropdownMenuItem>
              {canEdit && (
                <DropdownMenuItem onSelect={openEditDialog}>
                  <Icon icon={PencilEdit01Icon} className="size-4" aria-hidden="true" />
                  Edit channel
                </DropdownMenuItem>
              )}
              {canDelete && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    className="text-destructive focus:text-destructive"
                    onSelect={() => setDeleteOpen(true)}
                  >
                    <Icon icon={Delete02Icon} className="size-4" aria-hidden="true" />
                    Delete channel
                  </DropdownMenuItem>
                </>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </header>

      {/* Scrollable message stream */}
      <div
        ref={scrollerRef}
        data-scrollable
        onScroll={handleScroll}
        className="min-h-0 flex-1 overflow-y-auto overscroll-none px-4"
      >
        <div className="mx-auto flex w-full max-w-3xl flex-col py-6">
          {hasMore && (
            <div className="mb-4 flex justify-center">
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
                  "Load older messages"
                )}
              </Button>
            </div>
          )}

          {!loaded && messages.length === 0 ? (
            <div className="flex items-center justify-center py-16 text-muted-foreground">
              <Spinner className="size-5" />
            </div>
          ) : messages.length === 0 ? (
            <div className="py-12">
              <div className="flex items-center gap-2 text-lg font-semibold text-foreground">
                <Icon
                  icon={isPrivate ? LockIcon : HashtagIcon}
                  className="size-5 text-muted-foreground"
                  aria-hidden="true"
                />
                <span>{channelName}</span>
              </div>
              <p className="mt-1.5 text-sm text-muted-foreground">
                {channel?.topic.trim()
                  ? channel.topic
                  : "This is the beginning of the channel. Say hello below."}
              </p>
            </div>
          ) : (
            <div className="space-y-0.5">
              {messages.map((msg, idx) => {
                const prev = idx > 0 ? messages[idx - 1] : undefined;
                const grouped = prev !== undefined && isSameAuthorBurst(prev, msg);
                const pending = msg.seq <= 0;
                return (
                  <article
                    key={msg.id}
                    className={`group/msg flex gap-3 rounded-md px-2 py-0.5 transition-colors hover:bg-muted/40 ${
                      grouped ? "" : idx === 0 ? "pt-1" : "mt-3 pt-1"
                    } ${pending ? "opacity-70" : ""}`}
                  >
                    {grouped ? (
                      <div className="flex w-8 shrink-0 items-start justify-end pt-1">
                        <span className="select-none text-2xs text-muted-foreground opacity-0 transition-opacity group-hover/msg:opacity-100">
                          {formatShortTime(msg.created_at)}
                        </span>
                      </div>
                    ) : (
                      <div className="pt-0.5">
                        <Avatar
                          src={msg.author_avatar_url}
                          name={msg.author_label}
                          className="size-8 text-xs"
                        />
                      </div>
                    )}
                    <div className="min-w-0 flex-1">
                      {!grouped && (
                        <div className="flex items-baseline gap-2">
                          <span className="text-sm font-semibold text-foreground">{msg.author_label}</span>
                          <time
                            dateTime={msg.created_at}
                            className="text-xs text-muted-foreground"
                          >
                            {formatMessageTime(msg.created_at)}
                          </time>
                        </div>
                      )}
                      <div className={`${MD_CLASS} ${MD_TABLE_CLASS} leading-[1.7] text-foreground`}>
                        <Markdown
                          remarkPlugins={CHAT_MD_PLUGINS}
                          components={mdComponents}
                          urlTransform={chatUrlTransform}
                        >
                          {msg.body}
                        </Markdown>
                      </div>
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </div>
      </div>

      {/* Minimal neutral composer */}
      <div className="shrink-0 px-4 pb-4 pt-2">
        <div className="mx-auto w-full max-w-3xl">
          <div className="flex items-end gap-2 rounded-xl border border-border bg-background px-3 py-2">
            <textarea
              ref={composerRef}
              rows={1}
              value={draft}
              onChange={(e) => {
                setDraft(e.target.value);
                autoResizeComposer();
              }}
              onKeyDown={handleComposerKeyDown}
              placeholder={`Message #${channelName}`}
              aria-label={`Message #${channelName}`}
              className="max-h-44 min-h-6 flex-1 resize-none border-0 bg-transparent py-0.5 text-base text-foreground placeholder:text-muted-foreground outline-none"
            />
            <Button
              type="button"
              size="icon"
              variant={draft.trim() ? "default" : "ghost"}
              disabled={!draft.trim() || sending}
              aria-label="Send message"
              title="Send message"
              onClick={() => void handleSend()}
              className="size-8 shrink-0 rounded-lg"
            >
              <Icon icon={ArrowUp02Icon} className="size-4" aria-hidden="true" />
            </Button>
          </div>
        </div>
      </div>

      {/* Access & members dialog */}
      <Dialog open={accessOpen} onOpenChange={setAccessOpen}>
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle>Access &amp; members</DialogTitle>
            <DialogDescription>
              Choose who can read and participate in #{channelName}.
            </DialogDescription>
          </DialogHeader>
          <AccessPanel kind="channel" id={channelId} disabled={!canEdit} />
        </DialogContent>
      </Dialog>

      {/* Edit channel dialog */}
      <Dialog open={editOpen} onOpenChange={(open) => !editBusy && setEditOpen(open)}>
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle>Edit channel</DialogTitle>
          </DialogHeader>
          <form onSubmit={(e) => void handleSaveEdit(e)} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="edit-channel-name" className="text-sm font-medium text-foreground">
                Name
              </label>
              <Input
                id="edit-channel-name"
                value={editName}
                onChange={(e) => setEditName(e.target.value)}
                disabled={editBusy}
                className="outline-none focus-visible:ring-0"
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="edit-channel-topic" className="text-sm font-medium text-foreground">
                Topic
              </label>
              <Textarea
                id="edit-channel-topic"
                value={editTopic}
                onChange={(e) => setEditTopic(e.target.value)}
                rows={2}
                disabled={editBusy}
                className="resize-none outline-none focus-visible:ring-0"
              />
            </div>
            <div className="flex justify-end gap-2">
              <Button type="button" variant="ghost" size="sm" disabled={editBusy} onClick={() => setEditOpen(false)}>
                Cancel
              </Button>
              <Button type="submit" size="sm" disabled={!editName.trim() || editBusy}>
                {editBusy ? "Saving…" : "Save"}
              </Button>
            </div>
          </form>
        </DialogContent>
      </Dialog>

      {/* Delete channel confirmation */}
      <AlertDialog open={deleteOpen} onOpenChange={(open) => !deleteBusy && setDeleteOpen(open)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete #{channelName}?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently removes the channel and its message history for all members.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleteBusy}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleteBusy}
              className="bg-destructive text-white"
              onClick={(e) => {
                e.preventDefault();
                void handleDeleteChannel();
              }}
            >
              {deleteBusy ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
