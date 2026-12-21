// Reactive store for the member's visible Spaces and live `space_event`
// notifications pushed over the member WebSocket. Automatically resets on
// session sign-out via `createStore`.

import type { SpaceSummary } from "@guild/wire/rest";
import type { SpaceDocument, SpaceFolder } from "../../lib/api/spaces";
import { createStore } from "../../lib/store";

export interface SpacesState {
  spaces: SpaceSummary[];
  ready: boolean;
  canCreate: boolean;
}

export type SpaceEventKind =
  | "document_updated"
  | "document_deleted"
  | "folder_updated"
  | "settings_updated"
  | "space_deleted"
  | "space_updated";

export interface SpaceEventPayload {
  space_id: string;
  kind: SpaceEventKind | (string & {});
  document_id?: string;
  status?: string;
  space?: SpaceSummary;
  document?: Omit<SpaceDocument, "status"> & { status: string };
  folders?: SpaceFolder[];
  markdown?: string;
  settings?: unknown;
}

type SpaceEventListener = (event: SpaceEventPayload) => void;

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
const spaceEventListeners = new Set<SpaceEventListener>();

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

/** Subscribes directly to authoritative `space_event` frames without HTTP refetches. */
export function subscribeSpaceEvents(listener: SpaceEventListener): () => void {
  spaceEventListeners.add(listener);
  return () => {
    spaceEventListeners.delete(listener);
  };
}

/** Applies an authoritative `space_event` frame directly into local stores and notifies open views. */
export function applySpaceEvent(event: SpaceEventPayload): void {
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
  } else if (event.space) {
    const incomingSpace = event.space;
    const isProjectSpace = (incomingSpace as SpaceSummary & { kind?: string }).kind === "project";
    spacesStore.update((prev) => {
      const idx = prev.spaces.findIndex((space) => space.id === incomingSpace.id);
      if (idx >= 0) {
        const nextSpaces = [...prev.spaces];
        nextSpaces[idx] = { ...prev.spaces[idx], ...incomingSpace };
        return { ...prev, spaces: nextSpaces };
      }
      if (isProjectSpace) return prev;
      return { ...prev, spaces: [incomingSpace, ...prev.spaces] };
    });
  }

  for (const listener of spaceEventListeners) {
    listener(event);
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
