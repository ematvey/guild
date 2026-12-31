// The member socket: one connection per view that owns thread
// reconciliation in both browser and Tauri webview mode. The Tauri app
// process keeps the separate machine socket.
import { useEffect, useRef, type RefObject } from "react";
import { toast } from "sonner";
import { startSocket } from "../../../lib/socket-client";
import { applyMachineList, applyMachineStatus } from "../../../lib/machines-store";
import { applyMemberProfile } from "../../../lib/profile-store";
import { applyContextUsage } from "../../../lib/context-usage-store";
import { applyWorkspaceIdentity } from "../../../lib/workspace-store";
import { hydrateWorkingFolders } from "../../../lib/working-folders";
import { applyWorkspaceSync, bumpAllWorkspaceSyncRevisions } from "../../../lib/workspace-sync-store";
import type { ChatSummary } from "../../../lib/api/chats";
import type { ThreadState } from "../../../lib/thread-events";
import type { OutgoingCommand } from "../../../lib/outgoing-command";
import { statusAfterGenerating } from "../status";
import {
  applyArchivedChatList,
  applyChatList,
  applyChatRow,
  archivedProjectsStore,
  bumpChatActivity,
  chatsStore,
  chatStatusStore,
  invalidatePagedChatCaches,
  projectsStore,
  removeChatRow,
  resetSubagentTrees,
  setAddressedChatId,
  setSubagentTree,
} from "../chat-stores";
import type { ThreadStoreHandle } from "./use-thread-store";
import { applyWindowTitle } from "../../../lib/window-title";
import { applyTelemetrySetting, traceEvent } from "../../../lib/telemetry";
import { HAS_SHELL } from "../../../lib/session";
import {
  clearDesktopAttention,
  DesktopNotificationTracker,
  dispatchDesktopNotification,
  installDesktopAudioUnlock,
  type DesktopNotificationEvent,
} from "../../../lib/desktop-notifications";
import {
  applyActivityConversation,
  applyActivityList,
  applyActivityListUnavailable,
  applyActivityRun,
  applyAgentList,
  applyAgentRoutines,
  applyAgentRun,
  applyAgentThreads,
  applyRoutineList,
  registerSocketResync,
  resetAgentSlices,
} from "../../agents/agents-store";
import { activityListQuery, type AgentsRoute } from "../../agents/agents-route";
import { applyOrgEvent, applySkillCatalog } from "../../skills/skills-store";
import { applyAppList } from "../../apps/apps-store";
import { applySpaceEvent, applySpaceList } from "../../spaces/spaces-store";
import {
  applyChannelList,
  applyChannelMessages,
  applyChannelState,
  invalidateChannelLoadFlags,
  setChannelsViewerUserId,
} from "../../channels/channels-store";
import {
  applyChannelTasks,
  applyGlobalTasks,
  invalidateTaskLoadFlags,
} from "../../channels/channel-tasks-store";
import { applyInboxMentions } from "../../attention/inbox-mentions-store";
import { applyMemberConnections } from "../../connections/connections-store";
import { applyGuildMcpServerClients } from "../../settings/mcp-server-store";
import { applyWorkProfiles } from "../work-profiles-store";
import { applyAdminProfiles } from "../../org/runtime/profiles-store";
import { applyAdminCompliance, applyAdminIntegrations } from "../../org/integrations/integrations-store";
import { applyAdminLLMConfig } from "../../org/integrations/llm-config-store";
import { applyAdminIdentity } from "../../org/settings/identity-store";

/** The send path the socket settles: the outgoing queue and the user
 *  message ids the server has echoed. */
export interface OutgoingSettle {
  outgoingRef: RefObject<Map<string, OutgoingCommand>>;
  observedUserIdsRef: RefObject<Set<string>>;
  settleOutgoing: (command: OutgoingCommand) => void;
}

export interface MemberSocketDeps {
  signOut: () => void;
  /** The open view's thread store (useThreadStore). */
  thread: ThreadStoreHandle;
  outgoing: OutgoingSettle;
  /** The open chat no longer exists server-side. */
  recoverMissingChatRef: RefObject<() => void>;
  /** Workspace/account scope attached to native desktop notifications so a
   *  click after switching workspaces never opens a foreign chat id. */
  notificationScope?: string;
  /** Current Activity route (if viewing Org Activity) for live sync subscriptions. */
  agentsRoute?: AgentsRoute | null;
  /** Currently open channel id (`/channels/<id>`) for live sync subscriptions. */
  openChannelId?: string | null;
  /** Current member role for Activity list queries. */
  role?: string;
  /** Optional callback invoked when the server pushes an authoritative `chat_deleted` frame. */
  onChatDeleted?: (chatId: string) => void;
}

/** Writes the chat-list stores from socket frames; the open view's thread
 *  store and send path come in as `deps`. */
export function useMemberSocket(deps: MemberSocketDeps) {
  const {
    signOut,
    thread,
    outgoing,
    recoverMissingChatRef,
    notificationScope,
    agentsRoute = null,
    openChannelId = null,
    role = "member",
    onChatDeleted,
  } = deps;
  const agentsRouteRef = useRef<AgentsRoute | null>(agentsRoute);
  agentsRouteRef.current = agentsRoute;
  const openChannelIdRef = useRef<string | null>(openChannelId);
  openChannelIdRef.current = openChannelId;
  const roleRef = useRef<string>(role);
  roleRef.current = role;
  const memberProfileRef = useRef<{ id?: string; email?: string; display_name?: string | null } | null>(null);
  const { store, retireSendPending, openChatIdRef, onThreadStateApplied, applyChatTree, cancelPending } = thread;
  const { outgoingRef, observedUserIdsRef, settleOutgoing } = outgoing;
  const socketRef = useRef<ReturnType<typeof startSocket> | null>(null);
  const syncingChatsRef = useRef(new Map<string, number>());
  // The newest event id whose read-marker POST already fired per chat:
  // thread_state frames arrive per streamed delta batch, and marking read
  // per frame spammed /read hundreds of times over one active turn — the
  // marker only needs to move when the view carries events it hasn't
  // covered yet.
  const lastReadMarkRef = useRef(new Map<string, string>());
  // Chats whose read frame reached the socket in this connection: a push
  // may only hide an open chat's dot once its read was actually sent.
  const readSentRef = useRef(new Set<string>());
  // Chats whose sync bracket applied a state. A sync that failed carries
  // no view to read, so its done phase must not move the marker.
  const syncedAppliedRef = useRef(new Set<string>());
  // Chats whose read already went out inside the current sync bracket, so
  // the done phase does not send it a second time.
  const syncedReadRef = useRef(new Set<string>());
  // Tracks thread status transitions for desktop notifications (Tauri shell).
  const desktopNotificationsRef = useRef(new DesktopNotificationTracker());
  // Tracks whether the socket has connected at least once (to distinguish reconnects).
  const hasConnectedOnceRef = useRef(false);
  // Tracks seen unread `@mention` IDs so only newly-arrived mentions after initial sync trigger desktop notifications.
  const mentionsInitializedRef = useRef(false);
  const seenMentionIdsRef = useRef(new Set<string>());
  // Tracks message IDs that already dispatched a desktop mention notification (dedupes across channel_mentions and channel_messages).
  const notifiedMentionMessageIdsRef = useRef(new Set<string>());

  const notifyDesktop = (events: DesktopNotificationEvent[]) => {
    if (!HAS_SHELL || events.length === 0) return;
    for (const ev of events) {
      void dispatchDesktopNotification(notificationScope ? { ...ev, scope: notificationScope } : ev).catch(() => {});
    }
  };

  /** Someone is plausibly looking at this client: the page is visible and
   *  its window has focus. Only then does the open chat count as read. A
   *  window left open on a chat (another monitor, behind other windows, a
   *  background tab) stays "visible" without anyone reading it, and a read
   *  mark from it would suppress the push to the member's phone. */
  const isVisible = () =>
    typeof document === "undefined" ||
    (document.visibilityState === "visible" && (typeof document.hasFocus !== "function" || document.hasFocus()));

  /** Sends one read mark and hides the chat's dot only when the frame left
   *  the socket. A dropped frame keeps the dot and the guard, so the next
   *  state or sync retries instead of losing the mark until a reload. */
  const sendRead = (cid: string): boolean => {
    if (socketRef.current?.markRead(cid) !== true) return false;
    readSentRef.current.add(cid);
    chatStatusStore.update((prev) => (prev[cid]?.unread ? { ...prev, [cid]: { ...prev[cid], unread: false } } : prev));
    return true;
  };

  /** Pushed list rows as this client shows them. The open chat's turns are
   *  on screen: the server's read watermark lags the local read, so a push
   *  landing in between must not raise its unread badge. A title is
   *  write-once after it is set: a row without one is older than the row
   *  already held, so the known title stays. */
  const pushedRows = (rows: ChatSummary[]): ChatSummary[] => {
    const open = openChatIdRef.current;
    const read = open !== null && readSentRef.current.has(open);
    const known = new Map((chatsStore.get() ?? []).map((c) => [c.id, c.title]));
    return rows.map((c) => {
      const unread = read && c.id === open && c.unread ? { ...c, unread: false } : c;
      const prior = known.get(c.id);
      return prior && !unread.title ? { ...unread, title: prior } : unread;
    });
  };

  /** Durable user messages the server echoed: each settles the optimistic
   *  send it carries the id of. */
  const settleEchoes = (cid: string, rows: ThreadState["events"]) => {
    for (const row of rows) {
      if (row.event.type !== "user_message") continue;
      observedUserIdsRef.current.add(row.id);
      const command = outgoingRef.current.get(row.id);
      if (command && command.chatId === cid) settleOutgoing(command);
    }
  };

  const applyHistory = (state: ThreadState) => {
    const cid = state.chat_id;
    // The reducer owns the watermark and the view: a sequenced state applies
    // only its new events (a stale one changes nothing anywhere).
    const applied = store.mutate((r) => r.applyState(state));
    traceEvent("thread.state", {
      seq: state.seq,
      events: state.events.length,
      generating: state.generating,
      open: cid === openChatIdRef.current,
      synced: syncingChatsRef.current.has(cid),
      stale: applied.stale,
    });
    if (applied.stale) return;
    onThreadStateApplied(cid);
    settleEchoes(cid, state.events);
    const resyncing = syncingChatsRef.current.has(cid);
    notifyDesktop(desktopNotificationsRef.current.onThreadState(cid, state.generating, resyncing));
    const watching = cid === openChatIdRef.current && isVisible();
    chatStatusStore.update((prev) => ({
      ...prev,
      [cid]: statusAfterGenerating(prev[cid], state.generating, watching),
    }));
    // ThreadState carries the chat's project fields: a live re-bind from
    // another device updates this client's row, so the chip and the sidebar
    // agree without a reload. It also carries the log through its last row:
    // that row's stamp is the chat's recent-activity sort key (the sidebar
    // fold-outs re-sort on it).
    const activity = state.events[state.events.length - 1]?.created_at;
    chatsStore.update(
      (prev) =>
        prev?.map((c) =>
          c.id === cid
            ? {
                ...c,
                project_id: state.project_id,
                project_name: state.project_name,
                project_machine_label: state.project_machine_label,
                ...(activity !== undefined ? { last_activity_at: activity } : {}),
              }
            : c,
        ) ?? prev,
    );
    if (cid !== openChatIdRef.current) return;
    if (syncingChatsRef.current.has(cid)) syncedAppliedRef.current.add(cid);
    // The server spoke for this chat: the local pending send retires and
    // `generating` owns the turn from here (the route chat is the target even
    // while the old thread is still displayed). A state that predates the
    // send's accept leaves it alone: the server reserves `generating` before
    // it echoes the message, so a state that is generating, carries the
    // echo, or is a full resync view speaks for the send.
    const resync = syncingChatsRef.current.has(cid);
    retireSendPending(cid, "thread_state", (key) => state.generating || resync || observedUserIdsRef.current.has(key));
    // The read mark follows the route chat, not the painted one: the first
    // state of an uncached open is what triggers the swap, and the paint ref
    // still names the old chat at this point.
    if (isVisible()) {
      const lastEventId = state.events[state.events.length - 1]?.id;
      if (lastEventId !== undefined && lastReadMarkRef.current.get(cid) !== lastEventId && sendRead(cid)) {
        lastReadMarkRef.current.set(cid, lastEventId);
        syncedReadRef.current.add(cid);
      }
    }
  };

  // The socket's handlers are registered once for the component lifetime.
  // Each reads this render's callbacks through `latest`, so a callback that
  // changes between renders is never called stale.
  const latest = useRef({
    applyHistory,
    pushedRows,
    sendRead,
    signOut,
    applyChatTree,
    cancelPending,
    settleEchoes,
    onChatDeleted,
  });
  latest.current = {
    applyHistory,
    pushedRows,
    sendRead,
    signOut,
    applyChatTree,
    cancelPending,
    settleEchoes,
    onChatDeleted,
  };
  const live = () => latest.current;

  // One member socket serves both browser tabs and Tauri webviews. The
  // Tauri app process has its own machine socket for tool execution.
  useEffect(() => {
    const connection = startSocket({
      onConnect: () => {
        syncingChatsRef.current.clear();
        // A read frame sent just before the old socket died may never have
        // been processed: forget the guard so the reconnect sync re-sends it.
        lastReadMarkRef.current.clear();
        readSentRef.current.clear();
        // The reconnect sync's state re-derives each open view in full.
        store.mutate((r) => r.invalidate());
        invalidatePagedChatCaches();
        invalidateChannelLoadFlags();
        invalidateTaskLoadFlags();
        if (hasConnectedOnceRef.current) {
          bumpAllWorkspaceSyncRevisions();
        } else {
          hasConnectedOnceRef.current = true;
        }
        resetSubagentTrees();
        resetAgentSlices();
      },
      onMachineStatus: applyMachineStatus,
      onWorkspaceIdentity: (identity) => {
        applyWorkspaceIdentity(identity);
        // The org's telemetry switch rides the identity frame: the client
        // obeys it and never decides on its own.
        applyTelemetrySetting(identity.telemetry);
        traceEvent("telemetry.switch", { enabled: identity.telemetry });
        applyWindowTitle(identity.name);
      },
      onMachineList: applyMachineList,
      onMemberProfile: (user) => {
        if (roleRef.current !== user.role) applyActivityList(null);
        roleRef.current = user.role;
        const prevUserId = memberProfileRef.current?.id;
        if (prevUserId && user.id && prevUserId !== user.id) {
          mentionsInitializedRef.current = false;
          seenMentionIdsRef.current.clear();
          notifiedMentionMessageIdsRef.current.clear();
        }
        memberProfileRef.current = user;
        setChannelsViewerUserId(user.id ?? null);
        if (user.org_id && user.id) {
          hydrateWorkingFolders(`${user.org_id}:${user.id}`);
        }
        applyMemberProfile(user);
      },
      onAgentList: applyAgentList,
      onAgentRun: applyAgentRun,
      onActivityList: applyActivityList,
      onActivityListUnavailable: applyActivityListUnavailable,
      onActivityConversation: applyActivityConversation,
      onActivityRun: applyActivityRun,
      onAgentThreads: applyAgentThreads,
      onAgentRoutines: applyAgentRoutines,
      onRoutineList: applyRoutineList,
      onSkillCatalog: (items, installs) => applySkillCatalog({ items, installs }),
      onAppList: applyAppList,
      onSpaceList: (spaces, canCreate, deletedSpaces) => applySpaceList(spaces, canCreate, deletedSpaces),
      onSpaceEvent: applySpaceEvent,
      onChannelList: applyChannelList,
      onChannelState: applyChannelState,
      onChannelMessages: (frame) => {
        const me = memberProfileRef.current;
        applyChannelMessages(frame, { viewerUserId: me?.id ?? null });
        if (!me || !frame.messages?.length) return;
        if (
          openChannelIdRef.current === frame.channel_id &&
          typeof document !== "undefined" &&
          document.visibilityState === "visible" &&
          typeof document.hasFocus === "function" &&
          document.hasFocus()
        ) {
          return;
        }
        const tokens = new Set<string>();
        const dn = me.display_name?.trim().toLowerCase();
        if (dn) {
          tokens.add(dn);
          const first = dn.split(/\s+/)[0];
          if (first && first.length >= 2) tokens.add(first);
        }
        const emailLocal = me.email?.split("@")[0]?.trim().toLowerCase();
        if (emailLocal) tokens.add(emailLocal);
        if (tokens.size === 0) return;
        for (const msg of frame.messages) {
          if (!msg.body || !msg.body.includes("@")) continue;
          if (me.id && msg.author_user_id === me.id) continue;
          const lower = msg.body.toLowerCase();
          let matched = false;
          for (const tok of tokens) {
            if (lower.includes(`@${tok}`)) {
              matched = true;
              break;
            }
          }
          if (matched && !notifiedMentionMessageIdsRef.current.has(msg.id)) {
            notifiedMentionMessageIdsRef.current.add(msg.id);
            void dispatchDesktopNotification({
              kind: "channel_mention",
              title: `${msg.author_label || "Someone"} mentioned you`,
              body: msg.body,
              ...(notificationScope ? { scope: notificationScope } : {}),
            }).catch(() => {});
            break;
          }
        }
      },
      onChannelTasks: ({ channel_id, tasks }) => {
        if (channel_id == null) {
          applyGlobalTasks(tasks);
        } else {
          applyChannelTasks(channel_id, tasks);
        }
      },
      onChannelMentions: (mentions) => {
        applyInboxMentions(mentions);
        if (!mentionsInitializedRef.current) {
          seenMentionIdsRef.current.clear();
          for (const m of mentions) {
            seenMentionIdsRef.current.add(m.id);
          }
          mentionsInitializedRef.current = true;
          return;
        }
        const newlyArrived = mentions.filter((m) => !seenMentionIdsRef.current.has(m.id));
        for (const m of mentions) {
          seenMentionIdsRef.current.add(m.id);
        }
        const docVisibleAndFocused =
          typeof document !== "undefined" &&
          document.visibilityState === "visible" &&
          typeof document.hasFocus === "function" &&
          document.hasFocus();
        for (const m of newlyArrived) {
          if (openChannelIdRef.current === m.channel_id && docVisibleAndFocused) {
            continue;
          }
          if (notifiedMentionMessageIdsRef.current.has(m.message_id)) {
            continue;
          }
          notifiedMentionMessageIdsRef.current.add(m.message_id);
          if (notifiedMentionMessageIdsRef.current.size > 256) {
            notifiedMentionMessageIdsRef.current.clear();
            notifiedMentionMessageIdsRef.current.add(m.message_id);
          }
          void dispatchDesktopNotification({
            kind: "channel_mention",
            title: `${m.author_label || "Someone"} mentioned you in #${m.channel_name}`,
            body: m.excerpt,
            ...(notificationScope ? { scope: notificationScope } : {}),
          }).catch(() => {});
        }
      },
      onWorkspaceSync: applyWorkspaceSync,
      onMemberConnections: applyMemberConnections,
      onMcpServerClients: applyGuildMcpServerClients,
      onProfiles: applyWorkProfiles,
      onAdminProfiles: applyAdminProfiles,
      onAdminIntegrations: applyAdminIntegrations,
      onAdminCompliance: applyAdminCompliance,
      onAdminLLMConfig: applyAdminLLMConfig,
      onAdminIdentity: applyAdminIdentity,
      onOrgEvent: applyOrgEvent,
      onChatTree: (tree) => live().applyChatTree(tree),
      onArchivedThreadList: (next, meta) => {
        setAddressedChatId(openChatIdRef.current);
        applyArchivedChatList(next, meta);
      },
      onContextUsage: applyContextUsage,
      onProjectList: (next, archived) => {
        projectsStore.set(next);
        archivedProjectsStore.set(archived);
      },
      onThreadList: (nextChats, meta) => {
        const open = openChatIdRef.current;
        setAddressedChatId(open);
        const rows = live().pushedRows(nextChats);
        applyChatList(rows, meta);
        // Feed unmasked server rows so routine deliveries to the open chat
        // still register as unread when the window is unfocused or minimized.
        notifyDesktop(desktopNotificationsRef.current.onThreadList(nextChats));
        traceEvent("thread.list", {
          chats: rows.length,
          open: open ?? "-",
          openGenerating: rows.find((c) => c.id === open)?.generating ?? "absent",
          sending: [...outgoingRef.current.values()].some((c) => c.running && (c.chatId ?? c.originChatId) === open),
        });
      },
      // One row changed in place: it replaces its own entry, read through
      // the same masks as a whole list.
      onChatRow: (chat) => {
        applyChatRow(live().pushedRows([chat])[0]!);
        notifyDesktop(desktopNotificationsRef.current.onChatRow(chat));
      },
      onChatDeleted: (chatId) => {
        removeChatRow(chatId);
        live().onChatDeleted?.(chatId);
      },
      // A chat_status frame moves the spinner and the unread dot of every
      // chat but the open one. The open chat's turn belongs to its sequenced
      // ThreadState: the frame carries no seq, so it never retires a pending
      // send (that would drop `busy` before the state saying the turn is live
      // arrives) and never overrides a newer state's flag.
      onChatStatus: ({ chat_id, generating }) => {
        notifyDesktop(desktopNotificationsRef.current.onChatStatus(chat_id, generating));
        if (chat_id === openChatIdRef.current) return;
        chatStatusStore.update((prev) => ({
          ...prev,
          [chat_id]: statusAfterGenerating(prev[chat_id], generating, false),
        }));
      },
      onThreadState: (state) => live().applyHistory(state),
      onSubagentTree: (cid, nodes) => {
        // Every chat id updates the cache: the open thread reads its entry,
        // and a later switch reuses the tree without a fresh sync.
        setSubagentTree(cid, nodes);
      },
      onThreadEvents: (cid, seq, events) => {
        // Incremental durable-log fan-out: the same rows a refresh replays,
        // applied live. Settles optimistic sends exactly like applyHistory.
        store.mutate((r) => r.applyThreadEvents(cid, seq, events));
        live().settleEchoes(cid, events);
        // Recent-activity sort key: a background chat's durable rows move its
        // sidebar row (Recents / its project fold-out) forward between list
        // refreshes. Newer-only — a replayed or stale batch must not regress
        // the stamp the thread-state lane already advanced.
        const activity = events[events.length - 1]?.created_at;
        if (activity !== undefined) bumpChatActivity(cid, activity);
      },
      onSync: (cid, phase) => {
        traceEvent("thread.sync", { chat: cid, phase, open: cid === openChatIdRef.current });
        if (phase === "begin") {
          syncingChatsRef.current.set(cid, (syncingChatsRef.current.get(cid) ?? 0) + 1);
          syncedAppliedRef.current.delete(cid);
          syncedReadRef.current.delete(cid);
        } else {
          const depth = (syncingChatsRef.current.get(cid) ?? 1) - 1;
          if (depth > 0) syncingChatsRef.current.set(cid, depth);
          else syncingChatsRef.current.delete(cid);
          // Every open and reconnect re-asserts the marker: the event-id
          // guard only throttles live frames, so a mark the server lost (or
          // a reopen with no new events) still gets written.
          const applied = syncedAppliedRef.current.delete(cid);
          const alreadyRead = syncedReadRef.current.delete(cid);
          if (applied && !alreadyRead && cid === openChatIdRef.current && isVisible()) live().sendRead(cid);
        }
      },
      // Content is replaced by sequenced ThreadState at turn boundaries;
      // within a live turn the cheap frames render the stream (deltas, tool
      // status) through the reducer's frame merge.
      onFrame: (frame) => {
        if (frame.event.type === "approval_requested") {
          notifyDesktop(desktopNotificationsRef.current.onApprovalRequested(frame.chat_id));
        } else if (frame.event.type === "approval_resolved") {
          desktopNotificationsRef.current.onApprovalResolved(frame.chat_id);
        }
        if (frame.chat_id === openChatIdRef.current) {
          store.mutate((r) => r.applyFrame(frame.event));
          if (frame.event.type === "error") {
            toast.error(frame.event.message?.trim() || "Model error", { id: "model-error" });
          }
        }
      },
      onError: (message) => {
        traceEvent("socket.error_frame", { message: message.slice(0, 160) });
        if (message === "no such chat" && openChatIdRef.current) {
          // The open chat no longer exists (stale deep link, chat deleted
          // elsewhere, server store reset): drop into a fresh chat instead
          // of showing an error the user cannot act on.
          recoverMissingChatRef.current();
        } else {
          // A cold load waiting on this chat gives up: the skeleton derives
          // from the pending navigation, so cancelling it lowers it.
          const route = openChatIdRef.current;
          if (route !== null) live().cancelPending(route);
          // One toast per connection problem: the socket retries every few
          // seconds, and identical stacked toasts read as spam.
          toast.error(message, { id: "member-socket" });
        }
      },
      onDisplaced: () => toast.error("This chat connection was replaced"),
      onAuthRequired: () => live().signOut(),
      getOpenChatId: () => openChatIdRef.current,
      getOpenChannelId: () => openChannelIdRef.current,
      isChatSynced: (cid) => store.isChatSynced(cid),
      getOpenActivityList: () => activityListQuery(agentsRouteRef.current, roleRef.current),
      getOpenActivityChatId: () => (agentsRouteRef.current?.view === "chat" ? agentsRouteRef.current.chatId : null),
      getOpenRunId: () =>
        agentsRouteRef.current?.view === "run"
          ? agentsRouteRef.current.runId
          : agentsRouteRef.current?.view === "trace"
            ? agentsRouteRef.current.traceId
            : null,
    });
    socketRef.current = connection;
    registerSocketResync(connection.resync);
    const tracker = desktopNotificationsRef.current;
    return () => {
      if (socketRef.current === connection) socketRef.current = null;
      hasConnectedOnceRef.current = false;
      mentionsInitializedRef.current = false;
      seenMentionIdsRef.current.clear();
      notifiedMentionMessageIdsRef.current.clear();
      tracker.reset();
      connection.stop();
    };
    // One socket per mount: the handlers read the latest callbacks through
    // `latest`, and the refs and the thread store live as long as the view.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // Coming back to the window reads the open chat: the read was withheld
  // while the window had no focus, so its dot clears now, and a turn that
  // ends while the member looks elsewhere still pushes to their phone.
  // On desktop, regaining focus also clears any active taskbar/Dock pulse.
  useEffect(() => {
    if (typeof window === "undefined" || typeof document === "undefined") return;
    const uninstallAudioUnlock = HAS_SHELL ? installDesktopAudioUnlock() : () => {};
    const onAttention = () => {
      if (!isVisible()) return;
      clearDesktopAttention();
      const cid = openChatIdRef.current;
      if (cid === null) return;
      live().sendRead(cid);
    };
    window.addEventListener("focus", onAttention);
    document.addEventListener("visibilitychange", onAttention);
    return () => {
      uninstallAudioUnlock();
      window.removeEventListener("focus", onAttention);
      document.removeEventListener("visibilitychange", onAttention);
    };
    // The handler reads refs and `latest`; it is registered once.
  }, []);

  // Keep the currently addressed chat retained if newer chats push it past the sidebar head.
  const openChatId = openChatIdRef.current;
  useEffect(() => {
    setAddressedChatId(openChatId);
  }, [openChatId]);
  useEffect(() => () => setAddressedChatId(null), []);

  // Re-subscribe Activity views on route/role transitions without touching the open chat.
  useEffect(() => {
    if (agentsRoute !== null) socketRef.current?.resync();
  }, [agentsRoute, role]);

  // Re-subscribe when opening, switching, or leaving channels.
  const prevChannelIdRef = useRef<string | null>(openChannelId);
  useEffect(() => {
    if (prevChannelIdRef.current !== openChannelId) {
      prevChannelIdRef.current = openChannelId;
      socketRef.current?.resync();
    }
  }, [openChannelId]);

  return { socketRef, syncingChatsRef };
}
