// Reactive store for Channels list and per-channel message streams, hydrated
// from member WebSocket frames (`channel_list`, `channel_state`,
// `channel_messages`) and optimistic local actions. Resets on sign-out via
// `createStore`.

import type { ChannelMessage, ChannelSummary } from "../../lib/api/channels";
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
}

const INITIAL_STATE: ChannelsStoreState = {
  channels: null,
  messagesByChannel: {},
  hasMoreByChannel: {},
  loadedByChannel: {},
};

const EMPTY_MESSAGES: ChannelMessage[] = [];

export const channelsStore = createStore<ChannelsStoreState>(INITIAL_STATE);

/** Deduplicates messages by `id` and confirmed positive `seq`, keeping ascending `seq` order. */
export function mergeChannelMessages(
  existing: readonly ChannelMessage[],
  incoming: readonly ChannelMessage[],
): ChannelMessage[] {
  const byId = new Map<string, ChannelMessage>();
  const seqToId = new Map<number, string>();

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

  for (const msg of existing) put(msg);
  for (const msg of incoming) put(msg);

  return [...byId.values()].sort((a, b) => {
    const aPending = a.seq <= 0;
    const bPending = b.seq <= 0;
    if (aPending !== bPending) return aPending ? 1 : -1;
    if (a.seq !== b.seq) return a.seq - b.seq;
    const t = a.created_at.localeCompare(b.created_at);
    return t !== 0 ? t : a.id.localeCompare(b.id);
  });
}

function upsertChannelInList(
  channels: ChannelSummary[] | null,
  incoming: ChannelSummary,
): ChannelSummary[] {
  if (channels === null) return [incoming];
  const idx = channels.findIndex((c) => c.id === incoming.id);
  if (idx === -1) return [...channels, incoming];
  const next = [...channels];
  next[idx] = incoming;
  return next;
}

/** Applies a `channel_list` server frame. */
export function applyChannelList(channels: ChannelSummary[]): void {
  channelsStore.update((prev) => ({
    ...prev,
    channels,
  }));
}

/** Applies a `channel_state` server frame (initial sync or reconnect). */
export function applyChannelState(payload: ChannelStatePayload): void {
  const { channel, messages, has_more } = payload;
  channelsStore.update((prev) => {
    const existing = prev.messagesByChannel[channel.id] ?? EMPTY_MESSAGES;
    // Preserve any local optimistic messages (seq <= 0) that have not yet been echoed.
    const confirmedIds = new Set(messages.map((m) => m.id));
    const pendingOptimistic = existing.filter((m) => m.seq <= 0 && !confirmedIds.has(m.id));
    const merged = mergeChannelMessages(pendingOptimistic, messages);
    return {
      channels: upsertChannelInList(prev.channels, channel),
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
    };
  });
}

/** Applies a live `channel_messages` server frame. */
export function applyChannelMessages(payload: ChannelMessagesPayload): void {
  const { channel_id, messages } = payload;
  if (messages.length === 0) return;
  channelsStore.update((prev) => {
    const existing = prev.messagesByChannel[channel_id] ?? EMPTY_MESSAGES;
    const merged = mergeChannelMessages(existing, messages);
    const newest = messages[messages.length - 1]!;
    const channels =
      prev.channels === null
        ? null
        : prev.channels.map((ch) =>
            ch.id === channel_id
              ? {
                  ...ch,
                  last_seq: Math.max(ch.last_seq, newest.seq),
                  last_message_at:
                    !ch.last_message_at || newest.created_at > ch.last_message_at
                      ? newest.created_at
                      : ch.last_message_at,
                }
              : ch,
          );
    return {
      ...prev,
      channels,
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channel_id]: merged,
      },
    };
  });
}

/** Prepends an older page of messages loaded via REST pagination. */
export function prependChannelMessages(
  channelId: string,
  older: ChannelMessage[],
  hasMore: boolean,
): void {
  channelsStore.update((prev) => {
    const existing = prev.messagesByChannel[channelId] ?? EMPTY_MESSAGES;
    return {
      ...prev,
      messagesByChannel: {
        ...prev.messagesByChannel,
        [channelId]: mergeChannelMessages(older, existing),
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

/** Adds an optimistic message (`seq: 0`) before the POST request settles. */
export function addOptimisticChannelMessage(channelId: string, msg: ChannelMessage): void {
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
export function settleOptimisticChannelMessage(
  channelId: string,
  tempId: string,
  confirmed: ChannelMessage,
): void {
  channelsStore.update((prev) => {
    const existing = (prev.messagesByChannel[channelId] ?? EMPTY_MESSAGES).filter((m) => m.id !== tempId);
    const merged = mergeChannelMessages(existing, [confirmed]);
    const channels =
      prev.channels === null
        ? null
        : prev.channels.map((ch) =>
            ch.id === channelId
              ? {
                  ...ch,
                  last_seq: Math.max(ch.last_seq, confirmed.seq),
                  last_message_at:
                    !ch.last_message_at || confirmed.created_at > ch.last_message_at
                      ? confirmed.created_at
                      : ch.last_message_at,
                }
              : ch,
          );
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

/** Upserts a channel summary locally (e.g. after create or patch). */
export function upsertChannelSummary(channel: ChannelSummary): void {
  channelsStore.update((prev) => ({
    ...prev,
    channels: upsertChannelInList(prev.channels, channel),
  }));
}

/** Removes a deleted channel locally. */
export function removeChannelSummary(channelId: string): void {
  channelsStore.update((prev) => {
    const nextMessages = { ...prev.messagesByChannel };
    const nextHasMore = { ...prev.hasMoreByChannel };
    const nextLoaded = { ...prev.loadedByChannel };
    delete nextMessages[channelId];
    delete nextHasMore[channelId];
    delete nextLoaded[channelId];
    return {
      channels: prev.channels ? prev.channels.filter((c) => c.id !== channelId) : null,
      messagesByChannel: nextMessages,
      hasMoreByChannel: nextHasMore,
      loadedByChannel: nextLoaded,
    };
  });
}

/** Clears unread count locally once a read cursor has been sent. */
export function markChannelReadLocal(channelId: string, seq: number): void {
  channelsStore.update((prev) => {
    if (!prev.channels) return prev;
    let changed = false;
    const next = prev.channels.map((ch) => {
      if (ch.id === channelId && ch.unread_count > 0 && seq >= ch.last_seq) {
        changed = true;
        return { ...ch, unread_count: 0 };
      }
      return ch;
    });
    return changed ? { ...prev, channels: next } : prev;
  });
}

/** Resets all channel state (called on sign-out / workspace switch). */
export function resetChannelsStore(): void {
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
