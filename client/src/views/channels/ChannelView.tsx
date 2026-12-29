// Channel surface (`/channels`, `/channels/<id>`, `/channels/<id>/t/<msg_id>`,
// `/channels/<id>/board`, `/channels/<id>/board/<task_id>`):
// 44px shared toolbar row with single down-chevron channel menu, Messages/Board
// view tabs, split-pane reply thread & task detail drawers, grouped Markdown
// message stream, inline reply summaries, and minimal neutral composer with `@`
// mention autocomplete.

import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import {
  Add01Icon,
  ArrowDown01Icon,
  ArrowUp02Icon,
  AtIcon,
  Attachment01Icon,
  Delete02Icon,
  HashtagIcon,
  LockIcon,
  Message01Icon,
  PencilEdit01Icon,
  Robot01Icon,
  TaskAdd01Icon,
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
import { createChannelTask, listChannelTasks } from "../../lib/api/channel-tasks";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { AccessPanel } from "../access/AccessPanel";
import { isImeEnter } from "../thread/route";
import type { ChannelSurfaceView } from "./channels-route";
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
import { applyChannelTasks, upsertChannelTask, useChannelTasks } from "./channel-tasks-store";
import { ChannelBoardView } from "./ChannelBoardView";
import { ChannelTaskDrawer } from "./ChannelTaskDrawer";
import { ChannelThreadDrawer } from "./ChannelThreadDrawer";
import {
  ChannelAttachments,
  ChannelComposerAttachments,
  useChannelComposerAttachments,
} from "./ChannelAttachments";
import { ChannelMembersPopover } from "./ChannelMembersPopover";
import {
  ChannelAuthorTrigger,
  ChannelComposerBackdrop,
  ChannelMentionPopover,
  ChannelMessageBody,
  navigateInternalPath,
  useChannelMentions,
} from "./ChannelMentions";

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
  return (
    date.toLocaleDateString([], { month: "short", day: "numeric" }) +
    " " +
    date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })
  );
}

function formatShortTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  return date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}

function isSameCalendarDay(aIso: string, bIso: string): boolean {
  const a = new Date(aIso);
  const b = new Date(bIso);
  if (Number.isNaN(a.getTime()) || Number.isNaN(b.getTime())) return true;
  return (
    a.getFullYear() === b.getFullYear() &&
    a.getMonth() === b.getMonth() &&
    a.getDate() === b.getDate()
  );
}

function formatDateDivider(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  const now = new Date();
  if (isSameCalendarDay(iso, now.toISOString())) return "Today";
  const yesterday = new Date(now);
  yesterday.setDate(now.getDate() - 1);
  if (isSameCalendarDay(iso, yesterday.toISOString())) return "Yesterday";
  return date.toLocaleDateString([], { weekday: "short", month: "short", day: "numeric" });
}

function isSameAuthorBurst(prev: ChannelMessage, curr: ChannelMessage): boolean {
  if ((prev.reply_count ?? 0) > 0) return false;
  if (!isSameCalendarDay(prev.created_at, curr.created_at)) return false;
  const prevAuthor = prev.author_profile_id
    ? `profile:${prev.author_profile_id}`
    : (prev.author_user_id ?? `label:${prev.author_label}`);
  const currAuthor = curr.author_profile_id
    ? `profile:${curr.author_profile_id}`
    : (curr.author_user_id ?? `label:${curr.author_label}`);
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
  view = "messages",
  threadRootId = null,
  taskId = null,
  viewer,
  onNavigateChannelsHome,
  onOpenCreateChannel,
  onChangeView,
  onOpenThread,
  onCloseThread,
  onOpenTask,
  onCloseTask,
  onOpenChat,
}: {
  channelId: string | null;
  view?: ChannelSurfaceView;
  threadRootId?: string | null;
  taskId?: string | null;
  viewer: ChannelViewViewer;
  onNavigateChannelsHome: () => void;
  onOpenCreateChannel: () => void;
  onChangeView?: (view: ChannelSurfaceView) => void;
  onOpenThread?: (rootMessageId: string) => void;
  onCloseThread?: () => void;
  onOpenTask?: (taskId: string) => void;
  onCloseTask?: () => void;
  onOpenChat?: (chatId: string) => void;
}) {
  const channels = useChannelList();
  const { messages, hasMore, loaded } = useChannelMessages(channelId);
  const { tasks, loaded: tasksLoaded } = useChannelTasks(channelId);
  const channel = useMemo(
    () => (channelId ? (channels?.find((c) => c.id === channelId) ?? null) : null),
    [channels, channelId],
  );
  const activeRootMessage = useMemo(
    () => (threadRootId ? (messages.find((m) => m.id === threadRootId) ?? null) : null),
    [messages, threadRootId],
  );
  const activeTaskCount = useMemo(
    () => tasks.filter((t) => t.status !== "done").length,
    [tasks],
  );

  const [loadingOlder, setLoadingOlder] = useState(false);
  const [draft, setDraft] = useState("");
  const [cursorPos, setCursorPos] = useState(0);
  const [sending, setSending] = useState(false);
  const [accessOpen, setAccessOpen] = useState(false);
  const [membersRefreshKey, setMembersRefreshKey] = useState(0);
  const [editOpen, setEditOpen] = useState(false);
  const [editName, setEditName] = useState("");
  const [editTopic, setEditTopic] = useState("");
  const [editBusy, setEditBusy] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [deleteBusy, setDeleteBusy] = useState(false);
  const [taskFullScreen, setTaskFullScreen] = useState(false);

  useEffect(() => {
    if (!taskId || view !== "board") setTaskFullScreen(false);
  }, [taskId, view]);

  const scrollerRef = useRef<HTMLDivElement>(null);
  const composerRef = useRef<HTMLTextAreaElement>(null);
  const backdropRef = useRef<HTMLDivElement>(null);
  const pinnedToBottomRef = useRef(true);
  const lastMarkedSeqRef = useRef<Record<string, number>>({});
  const stableKeysRef = useRef<Map<string, string>>(new Map());
  const attachments = useChannelComposerAttachments(channelId);
  const mentions = useChannelMentions({
    channelId,
    draft,
    cursorPos,
    setDraft,
    setCursorPos,
    textareaRef: composerRef,
    maxHeight: 180,
  });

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

  // Seed channel tasks once over HTTP if the socket sync has not populated them yet.
  useEffect(() => {
    if (!channelId || tasksLoaded) return;
    let cancelled = false;
    void listChannelTasks(channelId)
      .then((list) => {
        if (cancelled) return;
        applyChannelTasks(channelId, list);
      })
      .catch(() => {
        /* live socket frames will populate tasks when available */
      });
    return () => {
      cancelled = true;
    };
  }, [channelId, tasksLoaded]);

  // Reset overlays and scroll pin when switching channels.
  useEffect(() => {
    pinnedToBottomRef.current = true;
    setAccessOpen(false);
    setEditOpen(false);
    setDeleteOpen(false);
  }, [channelId]);

  // Keep scrolled to the newest message synchronously before paint to prevent 1-frame jitter.
  useLayoutEffect(() => {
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
    if (!channelId || sending || attachments.hasUploading) return;
    const rawBody = draft.trim();
    const body = mentions.resolveOutgoingBody(rawBody);
    const uploaded = attachments.uploadedAttachments;
    if (body === "" && uploaded.length === 0) return;
    const taken = attachments.takeForSend();
    const attachmentIds = uploaded.map((a) => a.id);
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
    addOptimisticChannelMessage(channelId, optimistic);
    setSending(true);
    try {
      const confirmed = await postChannelMessage(
        channelId,
        body,
        clientMsgId,
        undefined,
        attachmentIds.length > 0 ? attachmentIds : undefined,
      );
      stableKeysRef.current.set(confirmed.id, clientMsgId);
      settleOptimisticChannelMessage(channelId, clientMsgId, confirmed);
      attachments.releaseTaken(taken);
    } catch (err) {
      removeOptimisticChannelMessage(channelId, clientMsgId);
      setDraft(body);
      attachments.restoreFailedSend(taken);
      toast.error(err instanceof Error ? err.message : "Could not send message.");
    } finally {
      setSending(false);
    }
  }, [channelId, sending, draft, viewer, attachments, mentions]);

  const handleComposerKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (mentions.handleKeyDown(event)) return;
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

  const handlePromoteMessageToTask = useCallback(
    async (msg: ChannelMessage) => {
      if (!channelId) return;
      const firstLine =
        msg.body
          .split(/\r?\n/)
          .map((line) => line.trim())
          .find((line) => line.length > 0) ?? "";
      const title = (firstLine || "Task from message").slice(0, 120);
      try {
        const created = await createChannelTask(channelId, {
          title,
          description: msg.body,
          status: "queued",
          source_message_id: msg.id,
        });
        upsertChannelTask(created);
        onOpenTask?.(created.id);
      } catch (err) {
        toast.error(err instanceof Error ? err.message : "Could not create task.");
      }
    },
    [channelId, onOpenTask],
  );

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
  const threadDrawerOpen = view === "messages" && threadRootId !== null && threadRootId !== "";
  const taskDrawerOpen = view === "board" && taskId !== null && taskId !== "";
  const drawerOpen = threadDrawerOpen || taskDrawerOpen;

  return (
    <div className="guild-chat-surface flex min-h-0 flex-1 overflow-hidden bg-background text-foreground">
      {/* Main channel pane (hidden on < md when a right-hand drawer is open, or always when taskFullScreen) */}
      <div
        className={`min-h-0 min-w-0 flex-1 flex-col ${
          drawerOpen ? (taskDrawerOpen && taskFullScreen ? "hidden" : "hidden md:flex") : "flex"
        }`}
      >
        {/* 44px shared toolbar row */}
        <header
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-3 sm:px-5 ${TOP_ROW} ${drawerOpen ? "" : CAPTION_BUTTONS_INSET}`}
        >
          <div className="flex min-w-0 flex-1 items-center gap-1 sm:gap-1.5">
            <button
              type="button"
              onClick={onNavigateChannelsHome}
              className="hidden shrink-0 text-sm text-muted-foreground transition-colors hover:text-foreground sm:inline"
            >
              Channels
            </button>
            <span className="hidden shrink-0 text-muted-foreground/60 sm:inline" aria-hidden="true">
              /
            </span>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  aria-label={`Channel menu for ${channelName}`}
                  className="flex min-w-0 items-center gap-1 rounded-md px-1 py-1 text-sm font-semibold text-foreground transition-colors hover:bg-accent/60 sm:px-1.5"
                >
                  <Icon
                    icon={isPrivate ? LockIcon : HashtagIcon}
                    className="size-3.5 shrink-0 text-muted-foreground"
                    aria-hidden="true"
                  />
                  <FadeText className="min-w-0 max-w-[14ch] whitespace-nowrap sm:max-w-[32ch]">{channelName}</FadeText>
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

            {/* Messages / Board view tabs */}
            <nav aria-label="Channel views" className="ml-1 flex shrink-0 items-center gap-0.5 sm:ml-2 sm:gap-1">
              <button
                type="button"
                aria-current={view === "messages" ? "page" : undefined}
                onClick={() => onChangeView?.("messages")}
                className={`relative whitespace-nowrap px-1.5 py-1 text-sm transition-colors sm:px-2 ${
                  view === "messages"
                    ? "font-medium text-foreground after:absolute after:inset-x-1.5 after:-bottom-[7px] after:h-[2px] after:bg-foreground sm:after:inset-x-2"
                    : "text-muted-foreground hover:text-foreground"
                }`}
              >
                Messages
              </button>
              <button
                type="button"
                aria-current={view === "board" ? "page" : undefined}
                onClick={() => onChangeView?.("board")}
                className={`relative inline-flex items-baseline gap-1 whitespace-nowrap px-1.5 py-1 text-sm transition-colors sm:px-2 ${
                  view === "board"
                    ? "font-medium text-foreground after:absolute after:inset-x-1.5 after:-bottom-[7px] after:h-[2px] after:bg-foreground sm:after:inset-x-2"
                    : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <span>Tasks</span>
                {activeTaskCount > 0 && (
                  <span className="text-xs tabular-nums text-muted-foreground">
                    {activeTaskCount}
                  </span>
                )}
              </button>
            </nav>
          </div>
          <ChannelMembersPopover
            channelId={channelId}
            memberCount={channel?.member_count ?? 0}
            canManage={canEdit}
            refreshKey={membersRefreshKey}
            onSelectMention={mentions.insertMentionHandle}
            onManageAccess={() => setAccessOpen(true)}
          />
        </header>

        {view === "board" ? (
          <ChannelBoardView
            channelId={channelId}
            tasks={tasks}
            loaded={tasksLoaded}
            members={mentions.people}
            selectedTaskId={taskId}
            onSelectTask={(nextTaskId) => onOpenTask?.(nextTaskId)}
          />
        ) : (
          <>
        {/* Flush-left, bottom-anchored Slack-style message stream */}
        <div
          ref={scrollerRef}
          data-scrollable
          onScroll={handleScroll}
          className="flex min-h-0 flex-1 flex-col overflow-y-auto overscroll-none"
        >
          <div className="mt-auto flex w-full flex-col pb-3 pt-6">
            {hasMore && (
              <div className="mb-4 flex justify-center px-5">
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
            ) : (
              <>
                {/* Channel intro header at top of history */}
                {!hasMore && (
                  <div className="mb-3 border-b border-border/40 px-5 pb-5">
                    <div className="flex items-center gap-1.5 text-lg font-bold tracking-tight text-foreground">
                      <Icon
                        icon={isPrivate ? LockIcon : HashtagIcon}
                        className="size-5 shrink-0 text-muted-foreground"
                        aria-hidden="true"
                      />
                      <span>{channelName}</span>
                    </div>
                    <p className="mt-1 text-sm text-muted-foreground">
                      {channel?.topic.trim()
                        ? channel.topic
                        : "This is the beginning of the channel. Say hello or @mention an agent below."}
                    </p>
                  </div>
                )}

                {messages.length > 0 && (
                  <div>
                    {messages.map((msg, idx) => {
                      const prev = idx > 0 ? messages[idx - 1] : undefined;
                      const showDateDivider =
                        idx === 0 || (prev !== undefined && !isSameCalendarDay(prev.created_at, msg.created_at));
                      const grouped = !showDateDivider && prev !== undefined && isSameAuthorBurst(prev, msg);
                      const pending = msg.seq <= 0;
                      const replyCount = msg.reply_count ?? 0;
                      const isThreadSelected = threadRootId === msg.id;
                      const key = stableKeysRef.current.get(msg.id) ?? msg.id;
                      return (
                        <div key={key}>
                          {showDateDivider && (
                            <div className="flex items-center gap-3 px-5 pb-2 pt-3">
                              <div className="h-px flex-1 bg-border/50" aria-hidden="true" />
                              <span className="shrink-0 text-xs font-medium text-muted-foreground">
                                {formatDateDivider(msg.created_at)}
                              </span>
                              <div className="h-px flex-1 bg-border/50" aria-hidden="true" />
                            </div>
                          )}
                          <article
                            className={`group/msg relative flex gap-3 px-5 transition-colors hover:bg-foreground/[0.03] ${
                              grouped ? "py-0.5" : idx === 0 || showDateDivider ? "py-1.5" : "mt-2 py-1.5"
                            } ${isThreadSelected ? "bg-foreground/[0.04]" : ""}`}
                          >
                            {grouped ? (
                              <div className="flex w-9 shrink-0 items-start justify-end pt-1">
                                <span className="select-none text-2xs tabular-nums text-muted-foreground opacity-0 transition-opacity group-hover/msg:opacity-80">
                                  {formatShortTime(msg.created_at)}
                                </span>
                              </div>
                            ) : (
                              <div className="pt-0.5">
                                {msg.author_profile_id ? (
                                  <span
                                    aria-hidden="true"
                                    className="flex size-9 shrink-0 items-center justify-center rounded-lg border border-blue-500/20 bg-blue-500/10 text-blue-600 dark:bg-blue-400/15 dark:text-blue-400"
                                  >
                                    <Icon icon={Robot01Icon} className="size-4" aria-hidden="true" />
                                  </span>
                                ) : (
                                  <Avatar
                                    src={msg.author_avatar_url}
                                    name={msg.author_label}
                                    className="size-9 rounded-lg text-xs"
                                  />
                                )}
                              </div>
                            )}
                            <div className="min-w-0 flex-1">
                              {!grouped && (
                                <div className="flex items-baseline gap-2">
                                  <ChannelAuthorTrigger
                                    authorLabel={msg.author_label}
                                    authorUserId={msg.author_user_id}
                                    authorProfileId={msg.author_profile_id}
                                    authorAvatarUrl={msg.author_avatar_url}
                                    members={mentions.people}
                                    onMention={mentions.insertMentionHandle}
                                  />
                                  {msg.author_profile_id ? (
                                    <span className="text-xs text-muted-foreground">
                                      Agent ·{" "}
                                      <time dateTime={msg.created_at}>{formatMessageTime(msg.created_at)}</time>
                                    </span>
                                  ) : (
                                    <time
                                      dateTime={msg.created_at}
                                      className="text-xs text-muted-foreground"
                                    >
                                      {formatMessageTime(msg.created_at)}
                                    </time>
                                  )}
                                </div>
                              )}
                              <ChannelMessageBody
                                body={msg.body}
                                className="max-w-[78ch] leading-[1.48] [&>p]:leading-[1.48]"
                                members={mentions.people}
                                onNavigatePath={navigateInternalPath}
                                onMention={mentions.insertMentionHandle}
                              />
                              <ChannelAttachments attachments={msg.attachments} />
                              {replyCount > 0 && onOpenThread && (
                                <button
                                  type="button"
                                  onClick={() => onOpenThread(msg.id)}
                                  className="-ml-1.5 mt-1.5 inline-flex items-center gap-2 rounded-lg border border-transparent px-2 py-1 text-xs transition-colors hover:border-border/60 hover:bg-foreground/[0.03]"
                                >
                                  <Icon
                                    icon={Message01Icon}
                                    className="size-3.5 text-blue-600 dark:text-blue-400"
                                    aria-hidden="true"
                                  />
                                  <span className="font-semibold text-blue-600 dark:text-blue-400">
                                    {replyCount === 1 ? "1 reply" : `${replyCount} replies`}
                                  </span>
                                  {msg.last_reply_at && (
                                    <span className="text-muted-foreground">
                                      Last reply {formatMessageTime(msg.last_reply_at)}
                                    </span>
                                  )}
                                </button>
                              )}
                            </div>

                            {/* Floating hover action bar */}
                            {!pending && (onOpenThread || onOpenTask) && (
                              <div className="pointer-events-none absolute -top-3 right-5 flex items-center gap-0.5 rounded-lg border border-border/70 bg-card p-0.5 opacity-0 shadow-xs transition-opacity group-hover/msg:pointer-events-auto group-hover/msg:opacity-100 focus-within:pointer-events-auto focus-within:opacity-100">
                                {onOpenThread && (
                                  <Button
                                    type="button"
                                    variant="ghost"
                                    size="icon"
                                    aria-label="Reply in thread"
                                    title="Reply in thread"
                                    onClick={() => onOpenThread(msg.id)}
                                    className="size-7 text-muted-foreground hover:text-foreground"
                                  >
                                    <Icon icon={Message01Icon} className="size-3.5" aria-hidden="true" />
                                  </Button>
                                )}
                                {onOpenTask && (
                                  <Button
                                    type="button"
                                    variant="ghost"
                                    size="icon"
                                    aria-label="Create task"
                                    title="Create task"
                                    onClick={() => void handlePromoteMessageToTask(msg)}
                                    className="size-7 text-muted-foreground hover:text-foreground"
                                  >
                                    <Icon icon={TaskAdd01Icon} className="size-3.5" aria-hidden="true" />
                                  </Button>
                                )}
                              </div>
                            )}
                          </article>
                        </div>
                      );
                    })}
                  </div>
                )}
              </>
            )}
          </div>
        </div>

        {/* Full-width hairline-bordered Slack editor composer */}
        <div className="relative z-30 shrink-0 px-5 pb-4 pt-1">
          <div className="relative w-full">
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
                  className="px-3.5 pb-1.5 pt-2.5 font-sans text-base leading-6"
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
                  onKeyDown={handleComposerKeyDown}
                  placeholder={`Message #${channelName}`}
                  aria-label={`Message #${channelName}`}
                  className="relative z-10 min-h-10 max-h-40 w-full resize-none border-0 bg-transparent px-3.5 pb-1.5 pt-2.5 font-sans text-base leading-6 text-foreground placeholder:text-muted-foreground shadow-none outline-none"
                />
              </div>
              <div className="flex flex-nowrap items-center justify-between gap-x-2 px-2 pb-1.5 pt-1">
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
                  aria-label="Send message"
                  title="Send message"
                  onClick={() => void handleSend()}
                  className="size-7 shrink-0 rounded-lg bg-foreground text-background hover:bg-foreground/90 disabled:opacity-35 pointer-coarse:size-9"
                >
                  <Icon icon={ArrowUp02Icon} className="size-4" aria-hidden="true" />
                </Button>
              </div>
            </div>
          </div>
        </div>
          </>
        )}
      </div>

      {/* Right-hand reply thread drawer */}
      {threadDrawerOpen && (
        <ChannelThreadDrawer
          channelId={channelId}
          rootMessageId={threadRootId}
          rootMessage={activeRootMessage}
          viewer={viewer}
          onClose={() => onCloseThread?.()}
        />
      )}

      {/* Right-hand task detail drawer */}
      {taskDrawerOpen && (
        <ChannelTaskDrawer
          channelId={channelId}
          taskId={taskId}
          tasks={tasks}
          fullScreen={taskFullScreen}
          onToggleFullScreen={() => setTaskFullScreen((v) => !v)}
          onClose={() => onCloseTask?.()}
          onOpenChat={onOpenChat}
          onOpenSourceMessage={(messageId) => onOpenThread?.(messageId)}
        />
      )}

      {/* Access & members dialog */}
      <Dialog
        open={accessOpen}
        onOpenChange={(open) => {
          setAccessOpen(open);
          if (!open) setMembersRefreshKey((k) => k + 1);
        }}
      >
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
