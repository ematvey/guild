// Reactive store for the member's visible Spaces and live `space_event`
// notifications pushed over the member WebSocket. Automatically resets on
// session sign-out via `createStore`.

import type { SpaceSummary } from "@guild/wire/rest";
import { createStore } from "../../lib/store";

export interface SpacesState {
  spaces: SpaceSummary[];
  ready: boolean;
  canCreate: boolean;
}

interface SpaceEventVersions {
  global: number;
  bySpace: Record<string, number>;
}

const INITIAL_SPACES: SpacesState = {
  spaces: [],
  ready: false,
  canCreate: false,
};

const INITIAL_VERSIONS: SpaceEventVersions = {
  global: 0,
  bySpace: {},
};

const spacesStore = createStore<SpacesState>(INITIAL_SPACES);
const versionsStore = createStore<SpaceEventVersions>(INITIAL_VERSIONS);

/** Replaces the visible Spaces list (called on the `space_list` frame). */
export function applySpaceList(spaces: SpaceSummary[], canCreate?: boolean): void {
  spacesStore.update((prev) => ({
    spaces: Array.isArray(spaces) ? spaces : [],
    ready: true,
    canCreate: typeof canCreate === "boolean" ? canCreate : prev.canCreate,
  }));
}

/** Updates whether the current member is permitted to create new spaces (HTTP fallback seed). */
export function setCanCreateSpaces(canCreate: boolean): void {
  spacesStore.update((prev) => (prev.canCreate === canCreate ? prev : { ...prev, canCreate }));
}

/** Records an incremental `space_event` frame so open views refresh live without polling. */
export function applySpaceEvent(event: {
  space_id: string;
  kind: string;
  document_id?: string;
  status?: string;
}): void {
  versionsStore.update((prev) => {
    const nextGlobal = prev.global + 1;
    if (!event.space_id) {
      return { global: nextGlobal, bySpace: prev.bySpace };
    }
    return {
      global: nextGlobal,
      bySpace: {
        ...prev.bySpace,
        [event.space_id]: (prev.bySpace[event.space_id] ?? 0) + 1,
      },
    };
  });

  if (event.kind === "space_deleted" && event.space_id) {
    spacesStore.update((prev) => {
      if (!prev.spaces.some((space) => space.id === event.space_id)) return prev;
      return {
        ...prev,
        spaces: prev.spaces.filter((space) => space.id !== event.space_id),
      };
    });
  }
}

/** Subscribes to the member's Spaces list, readiness flag, and creation permission. */
export function useSpaces(): { spaces: SpaceSummary[]; ready: boolean; canCreate: boolean } {
  return spacesStore.use();
}

/**
 * Returns a monotonically increasing version counter that increments whenever a
 * matching `space_event` arrives. Pass a `spaceId` to react only to events
 * for that Space, or omit it to react to all Space/org-settings events.
 */
export function useSpaceEventVersion(spaceId?: string | null): number {
  return versionsStore.use((state) => (spaceId ? (state.bySpace[spaceId] ?? 0) : state.global));
}
