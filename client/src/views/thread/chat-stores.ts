// The chat lists and their live overlays, as module stores the member socket
// writes and every view subscribes to: the active and archived chat rows,
// each chat's live status (spinner, working, unread dot), each chat's thread
// subtree, and the active and archived projects. Initial pages and live
// updates are server-pushed over the member socket; older pages load on demand
// via `GET /api/v1/threads` when the member clicks "Show more".
import { useMemo } from "react";
import { toast } from "sonner";
import { listChatsPage, type ChatListCursor, type ChatSubagentNode, type ChatSummary } from "../../lib/api/chats";
import type { Project } from "../../lib/api/projects";
import type { ArchivedThreadListMeta, ThreadListMeta } from "../../lib/socket-client";
import { registerSessionReset } from "../../lib/session-reset";
import { createStore } from "../../lib/store";
import {
  byRecentActivity,
  chatActivityMs,
  PROJECT_PAGE_INITIAL,
  PROJECT_PAGE_STEP,
  RECENT_PAGE_INITIAL,
  RECENT_PAGE_STEP,
  sidebarGrouping,
} from "../projects/projects";
import { applySubagentTree, clearSubagentTrees, statusFromThreads, workingForChat, type ChatStatus } from "./status";

export interface ChatScopePagination {
  hasMore: boolean;
  cursor: ChatListCursor | null;
  loading: boolean;
  /** True when the last page request failed; automatic pagination waits for a retry. */
  failed?: boolean;
  /** True once the user has loaded at least one older page in this scope. */
  paged: boolean;
}

export interface ChatPaginationState {
  recent: ChatScopePagination;
  projects: Record<string, ChatScopePagination>;
  archived: ChatScopePagination;
  /** Per-project archived-chat pagination state for Project Home. */
  projectArchived: Record<string, ChatScopePagination>;
  /** True between reconnect invalidation and the replacement `thread_list` push. */
  awaitingActiveSync: boolean;
  /** True between reconnect invalidation and the replacement `archived_thread_list` push. */
  awaitingArchivedSync: boolean;
}

const ARCHIVED_PAGE_INITIAL = 30;
const ARCHIVED_PAGE_STEP = 50;

const emptyScope = (): ChatScopePagination => ({
  hasMore: false,
  cursor: null,
  loading: false,
  failed: false,
  paged: false,
});
const emptyPagination = (): ChatPaginationState => ({
  recent: emptyScope(),
  projects: {},
  archived: emptyScope(),
  projectArchived: {},
  awaitingActiveSync: false,
  awaitingArchivedSync: false,
});

/** True when the loaded chat stores cannot be treated as a complete inventory
 *  for draft garbage collection — either because pagination reports unloaded
 *  older pages or because a reconnect is still awaiting fresh list snapshots. */
export function isChatInventoryIncomplete(pagination: ChatPaginationState): boolean {
  return (
    pagination.awaitingActiveSync ||
    pagination.awaitingArchivedSync ||
    pagination.recent.hasMore ||
    pagination.archived.hasMore ||
    Object.values(pagination.projects).some((scope) => scope.hasMore)
  );
}

/** The sidebar's chats; null until the first push. */
export const chatsStore = createStore<ChatSummary[] | null>(null);
/** The archived chats (the sidebar's Archived section); null until pushed. */
export const archivedChatsStore = createStore<ChatSummary[] | null>(null);
/** Server-side pagination state for ungrouped chats, per-project trees, and archived chats. */
export const chatPaginationStore = createStore<ChatPaginationState>(emptyPagination());
/** Every chat's live status — the one owner of those flags; the rows' own
 *  copies only seed it. The list push, the thread-state frames, the
 *  chat-status frames for chats other than the open one, and a sent read
 *  write it. */
export const chatStatusStore = createStore<ChatStatus>({});
/** Every chat's thread subtree, keyed by chat id. The socket updates a
 *  chat's entry whether or not that chat is open, so switching back to a
 *  chat reuses the last tree instead of waiting for a fresh sync. */
export const subagentTreesStore = createStore<Record<string, ChatSubagentNode[]>>({});
/** Projects (sidebar grouping + the composer's project binding). */
export const projectsStore = createStore<Project[] | null>(null);
export const archivedProjectsStore = createStore<Project[] | null>(null);

/** Monotonic generation incremented on session reset and socket reconnect so
 *  in-flight pagination responses from an older session/connection are discarded. */
let storeGeneration = 0;
let mutationSeq = 0;
let deletedChatSeq = new Map<string, number>();
let updatedChatSeq = new Map<string, { seq: number; row: ChatSummary }>();

/** Older active/archived rows loaded via "Show more" (beyond the WS head window). */
let pagedActiveRows = new Map<string, ChatSummary>();
let pagedArchivedRows = new Map<string, ChatSummary>();
/** Addressed chats hydrated via `chat_row` (e.g. deep-linked or reloaded older chats
 *  outside the bounded sidebar head) so they survive initial and subsequent head pushes. */
let hydratedChatRows = new Map<string, ChatSummary>();
/** Currently open/addressed chat ID, kept in `hydratedChatRows` while viewed so it is
 *  not dropped if newer chats from another session push it past the bounded sidebar head. */
let addressedChatId: string | null = null;

/** Records the currently open/addressed chat ID so it stays retained in the
 *  active/archived store if newer chats push it past the bounded sidebar head
 *  while the user is viewing it. */
export function setAddressedChatId(id: string | null): void {
  if (addressedChatId && addressedChatId !== id) {
    hydratedChatRows.delete(addressedChatId);
  }
  addressedChatId = id;
  if (!id || hydratedChatRows.has(id)) return;
  const existing = chatsStore.get()?.find((c) => c.id === id) ?? archivedChatsStore.get()?.find((c) => c.id === id);
  if (existing && !existing.internal) {
    hydratedChatRows.set(id, existing);
  }
}

function byActivityThenIdDesc(a: ChatSummary, b: ChatSummary): number {
  const diff = chatActivityMs(b) - chatActivityMs(a);
  if (diff !== 0) return diff;
  return b.id.localeCompare(a.id);
}

function isOlderThanCursor(row: ChatSummary, cursor: ChatListCursor): boolean {
  const rowMs = chatActivityMs(row);
  const curMs = Date.parse(cursor.before_activity);
  if (Number.isNaN(curMs)) return false;
  if (rowMs !== curMs) return rowMs < curMs;
  return row.id.localeCompare(cursor.before_id) < 0;
}

function cursorFromHead(rows: ChatSummary[], pageSize: number): ChatListCursor | null {
  if (rows.length === 0) return null;
  const sorted = [...rows].sort(byActivityThenIdDesc);
  const row = sorted[Math.min(sorted.length, pageSize) - 1];
  if (!row) return null;
  return {
    before_activity: row.last_activity_at ?? row.created_at,
    before_id: row.id,
  };
}

/** Back to nothing pushed: a new workspace scope starts from an empty
 *  sidebar, never the previous one's rows. */
export function resetChatStores(): void {
  storeGeneration += 1;
  deletedChatSeq = new Map();
  updatedChatSeq = new Map();
  pagedActiveRows = new Map();
  pagedArchivedRows = new Map();
  hydratedChatRows = new Map();
  addressedChatId = null;
  chatsStore.reset();
  archivedChatsStore.reset();
  chatPaginationStore.set(emptyPagination());
  chatStatusStore.reset();
  subagentTreesStore.reset();
  projectsStore.reset();
  archivedProjectsStore.reset();
}

registerSessionReset(resetChatStores);

/** Clears cached older pages, sync-hydrated rows, and pagination cursors on
 *  socket reconnect so stale rows changed while offline never linger across
 *  the fresh head push. Leaves `chatsStore`/`archivedChatsStore` visible
 *  until the fresh lists land (no skeleton flash). */
export function invalidatePagedChatCaches(): void {
  storeGeneration += 1;
  deletedChatSeq = new Map();
  updatedChatSeq = new Map();
  pagedActiveRows = new Map();
  pagedArchivedRows = new Map();
  hydratedChatRows = new Map();
  chatPaginationStore.set({
    ...emptyPagination(),
    awaitingActiveSync: true,
    awaitingArchivedSync: true,
  });
}

/** A whole pushed list: replaces the WS head rows, preserves older pages the
 *  user already fetched when the server still reports more rows in that scope,
 *  and merges live status (a child thread is never in the list, so its live
 *  status survives every push). */
export function applyChatList(rows: ChatSummary[], meta?: ThreadListMeta): void {
  mutationSeq += 1;
  for (const row of rows) {
    deletedChatSeq.delete(row.id);
    updatedChatSeq.set(row.id, { seq: mutationSeq, row });
  }
  const hasMoreRecent = Boolean(meta?.hasMore);
  const projectHasMoreSet = new Set(meta?.projectHasMore ?? []);
  const incomingIds = new Set(rows.map((r) => r.id));
  const prevPagination = chatPaginationStore.get();
  const prevChats = chatsStore.get() ?? [];

  // Drop any restored (now-active) rows from paged archived state so they never linger in Archived.
  let archivedChanged = false;
  for (const id of incomingIds) {
    if (pagedArchivedRows.delete(id)) archivedChanged = true;
  }
  if (archivedChanged || (archivedChatsStore.get()?.some((c) => incomingIds.has(c.id)) ?? false)) {
    archivedChatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => !incomingIds.has(c.id))));
  }

  const incomingUngrouped = rows.filter((r) => !r.project_id);
  const incomingByProject = new Map<string, ChatSummary[]>();
  for (const r of rows) {
    if (!r.project_id) continue;
    const list = incomingByProject.get(r.project_id) ?? [];
    list.push(r);
    incomingByProject.set(r.project_id, list);
  }

  const headRecentCursor = hasMoreRecent ? cursorFromHead(incomingUngrouped, RECENT_PAGE_INITIAL) : null;
  const headProjectCursors = new Map<string, ChatListCursor | null>();
  for (const pid of projectHasMoreSet) {
    headProjectCursors.set(pid, cursorFromHead(incomingByProject.get(pid) ?? [], PROJECT_PAGE_INITIAL));
  }

  // Keep rows that fell off the bottom of the WS head into already-paged scopes.
  for (const prev of prevChats) {
    if (incomingIds.has(prev.id)) continue;
    if (!prev.project_id) {
      if (
        hasMoreRecent &&
        prevPagination.recent.paged &&
        headRecentCursor &&
        isOlderThanCursor(prev, headRecentCursor)
      ) {
        pagedActiveRows.set(prev.id, prev);
      }
    } else {
      const pState = prevPagination.projects[prev.project_id];
      const pCursor = headProjectCursors.get(prev.project_id);
      if (projectHasMoreSet.has(prev.project_id) && pState?.paged && pCursor && isOlderThanCursor(prev, pCursor)) {
        pagedActiveRows.set(prev.id, prev);
      }
    }
  }

  // Prune paged rows that entered the fresh WS head or belong to scopes that no longer overflow.
  for (const [id, row] of pagedActiveRows) {
    if (incomingIds.has(id)) {
      pagedActiveRows.delete(id);
      continue;
    }
    if (!row.project_id) {
      if (!hasMoreRecent) pagedActiveRows.delete(id);
    } else if (!projectHasMoreSet.has(row.project_id)) {
      pagedActiveRows.delete(id);
    }
  }

  // Keep the addressed chat's cached copy current while it sits inside the head so
  // it survives if newer chats later push it past the bounded head.
  if (addressedChatId && incomingIds.has(addressedChatId)) {
    const fresh = rows.find((r) => r.id === addressedChatId);
    if (fresh && !fresh.archived && !fresh.deleted && !fresh.internal) {
      hydratedChatRows.set(addressedChatId, fresh);
    }
  }

  // Merge sync-hydrated active rows that sit outside the bounded WS head.
  const extraActive = new Map<string, ChatSummary>(pagedActiveRows);
  for (const [id, row] of hydratedChatRows) {
    if (row.archived || row.deleted) continue;
    if (incomingIds.has(id)) {
      if (id !== addressedChatId) hydratedChatRows.delete(id);
      continue;
    }
    const scopeOverflows = !row.project_id ? hasMoreRecent : projectHasMoreSet.has(row.project_id);
    if (!scopeOverflows) {
      hydratedChatRows.delete(id);
      continue;
    }
    extraActive.set(id, row);
  }

  const merged = extraActive.size > 0 ? [...rows, ...extraActive.values()] : rows;
  chatsStore.set(merged);
  chatStatusStore.update((prev) => ({ ...prev, ...statusFromThreads(merged) }));

  // Reconcile pagination cursors without losing the user's loaded depth.
  const nextRecent: ChatScopePagination = !hasMoreRecent
    ? emptyScope()
    : prevPagination.recent.paged
      ? { ...prevPagination.recent, cursor: prevPagination.recent.cursor ?? headRecentCursor, failed: false }
      : {
          hasMore: true,
          cursor: headRecentCursor,
          loading: prevPagination.recent.loading,
          failed: false,
          paged: false,
        };

  const nextProjects: Record<string, ChatScopePagination> = {};
  for (const pid of projectHasMoreSet) {
    const existing = prevPagination.projects[pid];
    const headCursor = headProjectCursors.get(pid) ?? null;
    nextProjects[pid] = existing?.paged
      ? { ...existing, cursor: existing.cursor ?? headCursor, failed: false }
      : {
          hasMore: true,
          cursor: headCursor,
          loading: existing?.loading ?? false,
          failed: false,
          paged: false,
        };
  }

  chatPaginationStore.set({
    ...prevPagination,
    recent: nextRecent,
    projects: nextProjects,
    awaitingActiveSync: false,
  });
}

/** Applies a pushed `archived_thread_list`, preserving any older archived pages
 *  loaded via "Show more" and pruning newly archived ids from paged active rows. */
export function applyArchivedChatList(rows: ChatSummary[], meta?: ArchivedThreadListMeta): void {
  mutationSeq += 1;
  for (const row of rows) {
    deletedChatSeq.delete(row.id);
    updatedChatSeq.set(row.id, { seq: mutationSeq, row });
  }
  const hasMoreArchived = Boolean(meta?.hasMore);
  const incomingIds = new Set(rows.map((r) => r.id));
  const prevPagination = chatPaginationStore.get();
  const prevArchived = archivedChatsStore.get() ?? [];
  const headCursor = hasMoreArchived ? cursorFromHead(rows, ARCHIVED_PAGE_INITIAL) : null;

  // Drop any newly archived rows from paged active state so they never linger.
  let activeChanged = false;
  for (const id of incomingIds) {
    if (pagedActiveRows.delete(id)) activeChanged = true;
  }
  if (activeChanged || (chatsStore.get()?.some((c) => incomingIds.has(c.id)) ?? false)) {
    chatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => !incomingIds.has(c.id))));
  }

  for (const prev of prevArchived) {
    if (incomingIds.has(prev.id)) continue;
    if (hasMoreArchived && prevPagination.archived.paged && headCursor && isOlderThanCursor(prev, headCursor)) {
      pagedArchivedRows.set(prev.id, prev);
    }
  }
  for (const id of pagedArchivedRows.keys()) {
    if (incomingIds.has(id) || !hasMoreArchived) {
      pagedArchivedRows.delete(id);
    }
  }

  if (addressedChatId && incomingIds.has(addressedChatId)) {
    const fresh = rows.find((r) => r.id === addressedChatId);
    if (fresh && fresh.archived && !fresh.deleted && !fresh.internal) {
      hydratedChatRows.set(addressedChatId, fresh);
    }
  }

  const extraArchived = new Map<string, ChatSummary>(pagedArchivedRows);
  for (const [id, row] of hydratedChatRows) {
    if (!row.archived || row.deleted) continue;
    if (incomingIds.has(id)) {
      if (id !== addressedChatId) hydratedChatRows.delete(id);
      continue;
    }
    if (!hasMoreArchived) {
      hydratedChatRows.delete(id);
      continue;
    }
    extraArchived.set(id, row);
  }

  const merged = extraArchived.size > 0 ? [...rows, ...extraArchived.values()] : rows;
  archivedChatsStore.set(merged);

  const nextArchived: ChatScopePagination = !hasMoreArchived
    ? emptyScope()
    : prevPagination.archived.paged
      ? { ...prevPagination.archived, cursor: prevPagination.archived.cursor ?? headCursor }
      : { hasMore: true, cursor: headCursor, loading: prevPagination.archived.loading, paged: false };

  chatPaginationStore.set({
    ...prevPagination,
    archived: nextArchived,
    projectArchived: hasMoreArchived ? prevPagination.projectArchived : {},
    awaitingArchivedSync: false,
  });
}

/** Puts one changed row in place; a row the list does not hold joins at its
 *  recent-activity position, the order the sidebar shows. */
export function upsertChatRow(rows: ChatSummary[], row: ChatSummary): ChatSummary[] {
  if (rows.some((c) => c.id === row.id)) return rows.map((c) => (c.id === row.id ? row : c));
  const at = rows.findIndex((c) => byRecentActivity(row, c) <= 0);
  return at < 0 ? [...rows, row] : [...rows.slice(0, at), row, ...rows.slice(at)];
}

/** One pushed row (the `chat_row` frame). Before the first list there is no
 *  list to place it in. Only active user threads belong in the sidebar list. */
export function applyChatRow(row: ChatSummary): void {
  mutationSeq += 1;
  if (row.deleted) {
    deletedChatSeq.set(row.id, mutationSeq);
    updatedChatSeq.delete(row.id);
  } else {
    deletedChatSeq.delete(row.id);
    updatedChatSeq.set(row.id, { seq: mutationSeq, row });
  }
  if ((row.type ?? "user") === "user" && !row.deleted && !row.internal) {
    if (!row.archived) {
      hydratedChatRows.set(row.id, row);
      pagedArchivedRows.delete(row.id);
      archivedChatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => c.id !== row.id)));
      if (pagedActiveRows.has(row.id)) {
        pagedActiveRows.set(row.id, row);
      }
      chatsStore.update((prev) => (prev === null ? prev : upsertChatRow(prev, row)));
    } else {
      hydratedChatRows.set(row.id, row);
      pagedActiveRows.delete(row.id);
      chatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => c.id !== row.id)));
      if (pagedArchivedRows.has(row.id)) {
        pagedArchivedRows.set(row.id, row);
      }
      archivedChatsStore.update((prev) => (prev === null ? prev : upsertChatRow(prev, row)));
    }
  } else {
    hydratedChatRows.delete(row.id);
    pagedActiveRows.delete(row.id);
    chatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => c.id !== row.id)));
    if (row.deleted || row.internal) {
      pagedArchivedRows.delete(row.id);
      archivedChatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => c.id !== row.id)));
    }
  }
  chatStatusStore.update((prev) => ({ ...prev, ...statusFromThreads([row]) }));
}

/** Removes a chat from both active and archived stores + paged caches (after delete). */
export function removeChatRow(id: string): void {
  mutationSeq += 1;
  deletedChatSeq.set(id, mutationSeq);
  updatedChatSeq.delete(id);
  hydratedChatRows.delete(id);
  pagedActiveRows.delete(id);
  pagedArchivedRows.delete(id);
  chatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => c.id !== id)));
  archivedChatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => c.id !== id)));
}

/** Removes a chat from the active list + paged cache (after archive). */
export function removeActiveChatRow(id: string): void {
  const existing = chatsStore.get()?.find((c) => c.id === id) ?? pagedActiveRows.get(id);
  if (existing) {
    mutationSeq += 1;
    deletedChatSeq.delete(id);
    updatedChatSeq.set(id, { seq: mutationSeq, row: { ...existing, archived: true } });
  }
  pagedActiveRows.delete(id);
  chatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => c.id !== id)));
}

/** Removes a chat from the archived list + paged cache (after unarchive). */
export function removeArchivedChatRow(id: string): void {
  const existing = archivedChatsStore.get()?.find((c) => c.id === id) ?? pagedArchivedRows.get(id);
  if (existing) {
    mutationSeq += 1;
    deletedChatSeq.delete(id);
    updatedChatSeq.set(id, { seq: mutationSeq, row: { ...existing, archived: false } });
  }
  pagedArchivedRows.delete(id);
  archivedChatsStore.update((prev) => (prev === null ? prev : prev.filter((c) => c.id !== id)));
}

/** Reconciles an HTTP page response against authoritative socket updates and
 *  deletes received while the request was in flight. */
function reconcilePagedChats(
  incoming: ChatSummary[],
  startSeq: number,
  target: { archived: boolean; projectId?: string | null },
): ChatSummary[] {
  const result: ChatSummary[] = [];
  for (const row of incoming) {
    if ((deletedChatSeq.get(row.id) ?? 0) > startSeq) continue;
    const updated = updatedChatSeq.get(row.id);
    if (updated && updated.seq > startSeq) {
      if (Boolean(updated.row.archived) !== target.archived || updated.row.deleted) continue;
      if (target.projectId !== undefined && (updated.row.project_id ?? null) !== target.projectId) continue;
      result.push(updated.row);
    } else {
      result.push(row);
    }
  }
  return result;
}

function mergeRowsById(existing: ChatSummary[], incoming: ChatSummary[]): ChatSummary[] {
  if (incoming.length === 0) return existing;
  const byId = new Map(existing.map((c) => [c.id, c]));
  for (const row of incoming) {
    byId.set(row.id, row);
  }
  return [...byId.values()];
}

/** Loads the next server page of ungrouped active chats into `chatsStore`. */
export async function loadMoreRecentChats(): Promise<void> {
  const state = chatPaginationStore.get();
  if (!state.recent.hasMore || state.recent.loading) return;

  const cursor =
    state.recent.cursor ??
    cursorFromHead(
      (chatsStore.get() ?? []).filter((c) => !c.project_id),
      RECENT_PAGE_INITIAL,
    );
  if (!cursor) return;

  const gen = storeGeneration;
  const startSeq = mutationSeq;
  chatPaginationStore.update((prev) => ({
    ...prev,
    recent: { ...prev.recent, loading: true, failed: false },
  }));

  try {
    const page = await listChatsPage({
      ungroupedOnly: true,
      limit: RECENT_PAGE_STEP,
      beforeActivity: cursor.before_activity,
      beforeId: cursor.before_id,
    });
    if (gen !== storeGeneration) return;
    const rows = reconcilePagedChats(page.chats, startSeq, { archived: false, projectId: null });
    for (const row of rows) {
      pagedActiveRows.set(row.id, row);
    }
    chatsStore.update((prev) => mergeRowsById(prev ?? [], rows));
    chatStatusStore.update((prev) => ({ ...statusFromThreads(rows), ...prev }));
    chatPaginationStore.update((prev) => ({
      ...prev,
      recent: {
        hasMore: page.hasMore,
        cursor: page.nextCursor ?? prev.recent.cursor,
        loading: false,
        failed: false,
        paged: true,
      },
    }));
  } catch {
    if (gen !== storeGeneration) return;
    chatPaginationStore.update((prev) => ({
      ...prev,
      recent: { ...prev.recent, loading: false, failed: true },
    }));
    toast.error("Could not load more chats");
  }
}

/** Loads the next server page of active chats for one project into `chatsStore`. */
export async function loadMoreProjectChats(projectId: string): Promise<void> {
  const state = chatPaginationStore.get();
  const scope = state.projects[projectId];
  if (!scope?.hasMore || scope.loading) return;

  const cursor =
    scope.cursor ??
    cursorFromHead(
      (chatsStore.get() ?? []).filter((c) => c.project_id === projectId),
      PROJECT_PAGE_INITIAL,
    );
  if (!cursor) return;

  const gen = storeGeneration;
  const startSeq = mutationSeq;
  chatPaginationStore.update((prev) => ({
    ...prev,
    projects: {
      ...prev.projects,
      [projectId]: { ...(prev.projects[projectId] ?? scope), loading: true, failed: false },
    },
  }));

  try {
    const page = await listChatsPage({
      projectId,
      limit: PROJECT_PAGE_STEP,
      beforeActivity: cursor.before_activity,
      beforeId: cursor.before_id,
    });
    if (gen !== storeGeneration) return;
    const rows = reconcilePagedChats(page.chats, startSeq, { archived: false, projectId });
    for (const row of rows) {
      pagedActiveRows.set(row.id, row);
    }
    chatsStore.update((prev) => mergeRowsById(prev ?? [], rows));
    chatStatusStore.update((prev) => ({ ...statusFromThreads(rows), ...prev }));
    chatPaginationStore.update((prev) => ({
      ...prev,
      projects: {
        ...prev.projects,
        [projectId]: {
          hasMore: page.hasMore,
          cursor: page.nextCursor ?? prev.projects[projectId]?.cursor ?? cursor,
          loading: false,
          failed: false,
          paged: true,
        },
      },
    }));
  } catch {
    if (gen !== storeGeneration) return;
    chatPaginationStore.update((prev) => ({
      ...prev,
      projects: {
        ...prev.projects,
        [projectId]: { ...(prev.projects[projectId] ?? scope), loading: false, failed: true },
      },
    }));
    toast.error("Could not load more project chats");
  }
}

/** Loads the next server page of archived chats into `archivedChatsStore`. */
export async function loadMoreArchivedChats(): Promise<void> {
  const state = chatPaginationStore.get();
  if (!state.archived.hasMore || state.archived.loading) return;

  const cursor = state.archived.cursor ?? cursorFromHead(archivedChatsStore.get() ?? [], ARCHIVED_PAGE_INITIAL);
  if (!cursor) return;

  const gen = storeGeneration;
  const startSeq = mutationSeq;
  chatPaginationStore.update((prev) => ({
    ...prev,
    archived: { ...prev.archived, loading: true },
  }));

  try {
    const page = await listChatsPage({
      archived: true,
      limit: ARCHIVED_PAGE_STEP,
      beforeActivity: cursor.before_activity,
      beforeId: cursor.before_id,
    });
    if (gen !== storeGeneration) return;
    const rows = reconcilePagedChats(page.chats, startSeq, { archived: true });
    for (const row of rows) {
      pagedArchivedRows.set(row.id, row);
    }
    archivedChatsStore.update((prev) => mergeRowsById(prev ?? [], rows));
    chatPaginationStore.update((prev) => ({
      ...prev,
      archived: {
        hasMore: page.hasMore,
        cursor: page.nextCursor ?? prev.archived.cursor,
        loading: false,
        paged: true,
      },
    }));
  } catch {
    if (gen !== storeGeneration) return;
    chatPaginationStore.update((prev) => ({
      ...prev,
      archived: { ...prev.archived, loading: false },
    }));
    toast.error("Could not load more archived chats");
  }
}

/** Loads the next server page of archived chats for one project into `archivedChatsStore`. */
export async function loadMoreProjectArchivedChats(projectId: string): Promise<void> {
  const state = chatPaginationStore.get();
  const scope = state.projectArchived[projectId];
  if (scope?.loading) return;
  if (scope?.paged && !scope.hasMore) return;
  if (!scope?.paged && !state.archived.hasMore) return;

  const gen = storeGeneration;
  const startSeq = mutationSeq;
  const cursor = scope?.paged ? scope.cursor : null;
  chatPaginationStore.update((prev) => ({
    ...prev,
    projectArchived: {
      ...prev.projectArchived,
      [projectId]: {
        hasMore: scope?.hasMore ?? prev.archived.hasMore,
        cursor: cursor ?? null,
        loading: true,
        paged: scope?.paged ?? false,
      },
    },
  }));

  try {
    const page = await listChatsPage({
      projectId,
      archived: true,
      limit: PROJECT_PAGE_STEP,
      ...(cursor ? { beforeActivity: cursor.before_activity, beforeId: cursor.before_id } : {}),
    });
    if (gen !== storeGeneration) return;
    const rows = reconcilePagedChats(page.chats, startSeq, { archived: true, projectId });
    for (const row of rows) {
      pagedArchivedRows.set(row.id, row);
    }
    archivedChatsStore.update((prev) => mergeRowsById(prev ?? [], rows));
    chatPaginationStore.update((prev) => ({
      ...prev,
      projectArchived: {
        ...prev.projectArchived,
        [projectId]: {
          hasMore: page.hasMore,
          cursor: page.nextCursor ?? prev.projectArchived[projectId]?.cursor ?? cursor,
          loading: false,
          paged: true,
        },
      },
    }));
  } catch {
    if (gen !== storeGeneration) return;
    chatPaginationStore.update((prev) => ({
      ...prev,
      projectArchived: {
        ...prev.projectArchived,
        [projectId]: {
          hasMore: scope?.hasMore ?? prev.archived.hasMore,
          cursor: cursor ?? null,
          loading: false,
          paged: scope?.paged ?? false,
        },
      },
    }));
    toast.error("Could not load archived project chats");
  }
}

/** Moves a chat's recent-activity stamp forward, never back: a replayed or
 *  stale batch must not regress what a newer lane already set. */
export function bumpChatActivity(chatId: string, activity: string): void {
  chatsStore.update((prev) => {
    const row = prev?.find((c) => c.id === chatId);
    if (!row) return prev;
    if (row.last_activity_at !== undefined && Date.parse(row.last_activity_at) >= Date.parse(activity)) return prev;
    return prev!.map((c) => (c.id === chatId ? { ...c, last_activity_at: activity } : c));
  });
}

export function setSubagentTree(chatId: string, nodes: ChatSubagentNode[]): void {
  subagentTreesStore.update((prev) => applySubagentTree(prev, chatId, nodes));
}

/** A reconnect makes every cached tree suspect: a run can finish while the
 *  socket is down and no tree push arrives. The bracket and NOTIFY re-push
 *  live trees; the list's working flag is the fallback until then. */
export function resetSubagentTrees(): void {
  subagentTreesStore.set(clearSubagentTrees());
}

/** A row as the sidebar shows it: its flags come from the chat's status
 *  entry, never the row's own copy (the copy only seeded the entry). */
export function sidebarRow(c: ChatSummary, status: ChatStatus, trees: Record<string, ChatSubagentNode[]>): ChatSummary {
  const entry = status[c.id] ?? c;
  return { ...c, generating: !!entry.generating, unread: !!entry.unread, working: workingForChat(entry, trees[c.id]) };
}

/** The sidebar’s active and archived rows with live status. */
export function useSidebarRows() {
  const chats = chatsStore.use();
  const archivedChats = archivedChatsStore.use();
  const status = chatStatusStore.use();
  const trees = subagentTreesStore.use();
  const grouping = useMemo(
    () => sidebarGrouping(chats === null ? null : chats.map((c) => sidebarRow(c, status, trees))),
    [chats, status, trees],
  );
  const archivedRows = useMemo(
    () => archivedChats?.map((c) => sidebarRow(c, status, trees)) ?? null,
    [archivedChats, status, trees],
  );
  return { chats, grouping, archivedRows };
}
