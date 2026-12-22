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
import { registerSessionReset } from "../../lib/session-reset";
import { createStore } from "../../lib/store";

export interface SpacesState {
  spaces: SpaceSummary[];
  deletedSpaces: SpaceSummary[];
  ready: boolean;
  canCreate: boolean;
}

export type SpaceEventKind =
  | "document_created"
  | "document_updated"
  | "document_deleted"
  | "folder_created"
  | "folder_updated"
  | "folder_deleted"
  | "tree_reordered"
  | "settings_updated"
  | "space_created"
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

function isFolderTreeEvent(kind: SpaceEventPayload["kind"]): boolean {
  return (
    kind === "folder_created" || kind === "folder_updated" || kind === "folder_deleted" || kind === "tree_reordered"
  );
}

/** Merges an incoming SpaceSummary while explicitly normalizing deletion markers so restores never retain stale trash fields. */
export function normalizeSpaceSummary(prev: SpaceSummary | undefined, incoming: SpaceSummary): SpaceSummary {
  return {
    ...(prev ?? ({} as SpaceSummary)),
    ...incoming,
    deleted_at: incoming.deleted_at ?? null,
    deleted_by: incoming.deleted_by ?? null,
    deleted_by_name: incoming.deleted_by_name ?? "",
  };
}

/** Merges an incoming SpaceDocument while explicitly normalizing deletion markers so restores never retain stale trash fields. */
export function normalizeSpaceDocument(prev: SpaceDocument | undefined, incoming: SpaceDocument): SpaceDocument {
  return {
    ...(prev ?? ({} as SpaceDocument)),
    ...incoming,
    deleted_at: incoming.deleted_at ?? null,
    deleted_by: incoming.deleted_by ?? null,
    deleted_by_name: incoming.deleted_by_name ?? "",
  };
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

/** Applies a live `space_event` onto an open `DocumentDetail` without an HTTP refetch. */
export function mergeSpaceEventDocumentDetail(prev: DocumentDetail, event: SpaceEventPayload): DocumentDetail {
  const spacePatch = event.space
    ? {
        space_name: event.space.name ?? prev.space_name,
        can_edit: typeof event.space.can_edit === "boolean" ? event.space.can_edit : prev.can_edit,
        can_delete: typeof event.space.can_delete === "boolean" ? event.space.can_delete : prev.can_delete,
        ...(typeof event.space.can_permanently_delete === "boolean"
          ? { can_permanently_delete: event.space.can_permanently_delete }
          : {}),
      }
    : null;

  if (event.kind === "space_updated" || event.kind === "space_deleted" || event.kind === "space_created") {
    return spacePatch ? { ...prev, ...spacePatch } : prev;
  }

  if (isFolderTreeEvent(event.kind)) {
    const found = Array.isArray(event.documents)
      ? (event.documents.find((d) => d.id === prev.document.id) as SpaceDocument | undefined)
      : undefined;
    if (!found) {
      return spacePatch ? { ...prev, ...spacePatch } : prev;
    }
    return {
      ...prev,
      ...(spacePatch ?? {}),
      document: normalizeSpaceDocument(prev.document, found),
    };
  }

  const matchesPrevDoc = event.document_id === prev.document.id || event.document?.id === prev.document.id;
  if (!matchesPrevDoc) {
    return spacePatch ? { ...prev, ...spacePatch } : prev;
  }

  if (event.kind === "document_deleted") {
    const incomingDoc = event.document as SpaceDocument | undefined;
    if (!incomingDoc) {
      return spacePatch ? { ...prev, ...spacePatch } : prev;
    }
    return {
      ...prev,
      ...(spacePatch ?? {}),
      document: normalizeSpaceDocument(prev.document, incomingDoc),
    };
  }

  if (event.kind !== "document_updated" && event.kind !== "document_created") {
    return spacePatch ? { ...prev, ...spacePatch } : prev;
  }

  const incomingDoc = event.document as SpaceDocument | undefined;
  const nextDoc: SpaceDocument = incomingDoc
    ? normalizeSpaceDocument(prev.document, incomingDoc)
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
export function mergeSpaceEventWorkspace(
  prev: SpaceDetail,
  event: SpaceEventPayload,
  opts?: { showDeleted?: boolean },
): SpaceDetail {
  const showDeleted = Boolean(opts?.showDeleted);
  const nextSpace = event.space ? normalizeSpaceSummary(prev.space, event.space) : prev.space;
  switch (event.kind) {
    case "document_created":
    case "document_updated": {
      let nextDocs = prev.documents;
      if (event.document) {
        const incoming = event.document as SpaceDocument;
        const existing = prev.documents.find((d) => d.id === incoming.id);
        const normalized = normalizeSpaceDocument(existing, incoming);
        if (!showDeleted && normalized.deleted_at) {
          nextDocs = prev.documents.filter((d) => d.id !== normalized.id);
        } else {
          const updated = existing
            ? prev.documents.map((d) => (d.id === normalized.id ? normalized : d))
            : [...prev.documents, normalized];
          nextDocs = sortSpaceDocuments(updated);
        }
      } else if (event.document_id && event.status) {
        const nextStatus = event.status as DocumentStatus;
        nextDocs = prev.documents.map((d) => (d.id === event.document_id ? { ...d, status: nextStatus } : d));
      }
      return { ...prev, space: nextSpace, documents: nextDocs };
    }
    case "document_deleted": {
      const incoming = event.document as SpaceDocument | undefined;
      if (incoming?.deleted_at && showDeleted) {
        const existing = prev.documents.find((d) => d.id === incoming.id);
        const normalized = normalizeSpaceDocument(existing, incoming);
        const updated = existing
          ? prev.documents.map((d) => (d.id === normalized.id ? normalized : d))
          : [...prev.documents, normalized];
        return { ...prev, space: nextSpace, documents: sortSpaceDocuments(updated) };
      }
      const targetId = event.document_id ?? incoming?.id;
      const nextDocs = targetId ? prev.documents.filter((d) => d.id !== targetId) : prev.documents;
      return { ...prev, space: nextSpace, documents: nextDocs };
    }
    case "folder_created":
    case "folder_updated":
    case "folder_deleted":
    case "tree_reordered": {
      const nextFolders = Array.isArray(event.folders) ? event.folders : prev.folders;
      let nextDocs = prev.documents;
      if (Array.isArray(event.documents)) {
        const existingById = new Map<string, SpaceDocument>();
        for (const d of prev.documents) existingById.set(d.id, d);
        const normalized = (event.documents as SpaceDocument[]).map((d) =>
          normalizeSpaceDocument(existingById.get(d.id), d),
        );
        nextDocs = sortSpaceDocuments(showDeleted ? normalized : normalized.filter((d) => !d.deleted_at));
      }
      return { ...prev, space: nextSpace, folders: nextFolders, documents: nextDocs };
    }
    case "space_deleted":
    case "space_updated":
    case "space_created": {
      return { ...prev, space: nextSpace };
    }
    default:
      return event.space ? { ...prev, space: nextSpace } : prev;
  }
}

/**
 * Applies a live `space_event` onto the Spaces Home `deletedSpaces` list without
 * issuing any HTTP refetch.
 */
export function mergeSpaceEventDeletedSpaces(prev: SpaceSummary[], event: SpaceEventPayload): SpaceSummary[] {
  const incomingSpace = event.space;
  const isProjectSpace = incomingSpace ? (incomingSpace as SpaceSummary & { kind?: string }).kind === "project" : false;

  if (event.kind === "space_deleted") {
    if (incomingSpace?.deleted_at) {
      if (isProjectSpace) return prev;
      const idx = prev.findIndex((s) => s.id === incomingSpace.id);
      const normalized = normalizeSpaceSummary(idx >= 0 ? prev[idx] : undefined, incomingSpace);
      if (idx >= 0) {
        const next = [...prev];
        next[idx] = normalized;
        return next;
      }
      return [normalized, ...prev];
    }
    if (!event.space_id || !prev.some((s) => s.id === event.space_id)) return prev;
    return prev.filter((s) => s.id !== event.space_id);
  }

  if (!incomingSpace) return prev;
  const idx = prev.findIndex((s) => s.id === incomingSpace.id);
  const normalized = normalizeSpaceSummary(idx >= 0 ? prev[idx] : undefined, incomingSpace);

  if (!normalized.deleted_at) {
    if (idx < 0) return prev;
    return prev.filter((s) => s.id !== normalized.id);
  }

  if (idx >= 0) {
    const next = [...prev];
    next[idx] = normalized;
    return next;
  }
  if (isProjectSpace) return prev;
  return [normalized, ...prev];
}

/**
 * Applies a live `space_event` onto the Control Center Organization Spaces list
 * without issuing any HTTP refetch.
 */
export function mergeSpaceEventOrgSpaces(
  prev: SpaceSummary[],
  event: SpaceEventPayload,
  opts?: { showDeleted?: boolean },
): SpaceSummary[] {
  const showDeleted = Boolean(opts?.showDeleted);
  const incomingSpace = event.space;
  const isProjectSpace = incomingSpace ? (incomingSpace as SpaceSummary & { kind?: string }).kind === "project" : false;

  if (event.kind === "space_deleted") {
    if (incomingSpace?.deleted_at && showDeleted) {
      if (isProjectSpace) return prev;
      const idx = prev.findIndex((s) => s.id === incomingSpace.id);
      const normalized = normalizeSpaceSummary(idx >= 0 ? prev[idx] : undefined, incomingSpace);
      if (idx >= 0) {
        const next = [...prev];
        next[idx] = normalized;
        return next;
      }
      return [normalized, ...prev];
    }
    if (!event.space_id || !prev.some((s) => s.id === event.space_id)) return prev;
    return prev.filter((s) => s.id !== event.space_id);
  }

  if (!incomingSpace) return prev;
  const idx = prev.findIndex((s) => s.id === incomingSpace.id);
  const normalized = normalizeSpaceSummary(idx >= 0 ? prev[idx] : undefined, incomingSpace);

  if (!showDeleted && normalized.deleted_at) {
    if (idx < 0) return prev;
    return prev.filter((s) => s.id !== normalized.id);
  }

  if (idx >= 0) {
    const next = [...prev];
    next[idx] = normalized;
    return next;
  }
  if (isProjectSpace) return prev;
  return [normalized, ...prev];
}

/**
 * Computes a redirect target when a live `space_event` deletes the currently
 * selected document or folder, or returns `null` when the route stays valid.
 */
export function resolveSpaceEventNavigation(
  event: SpaceEventPayload,
  current: { docId?: string | null; folderId?: string | null },
  opts?: { showDeleted?: boolean },
): SpaceEventNavigationRedirect | null {
  const showDeleted = Boolean(opts?.showDeleted);
  if (event.kind === "document_deleted") {
    const targetId = event.document_id ?? event.document?.id;
    if (targetId && current.docId === targetId) {
      if (showDeleted && event.document?.deleted_at) {
        return null;
      }
      return { folderId: current.folderId ?? null, docId: null };
    }
  }
  if (isFolderTreeEvent(event.kind)) {
    const remainingFolderId =
      current.folderId && (!Array.isArray(event.folders) || event.folders.some((f) => f.id === current.folderId))
        ? current.folderId
        : null;
    if (current.docId && Array.isArray(event.documents)) {
      const matchingDoc = event.documents.find((d) => d.id === current.docId);
      const visible = Boolean(matchingDoc && (showDeleted || !matchingDoc.deleted_at));
      if (!visible) {
        return { folderId: remainingFolderId, docId: null };
      }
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
  deletedSpaces: [],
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

// --- Session-scoped LRU caches for instant Space & Document switches ---
// Live WebSocket `space_event` frames reconcile these entries in place, and
// `registerSessionReset` clears them on sign-out.

const WORKSPACE_CACHE_LIMIT = 24;
const DOCUMENT_CACHE_LIMIT = 64;
const MARKDOWN_CACHE_LIMIT = 48;
const ORIGINAL_TEXT_CACHE_LIMIT = 24;
const ORIGINAL_TEXT_MAX_CHARS = 512 * 1024;
const ORIGINAL_BYTES_CACHE_LIMIT = 8;
const ORIGINAL_BYTES_MAX_ITEM = 5 * 1024 * 1024;
const ORIGINAL_BYTES_MAX_TOTAL = 20 * 1024 * 1024;

const CACHE_REVALIDATE_SKIP_MS = 1500;

interface CachedWorkspaceEntry {
  spaceId: string;
  showDeleted: boolean;
  detail: SpaceDetail;
  cachedAt: number;
}

interface CachedDocumentEntry {
  spaceId: string;
  docId: string;
  showDeleted: boolean;
  detail: DocumentDetail;
  cachedAt: number;
}

const workspaceCache = new Map<string, CachedWorkspaceEntry>();
const documentCache = new Map<string, CachedDocumentEntry>();
const markdownCache = new Map<string, string>();
const originalTextCache = new Map<string, string>();
const originalBytesCache = new Map<string, ArrayBuffer>();
const inFlightDraftFlushes = new Map<string, Promise<void>>();
let originalBytesTotal = 0;
let spacesCacheEpoch = 0;

/** Monotonic counter incremented on every session reset so late async fetches
 *  from an ended session can never repopulate caches for the next account. */
export function getSpacesCacheEpoch(): number {
  return spacesCacheEpoch;
}

function isStaleCacheEpoch(expectedEpoch?: number): boolean {
  return expectedEpoch !== undefined && expectedEpoch !== spacesCacheEpoch;
}

function draftFlushKey(spaceId: string, docId: string): string {
  return `${spaceId}:${docId}`;
}

export function trackInFlightDraftFlush(spaceId: string, docId: string, promise: Promise<void>): void {
  const key = draftFlushKey(spaceId, docId);
  const tracked = promise.finally(() => {
    if (inFlightDraftFlushes.get(key) === tracked) {
      inFlightDraftFlushes.delete(key);
    }
  });
  inFlightDraftFlushes.set(key, tracked);
}

export function getInFlightDraftFlush(spaceId: string, docId: string): Promise<void> | null {
  return inFlightDraftFlushes.get(draftFlushKey(spaceId, docId)) ?? null;
}

function invalidateCachedDocumentPayloads(docId: string): void {
  const prefix = `${docId}:`;
  for (const key of originalTextCache.keys()) {
    if (key.startsWith(prefix)) originalTextCache.delete(key);
  }
  for (const [key, val] of Array.from(originalBytesCache.entries())) {
    if (key.startsWith(prefix)) {
      originalBytesCache.delete(key);
      originalBytesTotal = Math.max(0, originalBytesTotal - val.byteLength);
    }
  }
}

function workspaceCacheKey(spaceId: string, showDeleted: boolean): string {
  return `${spaceId}:${showDeleted ? "1" : "0"}`;
}

function documentCacheKey(spaceId: string, docId: string, showDeleted: boolean): string {
  return `${spaceId}:${docId}:${showDeleted ? "1" : "0"}`;
}

function markdownCacheKey(spaceId: string, docId: string, versionKey: string, includeDeleted: boolean): string {
  return `${spaceId}:${docId}:${versionKey}:${includeDeleted ? "1" : "0"}`;
}

function originalCacheKey(docId: string, versionKey: string, includeDeleted: boolean): string {
  return `${docId}:${versionKey}:${includeDeleted ? "1" : "0"}`;
}

function lruGet<K, V>(map: Map<K, V>, key: K): V | undefined {
  const value = map.get(key);
  if (value === undefined) return undefined;
  map.delete(key);
  map.set(key, value);
  return value;
}

function lruSet<K, V>(map: Map<K, V>, key: K, value: V, limit: number): void {
  if (map.has(key)) map.delete(key);
  map.set(key, value);
  while (map.size > limit) {
    const oldest = map.keys().next().value;
    if (oldest === undefined) break;
    map.delete(oldest);
  }
}

export function getCachedSpaceWorkspace(spaceId: string, showDeleted = false): SpaceDetail | null {
  return lruGet(workspaceCache, workspaceCacheKey(spaceId, showDeleted))?.detail ?? null;
}

export function isCachedSpaceWorkspaceFresh(
  spaceId: string,
  showDeleted = false,
  maxAgeMs = CACHE_REVALIDATE_SKIP_MS,
): boolean {
  const entry = workspaceCache.get(workspaceCacheKey(spaceId, showDeleted));
  return entry !== undefined && Date.now() - entry.cachedAt < maxAgeMs;
}

export function setCachedSpaceWorkspace(
  spaceId: string,
  showDeleted: boolean,
  detail: SpaceDetail,
  expectedEpoch?: number,
): void {
  if (isStaleCacheEpoch(expectedEpoch)) return;
  lruSet(
    workspaceCache,
    workspaceCacheKey(spaceId, showDeleted),
    { spaceId, showDeleted, detail, cachedAt: Date.now() },
    WORKSPACE_CACHE_LIMIT,
  );
}

export function invalidateCachedSpaceWorkspace(spaceId: string): void {
  const removedDocIds = new Set<string>();
  for (const showDeleted of [false, true] as const) {
    const key = workspaceCacheKey(spaceId, showDeleted);
    const existing = workspaceCache.get(key);
    if (existing) {
      for (const doc of existing.detail.documents) {
        removedDocIds.add(doc.id);
      }
      workspaceCache.delete(key);
    }
  }
  for (const [key, entry] of Array.from(documentCache.entries())) {
    if (entry.spaceId === spaceId) {
      removedDocIds.add(entry.docId);
      documentCache.delete(key);
    }
  }
  const mdPrefix = `${spaceId}:`;
  for (const key of markdownCache.keys()) {
    if (key.startsWith(mdPrefix)) markdownCache.delete(key);
  }
  for (const docId of removedDocIds) {
    invalidateCachedDocumentPayloads(docId);
  }
}

export function getCachedDocumentDetail(spaceId: string, docId: string, showDeleted = false): DocumentDetail | null {
  const direct = lruGet(documentCache, documentCacheKey(spaceId, docId, showDeleted))?.detail;
  if (direct) return direct;
  if (!showDeleted) {
    const fromDeletedView = documentCache.get(documentCacheKey(spaceId, docId, true))?.detail;
    if (fromDeletedView && !fromDeletedView.document.deleted_at) {
      return fromDeletedView;
    }
  }
  return null;
}

export function isCachedDocumentDetailFresh(
  spaceId: string,
  docId: string,
  showDeleted = false,
  maxAgeMs = CACHE_REVALIDATE_SKIP_MS,
): boolean {
  const entry = documentCache.get(documentCacheKey(spaceId, docId, showDeleted));
  return entry !== undefined && Date.now() - entry.cachedAt < maxAgeMs;
}

export function getCachedDocumentDetailById(docId: string): DocumentDetail | null {
  for (const [key, entry] of documentCache.entries()) {
    if (entry.docId === docId && !entry.detail.document.deleted_at) {
      documentCache.delete(key);
      documentCache.set(key, entry);
      return entry.detail;
    }
  }
  return null;
}

export function setCachedDocumentDetail(
  spaceId: string,
  docId: string,
  showDeleted: boolean,
  detail: DocumentDetail,
  expectedEpoch?: number,
): void {
  if (isStaleCacheEpoch(expectedEpoch)) return;
  lruSet(
    documentCache,
    documentCacheKey(spaceId, docId, showDeleted),
    { spaceId, docId, showDeleted, detail, cachedAt: Date.now() },
    DOCUMENT_CACHE_LIMIT,
  );
}

export function invalidateCachedDocumentDetail(spaceId: string, docId: string): void {
  documentCache.delete(documentCacheKey(spaceId, docId, false));
  documentCache.delete(documentCacheKey(spaceId, docId, true));
  const mdPrefix = `${spaceId}:${docId}:`;
  for (const key of markdownCache.keys()) {
    if (key.startsWith(mdPrefix)) markdownCache.delete(key);
  }
  invalidateCachedDocumentPayloads(docId);
}

export function invalidateCachedDocumentDetailById(docId: string): void {
  for (const [key, entry] of Array.from(documentCache.entries())) {
    if (entry.docId === docId) {
      documentCache.delete(key);
      const mdPrefix = `${entry.spaceId}:${docId}:`;
      for (const mdKey of markdownCache.keys()) {
        if (mdKey.startsWith(mdPrefix)) markdownCache.delete(mdKey);
      }
    }
  }
  invalidateCachedDocumentPayloads(docId);
}

export function getCachedDocumentMarkdown(
  spaceId: string,
  docId: string,
  versionKey: string,
  includeDeleted = false,
): string | null {
  return lruGet(markdownCache, markdownCacheKey(spaceId, docId, versionKey, includeDeleted)) ?? null;
}

export function setCachedDocumentMarkdown(
  spaceId: string,
  docId: string,
  versionKey: string,
  includeDeleted: boolean,
  markdown: string,
  expectedEpoch?: number,
): void {
  if (isStaleCacheEpoch(expectedEpoch)) return;
  lruSet(markdownCache, markdownCacheKey(spaceId, docId, versionKey, includeDeleted), markdown, MARKDOWN_CACHE_LIMIT);
}

export function getCachedOriginalText(docId: string, versionKey: string, includeDeleted = false): string | null {
  return lruGet(originalTextCache, originalCacheKey(docId, versionKey, includeDeleted)) ?? null;
}

export function setCachedOriginalText(
  docId: string,
  versionKey: string,
  includeDeleted: boolean,
  text: string,
  expectedEpoch?: number,
): void {
  if (isStaleCacheEpoch(expectedEpoch)) return;
  if (text.length > ORIGINAL_TEXT_MAX_CHARS) return;
  lruSet(originalTextCache, originalCacheKey(docId, versionKey, includeDeleted), text, ORIGINAL_TEXT_CACHE_LIMIT);
}

export function getCachedOriginalBytes(docId: string, versionKey: string, includeDeleted = false): ArrayBuffer | null {
  return lruGet(originalBytesCache, originalCacheKey(docId, versionKey, includeDeleted)) ?? null;
}

export function setCachedOriginalBytes(
  docId: string,
  versionKey: string,
  includeDeleted: boolean,
  bytes: ArrayBuffer,
  expectedEpoch?: number,
): void {
  if (isStaleCacheEpoch(expectedEpoch)) return;
  if (bytes.byteLength > ORIGINAL_BYTES_MAX_ITEM) return;
  const key = originalCacheKey(docId, versionKey, includeDeleted);
  const prev = originalBytesCache.get(key);
  if (prev) {
    originalBytesTotal -= prev.byteLength;
    originalBytesCache.delete(key);
  }
  originalBytesCache.set(key, bytes);
  originalBytesTotal += bytes.byteLength;
  while (originalBytesCache.size > ORIGINAL_BYTES_CACHE_LIMIT || originalBytesTotal > ORIGINAL_BYTES_MAX_TOTAL) {
    const oldestKey = originalBytesCache.keys().next().value;
    if (oldestKey === undefined) break;
    const oldestVal = originalBytesCache.get(oldestKey);
    originalBytesCache.delete(oldestKey);
    if (oldestVal) originalBytesTotal -= oldestVal.byteLength;
  }
}

function clearSpaceCaches(): void {
  spacesCacheEpoch += 1;
  workspaceCache.clear();
  documentCache.clear();
  markdownCache.clear();
  originalTextCache.clear();
  originalBytesCache.clear();
  inFlightDraftFlushes.clear();
  originalBytesTotal = 0;
}

registerSessionReset(clearSpaceCaches);

function reconcileSpaceCachesOnEvent(event: SpaceEventPayload): void {
  if (!event.space_id) return;

  // 1. Reconcile cached SpaceWorkspaces for this space.
  for (const showDeleted of [false, true] as const) {
    const key = workspaceCacheKey(event.space_id, showDeleted);
    const entry = workspaceCache.get(key);
    if (!entry) continue;
    if (event.kind === "space_deleted" && (!showDeleted || !event.space?.deleted_at)) {
      workspaceCache.delete(key);
      continue;
    }
    workspaceCache.set(key, {
      ...entry,
      detail: mergeSpaceEventWorkspace(entry.detail, event, { showDeleted }),
    });
  }

  // 2. Reconcile cached DocumentDetails for this space.
  for (const [key, entry] of Array.from(documentCache.entries())) {
    if (entry.spaceId !== event.space_id) continue;

    if (event.kind === "space_deleted") {
      if (!entry.showDeleted || !event.space?.deleted_at) {
        documentCache.delete(key);
      } else {
        documentCache.set(key, { ...entry, detail: mergeSpaceEventDocumentDetail(entry.detail, event) });
      }
      continue;
    }

    if (isFolderTreeEvent(event.kind) && Array.isArray(event.documents)) {
      const found = event.documents.find((d) => d.id === entry.docId) as SpaceDocument | undefined;
      if (!found || (!entry.showDeleted && found.deleted_at)) {
        documentCache.delete(key);
      } else {
        documentCache.set(key, { ...entry, detail: mergeSpaceEventDocumentDetail(entry.detail, event) });
      }
      continue;
    }

    const matchesDoc = event.document_id === entry.docId || event.document?.id === entry.docId;
    if (event.kind === "document_deleted" && matchesDoc) {
      if (!entry.showDeleted || !event.document?.deleted_at) {
        documentCache.delete(key);
      } else {
        documentCache.set(key, { ...entry, detail: mergeSpaceEventDocumentDetail(entry.detail, event) });
      }
      continue;
    }

    if (event.kind === "document_updated" && matchesDoc) {
      const incomingDoc = event.document as SpaceDocument | undefined;
      const incomingMarkdown = typeof event.markdown === "string" ? event.markdown : undefined;
      if (
        incomingDoc &&
        !shouldAdvanceCleanBaselineOnSpaceEvent(
          incomingDoc,
          incomingMarkdown,
          entry.detail.document.current_version_num,
        )
      ) {
        // Large (>512 KiB) Markdown revision omitted body: evict so next open fetches full content.
        documentCache.delete(key);
        continue;
      }
    }

    const merged = mergeSpaceEventDocumentDetail(entry.detail, event);
    if (merged !== entry.detail) {
      documentCache.set(key, { ...entry, detail: merged });
    }
  }

  // 3. Evict stale README/version markdown cache entries for modified/deleted documents.
  const targetDocId = event.document_id ?? event.document?.id;
  if (
    event.kind === "space_deleted" ||
    (targetDocId && (event.kind === "document_updated" || event.kind === "document_deleted"))
  ) {
    const prefix = targetDocId ? `${event.space_id}:${targetDocId}:` : `${event.space_id}:`;
    for (const key of markdownCache.keys()) {
      if (key.startsWith(prefix)) markdownCache.delete(key);
    }
  }
}

/** Replaces the visible Spaces and trashed Spaces lists (called on the `space_list` frame). */
export function applySpaceList(spaces: SpaceSummary[], canCreate?: boolean, deletedSpaces?: SpaceSummary[]): void {
  const prevState = spacesStore.get();
  const nextSpaces = Array.isArray(spaces) ? spaces.map((s) => normalizeSpaceSummary(undefined, s)) : [];
  const nextDeleted = Array.isArray(deletedSpaces)
    ? deletedSpaces.map((s) => normalizeSpaceSummary(undefined, s))
    : prevState.deletedSpaces;

  spacesStore.update((prev) => ({
    spaces: nextSpaces,
    deletedSpaces: nextDeleted,
    ready: true,
    canCreate: typeof canCreate === "boolean" ? canCreate : prev.canCreate,
  }));

  // Invalidate cached workspaces/documents/payloads for standalone spaces that
  // disappeared from the authoritative list (e.g. access revoked or deleted).
  const activeIds = new Set(nextSpaces.map((s) => s.id));
  const visibleIds = new Set([...activeIds, ...nextDeleted.map((s) => s.id)]);
  const removedStandaloneIds = new Set<string>();
  const trashedOnlyIds = new Set<string>();

  for (const s of prevState.spaces) {
    if (!visibleIds.has(s.id)) removedStandaloneIds.add(s.id);
    else if (!activeIds.has(s.id)) trashedOnlyIds.add(s.id);
  }
  for (const s of prevState.deletedSpaces) {
    if (!visibleIds.has(s.id)) removedStandaloneIds.add(s.id);
  }
  for (const entry of workspaceCache.values()) {
    const isProjectSpace = (entry.detail.space as SpaceSummary & { kind?: string }).kind === "project";
    if (isProjectSpace) continue;
    if (!visibleIds.has(entry.spaceId)) {
      removedStandaloneIds.add(entry.spaceId);
    } else if (!activeIds.has(entry.spaceId) && !entry.showDeleted) {
      trashedOnlyIds.add(entry.spaceId);
    }
  }

  for (const spaceId of removedStandaloneIds) {
    invalidateCachedSpaceWorkspace(spaceId);
  }
  for (const spaceId of trashedOnlyIds) {
    workspaceCache.delete(workspaceCacheKey(spaceId, false));
    for (const [key, entry] of Array.from(documentCache.entries())) {
      if (entry.spaceId === spaceId && !entry.showDeleted) {
        documentCache.delete(key);
      }
    }
  }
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
    spacesStore.update((prev) => ({
      ...prev,
      spaces: prev.spaces.filter((space) => space.id !== event.space_id),
      deletedSpaces: mergeSpaceEventDeletedSpaces(prev.deletedSpaces, event),
    }));
  } else if (event.space) {
    const incomingSpace = event.space;
    const isProjectSpace = (incomingSpace as SpaceSummary & { kind?: string }).kind === "project";
    spacesStore.update((prev) => {
      const nextDeleted = mergeSpaceEventDeletedSpaces(prev.deletedSpaces, event);
      const idx = prev.spaces.findIndex((space) => space.id === incomingSpace.id);
      const normalized = normalizeSpaceSummary(idx >= 0 ? prev.spaces[idx] : undefined, incomingSpace);
      if (normalized.deleted_at) {
        return {
          ...prev,
          spaces: idx >= 0 ? prev.spaces.filter((space) => space.id !== normalized.id) : prev.spaces,
          deletedSpaces: nextDeleted,
        };
      }
      if (idx >= 0) {
        const nextSpaces = [...prev.spaces];
        nextSpaces[idx] = normalized;
        return { ...prev, spaces: nextSpaces, deletedSpaces: nextDeleted };
      }
      if (isProjectSpace) return { ...prev, deletedSpaces: nextDeleted };
      return { ...prev, spaces: [normalized, ...prev.spaces], deletedSpaces: nextDeleted };
    });
  }

  reconcileSpaceCachesOnEvent(event);

  for (const listener of spaceEventListeners) {
    listener(event);
  }
}

/** Subscribes to the member's active & trashed Spaces lists, readiness flag, and creation permission. */
export function useSpaces(): {
  spaces: SpaceSummary[];
  deletedSpaces: SpaceSummary[];
  ready: boolean;
  canCreate: boolean;
} {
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
