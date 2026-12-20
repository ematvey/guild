// Reactive store for the member's visible Libraries and live `library_event`
// notifications pushed over the member WebSocket. Automatically resets on
// session sign-out via `createStore`.

import type { LibrarySummary } from "@guild/wire/rest";
import { createStore } from "../../lib/store";

export interface LibrariesState {
  libraries: LibrarySummary[];
  ready: boolean;
  canCreate: boolean;
}

interface LibraryEventVersions {
  global: number;
  byLibrary: Record<string, number>;
}

const INITIAL_LIBRARIES: LibrariesState = {
  libraries: [],
  ready: false,
  canCreate: false,
};

const INITIAL_VERSIONS: LibraryEventVersions = {
  global: 0,
  byLibrary: {},
};

const librariesStore = createStore<LibrariesState>(INITIAL_LIBRARIES);
const versionsStore = createStore<LibraryEventVersions>(INITIAL_VERSIONS);

/** Replaces the visible Libraries list (called on the `library_list` frame). */
export function applyLibraryList(libraries: LibrarySummary[], canCreate?: boolean): void {
  librariesStore.update((prev) => ({
    libraries: Array.isArray(libraries) ? libraries : [],
    ready: true,
    canCreate: typeof canCreate === "boolean" ? canCreate : prev.canCreate,
  }));
}

/** Updates whether the current member is permitted to create new libraries (HTTP fallback seed). */
export function setCanCreateLibraries(canCreate: boolean): void {
  librariesStore.update((prev) => (prev.canCreate === canCreate ? prev : { ...prev, canCreate }));
}

/** Records an incremental `library_event` frame so open views refresh live without polling. */
export function applyLibraryEvent(event: {
  library_id: string;
  kind: string;
  document_id?: string;
  status?: string;
}): void {
  versionsStore.update((prev) => {
    const nextGlobal = prev.global + 1;
    if (!event.library_id) {
      return { global: nextGlobal, byLibrary: prev.byLibrary };
    }
    return {
      global: nextGlobal,
      byLibrary: {
        ...prev.byLibrary,
        [event.library_id]: (prev.byLibrary[event.library_id] ?? 0) + 1,
      },
    };
  });

  if (event.kind === "library_deleted" && event.library_id) {
    librariesStore.update((prev) => {
      if (!prev.libraries.some((lib) => lib.id === event.library_id)) return prev;
      return {
        ...prev,
        libraries: prev.libraries.filter((lib) => lib.id !== event.library_id),
      };
    });
  }
}

/** Subscribes to the member's Libraries list, readiness flag, and creation permission. */
export function useLibraries(): { libraries: LibrarySummary[]; ready: boolean; canCreate: boolean } {
  return librariesStore.use();
}

/**
 * Returns a monotonically increasing version counter that increments whenever a
 * matching `library_event` arrives. Pass a `libraryId` to react only to events
 * for that Library, or omit it to react to all Library/org-settings events.
 */
export function useLibraryEventVersion(libraryId?: string | null): number {
  return versionsStore.use((state) => (libraryId ? (state.byLibrary[libraryId] ?? 0) : state.global));
}
