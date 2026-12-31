// Shared reactive store for unread `@mentions` across Channels, hydrated from
// member WebSocket `channel_mentions` frames and optional REST fallback.
// Guards in-flight requests with `sessionEpoch` and resets cleanly on sign-out.

import { listChannelMentions, type ChannelMentionItem } from "../../lib/api/channels";
import { registerSessionReset } from "../../lib/session-reset";
import { createStore } from "../../lib/store";

export interface InboxMentionsState {
  items: ChannelMentionItem[];
  loaded: boolean;
}

const INITIAL_STATE: InboxMentionsState = {
  items: [],
  loaded: false,
};

export const inboxMentionsStore = createStore<InboxMentionsState>(INITIAL_STATE);

let sessionEpoch = 0;
let mutationVersion = 0;
let mentionsFetchInFlight: Promise<void> | null = null;

/** Resets in-memory mentions state and invalidates any in-flight REST fetch. */
export function resetInboxMentionsStore(): void {
  sessionEpoch += 1;
  mutationVersion += 1;
  mentionsFetchInFlight = null;
  inboxMentionsStore.reset();
}

registerSessionReset(resetInboxMentionsStore);

/** Applies an authoritative `channel_mentions` server frame. */
export function applyInboxMentions(mentions: ChannelMentionItem[]): void {
  mutationVersion += 1;
  inboxMentionsStore.set({
    items: mentions,
    loaded: true,
  });
}

/** Triggers a deduplicated REST refresh guarded by `sessionEpoch` and `mutationVersion`. */
export function refreshInboxMentions(): void {
  if (mentionsFetchInFlight) return;
  const epoch = sessionEpoch;
  const startVersion = mutationVersion;
  const promise = listChannelMentions()
    .then((items) => {
      if (epoch !== sessionEpoch || startVersion !== mutationVersion) return;
      inboxMentionsStore.set({ items, loaded: true });
    })
    .catch(() => {
      if (epoch !== sessionEpoch || startVersion !== mutationVersion) return;
      inboxMentionsStore.update((prev) => ({ ...prev, loaded: true }));
    })
    .finally(() => {
      if (mentionsFetchInFlight === promise) {
        mentionsFetchInFlight = null;
      }
    });
  mentionsFetchInFlight = promise;
}

/** Optimistically removes one mention by ID when marked read locally. */
export function markInboxMentionReadLocal(id: string): void {
  mutationVersion += 1;
  inboxMentionsStore.update((prev) => {
    const next = prev.items.filter((m) => m.id !== id);
    if (next.length === prev.items.length) return prev;
    return { ...prev, items: next };
  });
}

/** Optimistically removes all mentions belonging to a channel when that channel is marked read. */
export function markChannelMentionsReadLocal(channelId: string): void {
  mutationVersion += 1;
  inboxMentionsStore.update((prev) => {
    const next = prev.items.filter((m) => m.channel_id !== channelId);
    if (next.length === prev.items.length) return prev;
    return { ...prev, items: next };
  });
}

/** Subscribes to the unread `@mentions` list and load flag. */
export function useInboxMentions(): InboxMentionsState {
  return inboxMentionsStore.use();
}

/** Subscribes to the count of unread `@mentions`. */
export function useUnreadMentionCount(): number {
  return inboxMentionsStore.use((s) => s.items.length);
}
