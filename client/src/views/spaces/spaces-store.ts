// Reactive store for the member's visible Spaces and live `space_event`
// notifications pushed over the member WebSocket. Automatically resets on
// session sign-out via `createStore`.

import type {
  DocumentDetail,
  DocumentStatus,
  SpaceDetail,
  SpaceDocument,
  SpaceDocumentVersion,
  SpaceFolder,
  SpaceSummary,
} from "../../lib/api/spaces";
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

export type SpaceEventDocument = Omit<SpaceDocument, "status"> & { status: string };

export interface SpaceEventPayload {
  space_id: string;
  kind: SpaceEventKind | (string & {});
  document_id?: string;
  status?: string;
  space?: SpaceSummary;
  document?: SpaceEventDocument;
  version?: SpaceDocumentVersion;
  folders?: SpaceFolder[];
  documents?: SpaceEventDocument[];
  markdown?: string;
  settings?: unknown;
}

export type DocumentSaveState = "idle" | "dirty" | "saving_draft" | "draft_saved" | "publishing" | "conflict" | "error";

export interface DocumentDraftProtectionState {
  isEditMode: boolean;
  saveState: DocumentSaveState;
  hasUnpublishedDraft: boolean;
  draftInFlight: boolean;
  pendingDirty: boolean;
  contentDiffersFromSaved: boolean;
  titleDiffersFromSaved: boolean;
}

export interface HydratedDraftBaseline {
  expectedVersionNum: number;
  expectedUpdatedAt: string | undefined;
  isStale: boolean;
  conflictMessage: string | null;
}

/**
 * Resolves the optimistic-concurrency baseline when hydrating a document's
 * editor buffer from `DocumentDetail`. If an unpublished draft is based on an
 * older version than `document.current_version_num`, pins `expectedVersionNum`
 * to the draft's `base_version_num`, avoids adopting the newer published
 * `document.updated_at`, and flags the draft as stale so conflict resolution is
 * required before publishing.
 */
export function resolveHydratedDraftBaseline(
  detail: Pick<DocumentDetail, "document" | "versions" | "draft">,
): HydratedDraftBaseline {
  const { document, versions, draft } = detail;
  if (draft && draft.base_version_num > 0) {
    const savedBaseUpdatedAt = draft.base_updated_at?.trim() || undefined;
    if (draft.base_version_num < document.current_version_num) {
      const baseVersion = versions.find((v) => v.version_num === draft.base_version_num);
      return {
        expectedVersionNum: draft.base_version_num,
        expectedUpdatedAt: savedBaseUpdatedAt ?? baseVersion?.created_at,
        isStale: true,
        conflictMessage: `Another collaborator published newer changes (v${document.current_version_num}) since this draft was based on v${draft.base_version_num}.`,
      };
    }
    if (savedBaseUpdatedAt && document.updated_at && savedBaseUpdatedAt !== document.updated_at) {
      return {
        expectedVersionNum: draft.base_version_num,
        expectedUpdatedAt: savedBaseUpdatedAt,
        isStale: true,
        conflictMessage: `Another collaborator published newer changes to v${document.current_version_num} since this draft was saved.`,
      };
    }
    return {
      expectedVersionNum: draft.base_version_num,
      expectedUpdatedAt: savedBaseUpdatedAt ?? document.updated_at,
      isStale: false,
      conflictMessage: null,
    };
  }
  return {
    expectedVersionNum: document.current_version_num,
    expectedUpdatedAt: document.updated_at,
    isStale: false,
    conflictMessage: null,
  };
}

export interface SpaceEventNavigationRedirect {
  folderId: string | null;
  docId: null;
}

function sortSpaceDocuments(docs: SpaceDocument[]): SpaceDocument[] {
  return [...docs].sort((a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0) || a.title.localeCompare(b.title));
}

/** Upserts a version into a document's version list (replacing same id, sorted newest `version_num` first). */
export function upsertSpaceDocumentVersion(
  versions: SpaceDocumentVersion[],
  incoming: SpaceDocumentVersion,
): SpaceDocumentVersion[] {
  const exists = versions.some((v) => v.id === incoming.id);
  const next = exists ? versions.map((v) => (v.id === incoming.id ? incoming : v)) : [incoming, ...versions];
  return [...next].sort((a, b) => b.version_num - a.version_num);
}

/**
 * Returns true when local Markdown editor draft buffers must not be overwritten
 * by an incoming remote `document_updated` event (including autosaved unpublished drafts).
 */
export function shouldPreserveLocalDraftBuffer(state: DocumentDraftProtectionState): boolean {
  if (state.hasUnpublishedDraft) return true;
  if (
    state.saveState === "dirty" ||
    state.saveState === "saving_draft" ||
    state.saveState === "draft_saved" ||
    state.saveState === "publishing" ||
    state.saveState === "conflict"
  ) {
    return true;
  }
  return (
    state.isEditMode &&
    (state.draftInFlight ||
      state.pendingDirty ||
      state.saveState === "error" ||
      state.contentDiffersFromSaved ||
      state.titleDiffersFromSaved)
  );
}

/**
 * Returns true when a clean local editor/viewer baseline may advance to an
 * incoming `document_updated` revision. Returns false when a newer Markdown
 * revision omitted its inline body (for example >512 KiB), so the caller keeps
 * the prior concurrency baseline and flags a conflict instead of overwriting
 * the newer large revision with stale local content.
 */
export function shouldAdvanceCleanBaselineOnSpaceEvent(
  incomingDoc: Pick<SpaceDocument, "is_markdown" | "current_version_num">,
  incomingMarkdown: string | undefined,
  currentBaseVersionNum: number | null,
): boolean {
  if (
    incomingDoc.is_markdown &&
    incomingMarkdown === undefined &&
    incomingDoc.current_version_num > (currentBaseVersionNum ?? 0)
  ) {
    return false;
  }
  return true;
}

/** Applies a `document_updated` or `space_updated` `space_event` onto an open `DocumentDetail` without an HTTP refetch. */
export function mergeSpaceEventDocumentDetail(prev: DocumentDetail, event: SpaceEventPayload): DocumentDetail {
  const spacePatch = event.space
    ? {
        space_name: event.space.name ?? prev.space_name,
        can_edit: typeof event.space.can_edit === "boolean" ? event.space.can_edit : prev.can_edit,
        can_delete: typeof event.space.can_delete === "boolean" ? event.space.can_delete : prev.can_delete,
      }
    : null;

  if (event.kind === "space_updated") {
    return spacePatch ? { ...prev, ...spacePatch } : prev;
  }
  if (event.kind !== "document_updated") {
    return spacePatch ? { ...prev, ...spacePatch } : prev;
  }

  const matchesPrevDoc = event.document_id === prev.document.id || event.document?.id === prev.document.id;
  if (!matchesPrevDoc) {
    return spacePatch ? { ...prev, ...spacePatch } : prev;
  }

  const incomingDoc = event.document as SpaceDocument | undefined;
  const nextDoc: SpaceDocument = incomingDoc
    ? { ...prev.document, ...incomingDoc }
    : event.status
      ? { ...prev.document, status: event.status as DocumentStatus }
      : prev.document;
  const nextVersions = event.version ? upsertSpaceDocumentVersion(prev.versions, event.version) : prev.versions;
  const nextMarkdown = typeof event.markdown === "string" ? event.markdown : prev.markdown_content;

  return {
    ...prev,
    ...(spacePatch ?? {}),
    document: nextDoc,
    versions: nextVersions,
    markdown_content: nextMarkdown,
  };
}

/** Applies an authoritative `space_event` onto an open `SpaceDetail` workspace without an HTTP refetch. */
export function mergeSpaceEventWorkspace(prev: SpaceDetail, event: SpaceEventPayload): SpaceDetail {
  const nextSpace = event.space ? { ...prev.space, ...event.space } : prev.space;
  switch (event.kind) {
    case "document_updated": {
      let nextDocs = prev.documents;
      if (event.document) {
        const incoming = event.document as SpaceDocument;
        const exists = prev.documents.some((d) => d.id === incoming.id);
        const updated = exists
          ? prev.documents.map((d) => (d.id === incoming.id ? { ...d, ...incoming } : d))
          : [...prev.documents, incoming];
        nextDocs = sortSpaceDocuments(updated);
      } else if (event.document_id && event.status) {
        const nextStatus = event.status as DocumentStatus;
        nextDocs = prev.documents.map((d) => (d.id === event.document_id ? { ...d, status: nextStatus } : d));
      }
      return { ...prev, space: nextSpace, documents: nextDocs };
    }
    case "document_deleted": {
      const nextDocs = event.document_id ? prev.documents.filter((d) => d.id !== event.document_id) : prev.documents;
      return { ...prev, space: nextSpace, documents: nextDocs };
    }
    case "folder_updated": {
      const nextFolders = Array.isArray(event.folders) ? event.folders : prev.folders;
      const nextDocs = Array.isArray(event.documents)
        ? sortSpaceDocuments(event.documents as SpaceDocument[])
        : prev.documents;
      return { ...prev, space: nextSpace, folders: nextFolders, documents: nextDocs };
    }
    case "space_updated": {
      return { ...prev, space: nextSpace };
    }
    default:
      return event.space ? { ...prev, space: nextSpace } : prev;
  }
}

/**
 * Computes a redirect target when a live `space_event` deletes the currently
 * selected document or folder, or returns `null` when the route stays valid.
 */
export function resolveSpaceEventNavigation(
  event: SpaceEventPayload,
  current: { docId?: string | null; folderId?: string | null },
): SpaceEventNavigationRedirect | null {
  if (event.kind === "document_deleted" && event.document_id && current.docId === event.document_id) {
    return { folderId: current.folderId ?? null, docId: null };
  }
  if (event.kind === "folder_updated") {
    const remainingFolderId =
      current.folderId && (!Array.isArray(event.folders) || event.folders.some((f) => f.id === current.folderId))
        ? current.folderId
        : null;
    if (current.docId && Array.isArray(event.documents) && !event.documents.some((d) => d.id === current.docId)) {
      return { folderId: remainingFolderId, docId: null };
    }
    if (
      !current.docId &&
      current.folderId &&
      Array.isArray(event.folders) &&
      !event.folders.some((f) => f.id === current.folderId)
    ) {
      return { folderId: null, docId: null };
    }
  }
  return null;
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
    const isTrashed = Boolean(incomingSpace.deleted_at);
    spacesStore.update((prev) => {
      if (isTrashed) {
        if (!prev.spaces.some((space) => space.id === incomingSpace.id)) return prev;
        return { ...prev, spaces: prev.spaces.filter((space) => space.id !== incomingSpace.id) };
      }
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
