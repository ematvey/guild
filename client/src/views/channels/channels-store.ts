// Reactive store for Channels list, per-channel top-level message streams, and
// per-thread reply streams, hydrated from member WebSocket frames
// (`channel_list`, `channel_state`, `channel_messages`) and optimistic local
// actions. Resets on sign-out via `createStore`.

import type { ChannelMessage, ChannelSummary } from "../../lib/api/channels";
import { registerSessionReset } from "../../lib/session-reset";
import { createStore } from "../../lib/store";

export interface ChannelStatePayload {
  channel: ChannelSummary;
  messages: ChannelMessage[];
  has_more: boolean;
}

export interface ChannelMessagesPayload {
  channel_id: string;
  messages: ChannelMessage[];
}

export interface ChannelsStoreState {
  /** Null until the first `channel_list` frame or REST load arrives. */
  channels: ChannelSummary[] | null;
  messagesByChannel: Record<string, ChannelMessage[]>;
  hasMoreByChannel: Record<string, boolean>;
  loadedByChannel: Record<string, boolean>;
  repliesByRoot: Record<string, ChannelMessage[]>;
  hasMoreRepliesByRoot: Record<string, boolean>;
  loadedRepliesByRoot: Record<string, boolean>;
}

const INITIAL_STATE: ChannelsStoreState = {
  channels: null,
  messagesByChannel: {},
  hasMoreByChannel: {},
  loadedByChannel: {},
  repliesByRoot: {},
  hasMoreRepliesByRoot: {},
  loadedRepliesByRoot: {},
};

const EMPTY_MESSAGES: ChannelMessage[] = [];
const OPTIMISTIC_STALE_MS = 30_000;
const OPTIMISTIC_MATCH_WINDOW_MS = 60_000;

export const channelsStore = createStore<ChannelsStoreState>(INITIAL_STATE);

/** Channel currently open and attended by the viewer (messages in it do not bump unread). */
let activeChannelId: string | null = null;
/** Signed-in viewer's user ID (own messages never bump unread). */
let viewerUserId: string | null = null;
/** Highest locally-read message seq per channel so out-of-order `channel_list` frames cannot re-light unread badges. */
let localReadSeqByChannel: Record<string, number> = {};

registerSessionReset(() => {
  activeChannelId = null;
  viewerUserId = null;
  localReadSeqByChannel = {};
});

/** Marks which channel is currently open and actively viewed (null when hidden, blurred, or on another surface). */
export function setActiveChannelId(channelId: string | null): void {
  activeChannelId = channelId;
}

/** Records the signed-in viewer's user ID so their own echoed messages do not bump unread counts. */
export function setChannelsViewerUserId(userId: string | null): void {
  viewerUserId = userId;
}

function isFreshOptimisticMessage(msg: ChannelMessage, nowMs: number): boolean {
  if (msg.seq > 0) return false;
  const ts = Date.parse(msg.created_at);
  if (!Number.isFinite(ts)) return false;
  return nowMs - ts <= OPTIMISTIC_STALE_MS;
}

function optimisticMatchesConfirmed(optimistic: ChannelMessage, confirmed: ChannelMessage): boolean {
  if (optimistic.seq > 0 || confirmed.seq <= 0) return false;
  if (optimistic.id === confirmed.id) return true;
  if ((optimistic.author_user_id ?? null) !== (confirmed.author_user_id ?? null)) return false;
  if (optimistic.body !== confirmed.body) return false;
  if ((optimistic.parent_message_id ?? null) !== (confirmed.parent_message_id ?? null)) return false;
  const optTs = Date.parse(optimistic.created_at);
  const confTs = Date.parse(confirmed.created_at);
  if (Number.isFinite(optTs) && Number.isFinite(confTs)) {
    return Math.abs(confTs - optTs) <= OPTIMISTIC_MATCH_WINDOW_MS;
  }
  return true;
}

/** Deduplicates messages by `id` and confirmed positive `seq`, dropping matching
 *  pending optimistic messages when a confirmed message arrives, and keeping
 *  ascending `seq` order. */
export function mergeChannelMessages(
  existing: readonly ChannelMessage[],
  incoming: readonly ChannelMessage[],
): ChannelMessage[] {
  const byId = new Map<string, ChannelMessage>();
  const seqToId = new Map<number, string>();
  const existingConfirmedIds = new Set<string>();
  const existingConfirmedSeqs = new Set<number>();

  const put = (msg: ChannelMessage) => {
    if (msg.seq > 0) {
      const priorId = seqToId.get(msg.seq);
      if (priorId !== undefined && priorId !== msg.id) {
        byId.delete(priorId);
      }
      seqToId.set(msg.seq, msg.id);
    }
    byId.set(msg.id, msg);
  };

  for (const msg of existing) {
    put(msg);
    if (msg.seq > 0) {
      existingConfirmedIds.add(msg.id);
      existingConfirmedSeqs.add(msg.seq);
    }
  }

  for (const msg of incoming) {
    if (msg.seq > 0 && !existingConfirmedIds.has(msg.id) && !existingConfirmedSeqs.has(msg.seq)) {
      let matchedOptimisticId: string | null = null;
      for (const cand of byId.values()) {
        if (cand.seq <= 0 && optimisticMatchesConfirmed(cand, msg)) {
          matchedOptimisticId = cand.id;
          break;
        }
      }
      if (matchedOptimisticId !== null) {
        byId.delete(matchedOptimisticId);
      }
    }
    put(msg);
  }

  return [...byId.values()].sort((a, b) => {
    const aPending = a.seq <= 0;
    const bPending = b.seq <= 0;
    if (aPending !== bPending) return aPending ? 1 : -1;
    if (a.seq !== b.seq) return a.seq - b.seq;
    const t = a.created_at.localeCompare(b.created_at);
    return t !== 0 ? t : a.id.localeCompare(b.id);
  });
}

function upsertChannelInList(channels: ChannelSummary[] | null, incoming: ChannelSummary): ChannelSummary[] {
  if (channels === null) return [incoming];
  const idx = channels.findIndex((c) => c.id === incoming.id);
  if (idx === -1) return [...channels, incoming];
  const next = [...channels];
  next[idx] = incoming;
  return next;
}

function updateChannelLastActivity(
  channels: ChannelSummary[] | null,
  channelId: string,
  messages: readonly ChannelMessage[],
  unreadDelta = 0,
): ChannelSummary[] | null {
  if (channels === null || messages.length === 0) return channels;
  let maxSeq = 0;
  let maxTime = "";
  for (const m of messages) {
    if (m.seq > maxSeq) maxSeq = m.seq;
    if (m.created_at > maxTime) maxTime = m.created_at;
  }
  return channels.map((ch) =>
    ch.id === channelId
      ? {
          ...ch,
          last_seq: Math.max(ch.last_seq, maxSeq),
          unread_count: unreadDelta > 0 ? ch.unread_count + unreadDelta : ch.unread_count,
          last_message_at:
            !ch.last_message_at || (maxTime !== "" && maxTime > ch.last_message_at)
              ? maxTime || ch.last_message_at
              : ch.last_message_at,
        }
      : ch,
  );
}

/** Counts how many incoming confirmed replies are genuinely new compared to `existing`. */
function countNewConfirmedReplies(existing: readonly ChannelMessage[], incoming: readonly ChannelMessage[]): number {
  const existingIds = new Set(existing.map((m) => m.id));
  const existingSeqs = new Set(existing.filter((m) => m.seq > 0).map((m) => m.seq));
  let added = 0;
  for (const msg of incoming) {
    if (existingIds.has(msg.id)) continue;
    if (msg.seq > 0 && existingSeqs.has(msg.seq)) continue;
    existingIds.add(msg.id);
    if (msg.seq > 0) existingSeqs.add(msg.seq);
    added += 1;
  }
  return added;
}

/** Increments `reply_count` and advances `last_reply_at` on parent messages in `topLevel`. */
function bumpParentReplyStats(
  topLevel: readonly ChannelMessage[],
  deltas: ReadonlyMap<string, { added: number; lastReplyAt: string }>,
): ChannelMessage[] {
  if (deltas.size === 0 || topLevel.length === 0) return [...topLevel];
  let changed = false;
  const next = topLevel.map((msg) => {
    const delta = deltas.get(msg.id);
    if (!delta) return msg;
    const nextCount = (msg.reply_count ?? 0) + delta.added;
    const nextLastReplyAt =
      !msg.last_reply_at || (delta.lastReplyAt !== "" && delta.lastReplyAt > msg.last_reply_at)
        ? delta.lastReplyAt || msg.last_reply_at || null
        : msg.last_reply_at;
    if (nextCount === msg.reply_count && nextLastReplyAt === msg.last_reply_at) return msg;
    changed = true;
    return {
      ...msg,
      reply_count: nextCount,
      last_reply_at: nextLastReplyAt,
    };
  });
  return changed ? next : [...topLevel];
}

function sanitizeChannelUnread(ch: ChannelSummary): ChannelSummary {
  if (ch.unread_count <= 0) return ch;
  const hasLocalRead = Object.prototype.hasOwnProperty.call(localReadSeqByChannel, ch.id);
  if (ch.id === activeChannelId || (hasLocalRead && localReadSeqByChannel[ch.id] >= ch.last_seq)) {
    return { ...ch, unread_count: 0 };
  }
  return ch;
}

/** Applies a `channel_list` server frame. */
export function applyChannelList(channels: ChannelSummary[]): void {
  const nextChannels = channels.map(sanitizeChannelUnread);
  channelsStore.update((prev) => ({
    ...prev,
    channels: nextChannels,
  }));
}

/** Applies a `channel_state` server frame (initial sync or reconnect). */
export function applyChannelState(payload: ChannelStatePayload): void {
  const { channel, messages, has_more } = payload;
  const nowMs = Date.now();
  channelsStore.update((prev) => {
    const topLevelIncoming = messages.filter((m) => !m.parent_message_id);
    const repliesIncoming = messages.filter((m) => Boolean(m.parent_message_id));

    const existing = prev.messagesByChannel[channel.id] ?? EMPTY_MESSAGES;
    // Preserve only fresh local optimistic messages (seq <= 0, <= 30s old) not yet echoed.
    const confirmedIds = new Set(topLevelIncoming.map((m) => m.id));
    const pendingOptimistic = existing.filter((m) => isFreshOptimisticMessage(m, nowMs) && !confirmedIds.has(m.id));
    const merged = mergeChannelMessages(pendingOptimistic, topLevelIncoming);

    let nextRepliesByRoot = prev.repliesByRoot;
    if (repliesIncoming.length > 0) {
      nextRepliesByRoot = { ...prev.repliesByRoot };
      const grouped = new Map<string, ChannelMessage[]>();
      for (const reply of repliesIncoming) {
        const parentId = reply.parent_message_id!;
        const list = grouped.get(parentId) ?? [];
        list.push(reply);
        grouped.set(parentId, list);
      }
      for (const [parentId, list] of grouped) {
        const prevReplies = (nextRepliesByRoot[parentId] ?? EMPTY_MESSAGES).filter(
          (m) => m.seq > 0 || isFreshOptimisticMessage(m, nowMs),
        );
        nextRepliesByRoot[parentId] = mergeChannelMessages(prevReplies, list);
      }
    }

    let nextLoadedRepliesByRoot = prev.loadedRepliesByRoot;
    for (const msg of topLevelIncoming) {
      if (prev.loadedRepliesByRoot[msg.id] && (msg.reply_count ?? 0) > (nextRepliesByRoot[msg.id]?.length ?? 0)) {
        if (nextLoadedRepliesByRoot === prev.loadedRepliesByRoot) {
          nextLoadedRepliesByRoot = { ...prev.loadedRepliesByRoot };
        }
        nextLoadedRepliesByRoot[msg.id] = false;
      }
    }

    return {
      ...prev,
      channels: upsertChannelInList(prev.channels, sanitizeChannelUnread(channel)),
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channel.id]: merged,
      },
      hasMoreByChannel: {
        ...prev.hasMoreByChannel,
        [channel.id]: Boolean(has_more),
      },
      loadedByChannel: {
        ...prev.loadedByChannel,
        [channel.id]: true,
      },
      repliesByRoot: nextRepliesByRoot,
      loadedRepliesByRoot: nextLoadedRepliesByRoot,
    };
  });
}

export interface ApplyChannelMessagesOptions {
  activeChannelId?: string | null;
  viewerUserId?: string | null;
}

/** Applies a live `channel_messages` server frame, separating top-level messages from thread replies. */
export function applyChannelMessages(payload: ChannelMessagesPayload, options?: ApplyChannelMessagesOptions): void {
  const { channel_id, messages } = payload;
  if (messages.length === 0) return;
  const effectiveActiveId = options?.activeChannelId !== undefined ? options.activeChannelId : activeChannelId;
  const effectiveViewerId = options?.viewerUserId !== undefined ? options.viewerUserId : viewerUserId;
  const isActive = effectiveActiveId === channel_id;

  channelsStore.update((prev) => {
    const topLevelIncoming: ChannelMessage[] = [];
    const repliesByParent = new Map<string, ChannelMessage[]>();

    for (const msg of messages) {
      if (msg.parent_message_id) {
        const list = repliesByParent.get(msg.parent_message_id) ?? [];
        list.push(msg);
        repliesByParent.set(msg.parent_message_id, list);
      } else {
        topLevelIncoming.push(msg);
      }
    }

    const existingTop = prev.messagesByChannel[channel_id] ?? EMPTY_MESSAGES;
    const channelSummary = prev.channels?.find((c) => c.id === channel_id) ?? null;

    let unreadDelta = 0;
    if (!isActive && channelSummary !== null) {
      const existingConfirmedIds = new Set<string>();
      const existingConfirmedSeqs = new Set<number>();
      for (const m of existingTop) {
        if (m.seq > 0) {
          existingConfirmedIds.add(m.id);
          existingConfirmedSeqs.add(m.seq);
        }
      }
      for (const parentId of repliesByParent.keys()) {
        for (const r of prev.repliesByRoot[parentId] ?? EMPTY_MESSAGES) {
          if (r.seq > 0) {
            existingConfirmedIds.add(r.id);
            existingConfirmedSeqs.add(r.seq);
          }
        }
      }
      const countedSeqs = new Set<number>();
      for (const m of messages) {
        if (m.seq <= 0) continue;
        if (m.seq <= channelSummary.last_seq) continue;
        if (existingConfirmedIds.has(m.id) || existingConfirmedSeqs.has(m.seq)) continue;
        if (countedSeqs.has(m.seq)) continue;
        if (effectiveViewerId && m.author_user_id === effectiveViewerId) continue;
        countedSeqs.add(m.seq);
        unreadDelta += 1;
      }
    }

    let nextTop = topLevelIncoming.length > 0 ? mergeChannelMessages(existingTop, topLevelIncoming) : existingTop;

    let nextRepliesByRoot = prev.repliesByRoot;
    if (repliesByParent.size > 0) {
      nextRepliesByRoot = { ...prev.repliesByRoot };
      const parentDeltas = new Map<string, { added: number; lastReplyAt: string }>();

      for (const [parentId, incomingReplies] of repliesByParent) {
        const existingReplies = nextRepliesByRoot[parentId] ?? EMPTY_MESSAGES;
        const added = countNewConfirmedReplies(existingReplies, incomingReplies);
        nextRepliesByRoot[parentId] = mergeChannelMessages(existingReplies, incomingReplies);

        let lastReplyAt = "";
        for (const r of incomingReplies) {
          if (r.created_at > lastReplyAt) lastReplyAt = r.created_at;
        }
        if (added > 0 || lastReplyAt !== "") {
          parentDeltas.set(parentId, { added, lastReplyAt });
        }
      }

      if (parentDeltas.size > 0) {
        nextTop = bumpParentReplyStats(nextTop, parentDeltas);
      }
    }

    const channels = updateChannelLastActivity(prev.channels, channel_id, messages, unreadDelta);
    return {
      ...prev,
      channels,
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channel_id]: nextTop,
      },
      repliesByRoot: nextRepliesByRoot,
    };
  });
}

/** Prepends an older page of top-level messages loaded via REST pagination. */
export function prependChannelMessages(channelId: string, older: ChannelMessage[], hasMore: boolean): void {
  const topLevelOlder = older.filter((m) => !m.parent_message_id);
  channelsStore.update((prev) => {
    const existing = prev.messagesByChannel[channelId] ?? EMPTY_MESSAGES;
    return {
      ...prev,
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channelId]: mergeChannelMessages(topLevelOlder, existing),
      },
      hasMoreByChannel: {
        ...prev.hasMoreByChannel,
        [channelId]: hasMore,
      },
      loadedByChannel: {
        ...prev.loadedByChannel,
        [channelId]: true,
      },
    };
  });
}

/** Adds an optimistic top-level message (`seq: 0`) before the POST request settles. */
export function addOptimisticChannelMessage(channelId: string, msg: ChannelMessage): void {
  if (msg.parent_message_id) {
    addOptimisticThreadReply(msg.parent_message_id, msg);
    return;
  }
  channelsStore.update((prev) => {
    const existing = prev.messagesByChannel[channelId] ?? EMPTY_MESSAGES;
    return {
      ...prev,
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channelId]: mergeChannelMessages(existing, [msg]),
      },
    };
  });
}

/** Replaces an optimistic message with the server-confirmed message. */
export function settleOptimisticChannelMessage(channelId: string, tempId: string, confirmed: ChannelMessage): void {
  if (confirmed.parent_message_id) {
    settleOptimisticThreadReply(channelId, confirmed.parent_message_id, tempId, confirmed);
    return;
  }
  channelsStore.update((prev) => {
    const existing = (prev.messagesByChannel[channelId] ?? EMPTY_MESSAGES).filter((m) => m.id !== tempId);
    const merged = mergeChannelMessages(existing, [confirmed]);
    const channels = updateChannelLastActivity(prev.channels, channelId, [confirmed]);
    return {
      ...prev,
      channels,
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channelId]: merged,
      },
    };
  });
}

/** Removes a failed optimistic message. */
export function removeOptimisticChannelMessage(channelId: string, tempId: string): void {
  channelsStore.update((prev) => {
    const existing = prev.messagesByChannel[channelId];
    if (!existing) return prev;
    return {
      ...prev,
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channelId]: existing.filter((m) => m.id !== tempId),
      },
    };
  });
}

/** Stores a loaded page of thread replies for `rootId` (initial/latest refresh or older page). */
export function applyChannelThreadReplies(
  rootId: string,
  replies: ChannelMessage[],
  hasMore: boolean,
  mode: "latest" | "older" = "latest",
): void {
  channelsStore.update((prev) => {
    const existing = prev.repliesByRoot[rootId] ?? EMPTY_MESSAGES;
    let nextReplies: ChannelMessage[];
    let nextHasMore = Boolean(hasMore);
    if (mode === "older") {
      nextReplies = mergeChannelMessages(replies, existing);
    } else {
      let minIncomingSeq = Infinity;
      for (const m of replies) {
        if (m.seq > 0 && m.seq < minIncomingSeq) minIncomingSeq = m.seq;
      }
      let maxExistingSeq = 0;
      let minExistingSeq = Infinity;
      for (const m of existing) {
        if (m.seq > 0) {
          if (m.seq > maxExistingSeq) maxExistingSeq = m.seq;
          if (m.seq < minExistingSeq) minExistingSeq = m.seq;
        }
      }
      const hasGap =
        hasMore &&
        minIncomingSeq !== Infinity &&
        maxExistingSeq > 0 &&
        maxExistingSeq < minIncomingSeq;
      if (hasGap) {
        // More than one page arrived while unsubscribed/disconnected: drop stale
        // pre-gap confirmed replies so pagination stays contiguous from minIncomingSeq.
        const keep = existing.filter((m) => m.seq <= 0 || m.seq >= minIncomingSeq);
        nextReplies = mergeChannelMessages(replies, keep);
      } else {
        nextReplies = mergeChannelMessages(replies, existing);
        if (minExistingSeq < minIncomingSeq && prev.hasMoreRepliesByRoot[rootId] !== undefined) {
          nextHasMore = Boolean(prev.hasMoreRepliesByRoot[rootId]) && Boolean(hasMore);
        }
      }
    }
    return {
      ...prev,
      repliesByRoot: {
        ...prev.repliesByRoot,
        [rootId]: nextReplies,
      },
      hasMoreRepliesByRoot: {
        ...prev.hasMoreRepliesByRoot,
        [rootId]: nextHasMore,
      },
      loadedRepliesByRoot: {
        ...prev.loadedRepliesByRoot,
        [rootId]: true,
      },
    };
  });
}

/** Adds an optimistic reply (`seq: 0`) to a thread before POST settles. */
export function addOptimisticThreadReply(rootId: string, msg: ChannelMessage): void {
  channelsStore.update((prev) => {
    const existing = prev.repliesByRoot[rootId] ?? EMPTY_MESSAGES;
    return {
      ...prev,
      repliesByRoot: {
        ...prev.repliesByRoot,
        [rootId]: mergeChannelMessages(existing, [msg]),
      },
    };
  });
}

/** Replaces an optimistic thread reply with the confirmed message and updates parent reply stats. */
export function settleOptimisticThreadReply(
  channelId: string,
  rootId: string,
  tempId: string,
  confirmed: ChannelMessage,
): void {
  channelsStore.update((prev) => {
    const existingWithoutTemp = (prev.repliesByRoot[rootId] ?? EMPTY_MESSAGES).filter((m) => m.id !== tempId);
    const added = countNewConfirmedReplies(existingWithoutTemp, [confirmed]);
    const mergedReplies = mergeChannelMessages(existingWithoutTemp, [confirmed]);

    const existingTop = prev.messagesByChannel[channelId] ?? EMPTY_MESSAGES;
    const parentDeltas = new Map<string, { added: number; lastReplyAt: string }>([
      [rootId, { added, lastReplyAt: confirmed.created_at }],
    ]);
    const nextTop = bumpParentReplyStats(existingTop, parentDeltas);
    const channels = updateChannelLastActivity(prev.channels, channelId, [confirmed]);

    return {
      ...prev,
      channels,
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channelId]: nextTop,
      },
      repliesByRoot: {
        ...prev.repliesByRoot,
        [rootId]: mergedReplies,
      },
    };
  });
}

/** Removes a failed optimistic thread reply. */
export function removeOptimisticThreadReply(rootId: string, tempId: string): void {
  channelsStore.update((prev) => {
    const existing = prev.repliesByRoot[rootId];
    if (!existing) return prev;
    return {
      ...prev,
      repliesByRoot: {
        ...prev.repliesByRoot,
        [rootId]: existing.filter((m) => m.id !== tempId),
      },
    };
  });
}

/** Upserts a channel summary locally (e.g. after create or patch). */
export function upsertChannelSummary(channel: ChannelSummary): void {
  channelsStore.update((prev) => ({
    ...prev,
    channels: upsertChannelInList(prev.channels, channel),
  }));
}

/** Removes a deleted channel locally. */
export function removeChannelSummary(channelId: string): void {
  delete localReadSeqByChannel[channelId];
  channelsStore.update((prev) => {
    const removedMessages = prev.messagesByChannel[channelId] ?? EMPTY_MESSAGES;
    const nextMessages = { ...prev.messagesByChannel };
    const nextHasMore = { ...prev.hasMoreByChannel };
    const nextLoaded = { ...prev.loadedByChannel };
    const nextReplies = { ...prev.repliesByRoot };
    const nextHasMoreReplies = { ...prev.hasMoreRepliesByRoot };
    const nextLoadedReplies = { ...prev.loadedRepliesByRoot };
    delete nextMessages[channelId];
    delete nextHasMore[channelId];
    delete nextLoaded[channelId];
    for (const msg of removedMessages) {
      delete nextReplies[msg.id];
      delete nextHasMoreReplies[msg.id];
      delete nextLoadedReplies[msg.id];
    }
    return {
      channels: prev.channels ? prev.channels.filter((c) => c.id !== channelId) : null,
      messagesByChannel: nextMessages,
      hasMoreByChannel: nextHasMore,
      loadedByChannel: nextLoaded,
      repliesByRoot: nextReplies,
      hasMoreRepliesByRoot: nextHasMoreReplies,
      loadedRepliesByRoot: nextLoadedReplies,
    };
  });
}

/** Clears unread count locally once a read cursor has been sent. */
export function markChannelReadLocal(channelId: string, seq?: number): void {
  const currentChannel = channelsStore.get().channels?.find((c) => c.id === channelId);
  const effectiveSeq = seq ?? currentChannel?.last_seq ?? 0;
  localReadSeqByChannel[channelId] = Math.max(localReadSeqByChannel[channelId] ?? 0, effectiveSeq);
  channelsStore.update((prev) => {
    if (!prev.channels) return prev;
    let changed = false;
    const next = prev.channels.map((ch) => {
      if (ch.id === channelId && ch.unread_count > 0 && localReadSeqByChannel[channelId] >= ch.last_seq) {
        changed = true;
        return { ...ch, unread_count: 0 };
      }
      return ch;
    });
    return changed ? { ...prev, channels: next } : prev;
  });
}

/** Marks cached channel and thread-reply views stale so reconnects re-fetch without wiping rendered messages. */
export function invalidateChannelLoadFlags(): void {
  channelsStore.update((prev) => {
    if (Object.keys(prev.loadedByChannel).length === 0 && Object.keys(prev.loadedRepliesByRoot).length === 0) {
      return prev;
    }
    return {
      ...prev,
      loadedByChannel: {},
      loadedRepliesByRoot: {},
    };
  });
}

/** Resets all channel state (called on sign-out / workspace switch). */
export function resetChannelsStore(): void {
  activeChannelId = null;
  viewerUserId = null;
  localReadSeqByChannel = {};
  channelsStore.reset();
}

export function useChannelList(): ChannelSummary[] | null {
  return channelsStore.use((s) => s.channels);
}

export function useChannelMessages(channelId: string | null): {
  messages: ChannelMessage[];
  hasMore: boolean;
  loaded: boolean;
} {
  const state = channelsStore.use();
  if (!channelId) {
    return { messages: EMPTY_MESSAGES, hasMore: false, loaded: false };
  }
  return {
    messages: state.messagesByChannel[channelId] ?? EMPTY_MESSAGES,
    hasMore: Boolean(state.hasMoreByChannel[channelId]),
    loaded: Boolean(state.loadedByChannel[channelId]),
  };
}

export function useChannelThreadReplies(rootMessageId: string | null): {
  replies: ChannelMessage[];
  hasMore: boolean;
  loaded: boolean;
} {
  const state = channelsStore.use();
  if (!rootMessageId) {
    return { replies: EMPTY_MESSAGES, hasMore: false, loaded: false };
  }
  return {
    replies: state.repliesByRoot[rootMessageId] ?? EMPTY_MESSAGES,
    hasMore: Boolean(state.hasMoreRepliesByRoot[rootMessageId]),
    loaded: Boolean(state.loadedRepliesByRoot[rootMessageId]),
  };
}
