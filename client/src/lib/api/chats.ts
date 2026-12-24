// Chat reads and writes: the sidebar lists, the thread turns (send, stop,
// stop-and-send, withdraw, compact), attachments, and the chat's agent binding.

import { HAS_ENGINE } from "../session";
import { clientId, machineId } from "../machine-rpc";
import type { MessageAttachmentMeta } from "../thread-events";
import type {
  Chat,
  ChatTree,
  SpaceRef,
  SubagentNode,
  ThreadSearchHit,
  ThreadSearchResponse,
  ThreadType,
  UpdateChatRequest,
} from "@guild/wire/rest";
import { ApiError, request, requestResponse } from "./request";

const thread = (chatId: string) => `/api/v1/threads/${encodeURIComponent(chatId)}`;

/** The client identity header every turn command carries. */
const clientHeaders = (): Record<string, string> => ({ "x-guild-client-id": clientId() });

/** True for the 409 the server answers when a turn command lost its race
 *  (nothing generating, already placed). */
const conflict = (error: unknown): error is ApiError => error instanceof ApiError && error.status === 409;

/** An authed binary read as a blob URL; null when it cannot be read. */
async function blobUrl(path: string): Promise<string | null> {
  try {
    const res = await requestResponse("GET", path);
    return URL.createObjectURL(await res.blob());
  } catch {
    return null;
  }
}

/** One sidebar row: the wire `Chat`. The wire omits `title` when the chat
 *  has none; render it with a fallback. */
export type ChatSummary = Chat;

/** The three kinds of thread. Archiving and deletion are flags, not types. */
export type { ThreadType };

/** One chat's place in the thread tree: its type, flags, run status, parent
 *  and origin. The member socket pushes it (`chat_tree`). */
export type { ChatTree };

/** One node of the chat's thread subtree, with its latest run status. */
export type ChatSubagentNode = SubagentNode;

/** One full-text or title hit returned by `GET /api/v1/threads/search`. */
export type { ThreadSearchHit, ThreadSearchResponse };

export interface SearchThreadsOptions {
  limit?: number;
  projectId?: string;
  after?: string;
  before?: string;
  signal?: AbortSignal;
}

/** Full-text and title search across the caller's non-deleted threads. */
export async function searchThreads(query: string, opts: SearchThreadsOptions = {}): Promise<ThreadSearchResponse> {
  const params = new URLSearchParams({ q: query });
  if (opts.limit !== undefined) params.set("limit", String(opts.limit));
  if (opts.projectId) params.set("project_id", opts.projectId);
  if (opts.after) params.set("after", opts.after);
  if (opts.before) params.set("before", opts.before);
  const res = await request<ThreadSearchResponse>(
    "GET",
    `/api/v1/threads/search?${params.toString()}`,
    undefined,
    opts.signal ? { signal: opts.signal } : {},
  );
  return {
    hits: res?.hits ?? [],
    truncated: Boolean(res?.truncated),
  };
}

/** The caller's active chats; null when the list cannot be read (distinct
 *  from a legitimately empty list). */
export async function listChats(): Promise<ChatSummary[] | null> {
  try {
    const v = await request<{ chats?: ChatSummary[] }>("GET", "/api/v1/threads");
    return v?.chats ?? [];
  } catch {
    return null;
  }
}

export interface ChatListCursor {
  before_activity: string;
  before_id: string;
}

export interface ListChatsPageOptions {
  archived?: boolean;
  /** Filter to one project's threads (UUID). Mutually exclusive with `ungroupedOnly`. */
  projectId?: string;
  /** Filter to ungrouped threads (`project_id=none`). */
  ungroupedOnly?: boolean;
  limit: number;
  beforeActivity?: string;
  beforeId?: string;
}

export interface ChatListPage {
  chats: ChatSummary[];
  hasMore: boolean;
  nextCursor: ChatListCursor | null;
}

/** Loads one server-paginated slice of threads for sidebar "Show more". */
export async function listChatsPage(opts: ListChatsPageOptions): Promise<ChatListPage> {
  const params = new URLSearchParams();
  if (opts.archived) params.set("archived", "1");
  if (opts.ungroupedOnly) params.set("project_id", "none");
  else if (opts.projectId) params.set("project_id", opts.projectId);
  params.set("limit", String(opts.limit));
  if (opts.beforeActivity) params.set("before_activity", opts.beforeActivity);
  if (opts.beforeId) params.set("before_id", opts.beforeId);
  const res = await request<{
    chats?: ChatSummary[];
    has_more?: boolean;
    next_cursor?: ChatListCursor | null;
  }>("GET", `/api/v1/threads?${params.toString()}`);
  return {
    chats: res?.chats ?? [],
    hasMore: Boolean(res?.has_more),
    nextCursor: res?.next_cursor ?? null,
  };
}

/// Renames and/or archives a chat. Archived chats drop out of `listChats`
/// but direct links still resolve; `archived: false` unarchives.
export async function reorderSidebarPin(id: string, anchorId: string, after: boolean): Promise<void> {
  await request("POST", `/api/v1/sidebar/pins/${encodeURIComponent(id)}/order`, { anchor_id: anchorId, after });
}

export async function updateChat(id: string, patch: UpdateChatRequest): Promise<void> {
  await request<unknown>("PATCH", thread(id), patch);
}

/** Moves an idle thread into a Project, or removes it from its current Project (`null`). */
export async function setChatProject(id: string, projectId: string | null): Promise<ChatSummary> {
  return request<ChatSummary>("POST", `${thread(id)}/project`, { project_id: projectId });
}

/** Soft-deletes a chat. The thread leaves every list; its transcript stays.
 *  Deletion is separate from archiving and cannot be undone in the app. */
export async function deleteChat(id: string): Promise<void> {
  await request<unknown>("DELETE", thread(id));
}

let pendingThreadProfileId: string | null = null;

/** Sets the execution profile id used by the next scratch-thread `createChat` call
 *  when the caller does not pass an explicit `profileId`. */
export function setPendingThreadProfileId(profileId: string | null): void {
  pendingThreadProfileId = profileId;
}

/** Creates a chat; null when the server refuses it. */
export async function createChat(
  title: string,
  projectId?: string | null,
  profileId?: string | null,
): Promise<string | null> {
  const effectiveProfileId = profileId !== undefined ? profileId : pendingThreadProfileId;
  try {
    const v = await request<{ id?: string }>("POST", "/api/v1/threads", {
      title,
      ...(projectId ? { project_id: projectId } : {}),
      ...(effectiveProfileId ? { profile_id: effectiveProfileId } : {}),
    });
    return v?.id ?? null;
  } catch {
    return null;
  }
}

export async function uploadAttachment(chatId: string, file: File): Promise<MessageAttachmentMeta> {
  const query = `filename=${encodeURIComponent(file.name)}&content_type=${encodeURIComponent(file.type || "application/octet-stream")}`;
  const res = await requestResponse("POST", `${thread(chatId)}/attachments?${query}`, { body: file });
  return (await res.json()) as MessageAttachmentMeta;
}

/** Fetches an attachment as a blob URL for thumbnails/downloads (authed). */
export function attachmentBlobUrl(id: string): Promise<string | null> {
  return blobUrl(`/api/v1/attachments/${encodeURIComponent(id)}`);
}

const ATTACHMENT_BLOB_CACHE_MAX = 64;
const attachmentBlobCache = new Map<string, string>();
const attachmentBlobRefs = new Map<string, number>();
const attachmentBlobPendingRevoke = new Map<string, string>();
const attachmentBlobInflight = new Map<string, Promise<string | null>>();
let attachmentBlobCacheGen = 0;

function evictOldestAttachmentBlob(): void {
  while (attachmentBlobCache.size >= ATTACHMENT_BLOB_CACHE_MAX) {
    const oldest = attachmentBlobCache.keys().next().value;
    if (oldest === undefined) break;
    const stale = attachmentBlobCache.get(oldest);
    attachmentBlobCache.delete(oldest);
    if (stale) {
      if ((attachmentBlobRefs.get(oldest) ?? 0) > 0) {
        attachmentBlobPendingRevoke.set(oldest, stale);
      } else {
        URL.revokeObjectURL(stale);
      }
    }
  }
}

/** Synchronous lookup of a cached attachment blob URL (null when not yet loaded). */
export function peekCachedAttachmentBlobUrl(id: string): string | null {
  const hit = attachmentBlobCache.get(id);
  if (hit !== undefined) {
    attachmentBlobCache.delete(id);
    attachmentBlobCache.set(id, hit);
    return hit;
  }
  const deferred = attachmentBlobPendingRevoke.get(id);
  if (deferred !== undefined) {
    // Re-promote back into the LRU while still alive.
    attachmentBlobPendingRevoke.delete(id);
    evictOldestAttachmentBlob();
    attachmentBlobCache.set(id, deferred);
    return deferred;
  }
  return null;
}

/** Retains a cached attachment blob URL for a mounted consumer so LRU eviction
 *  defers `URL.revokeObjectURL` until the last consumer unmounts. */
export function retainCachedAttachmentBlobUrl(id: string): () => void {
  attachmentBlobRefs.set(id, (attachmentBlobRefs.get(id) ?? 0) + 1);
  let released = false;
  return () => {
    if (released) return;
    released = true;
    const next = (attachmentBlobRefs.get(id) ?? 1) - 1;
    if (next > 0) {
      attachmentBlobRefs.set(id, next);
      return;
    }
    attachmentBlobRefs.delete(id);
    const stale = attachmentBlobPendingRevoke.get(id);
    if (stale !== undefined) {
      attachmentBlobPendingRevoke.delete(id);
      URL.revokeObjectURL(stale);
    }
  };
}

/** Fetches and caches an attachment blob URL (deduplicated across inline images
 *  and thumbnails, avoiding flicker/collapse when a streamed block commits).
 *  Callers must use `retainCachedAttachmentBlobUrl` while rendering and must
 *  NOT revoke the returned URL directly. */
export function cachedAttachmentBlobUrl(id: string): Promise<string | null> {
  const hit = peekCachedAttachmentBlobUrl(id);
  if (hit !== null) return Promise.resolve(hit);
  const existing = attachmentBlobInflight.get(id);
  if (existing) return existing;
  const gen = attachmentBlobCacheGen;
  const req = attachmentBlobUrl(id)
    .then((url) => {
      if (gen !== attachmentBlobCacheGen) {
        if (url) URL.revokeObjectURL(url);
        return null;
      }
      if (url) {
        evictOldestAttachmentBlob();
        attachmentBlobCache.set(id, url);
      }
      return url;
    })
    .finally(() => {
      if (attachmentBlobInflight.get(id) === req) {
        attachmentBlobInflight.delete(id);
      }
    });
  attachmentBlobInflight.set(id, req);
  return req;
}

/** Revokes and clears all cached attachment blob URLs (e.g. on sign-out/tests). */
export function clearAttachmentBlobCache(): void {
  attachmentBlobCacheGen += 1;
  for (const url of attachmentBlobCache.values()) {
    URL.revokeObjectURL(url);
  }
  for (const url of attachmentBlobPendingRevoke.values()) {
    URL.revokeObjectURL(url);
  }
  attachmentBlobCache.clear();
  attachmentBlobPendingRevoke.clear();
  attachmentBlobRefs.clear();
  attachmentBlobInflight.clear();
}

/** Fetches a tool artifact as a blob URL for the download card
 * (authed, same mechanism as attachmentBlobUrl). */
export function toolArtifactBlobUrl(id: string): Promise<string | null> {
  return blobUrl(`/api/v1/tool_artifacts/${encodeURIComponent(id)}`);
}

/// Sends a chat command over HTTP. The member WebSocket delivers every
/// resulting content. The JSON acknowledgment only confirms submission.
/// The hosted runtime accepts busy-thread sends into the server queue and
/// delivers them once the active turn settles.
export async function sendChatNoStream(
  chatId: string,
  model: string | undefined,
  prompt: string,
  attachmentIds: string[] = [],
  projectId?: string | null,
  messageId?: string,
  sendMode?: "queue" | "stop_and_send",
  skillsIndex?: string,
  projectInstructions?: string,
  kagentAgentUid?: string,
  spaceRefs?: SpaceRef[],
): Promise<void> {
  let acknowledgment: { accepted?: boolean } | undefined;
  try {
    acknowledgment = await request<{ accepted?: boolean }>(
      "POST",
      `${thread(chatId)}/turns`,
      {
        user_message_id: messageId,
        kagent_agent_uid: kagentAgentUid,
        model,
        messages: [{ role: "user", content: prompt }],
        // Tools are declared for every client: desktop turns dispatch to the
        // bound machine, browser turns fall back to the server-side per-chat
        // sandbox.
        client_tools: true,
        attachment_ids: attachmentIds,
        project_id: projectId || undefined,
        send_mode: sendMode,
        skills_index: skillsIndex || undefined,
        agents_md: projectInstructions || undefined,
        ...(spaceRefs && spaceRefs.length > 0 ? { space_refs: spaceRefs } : {}),
      },
      {
        headers: { ...clientHeaders(), ...(HAS_ENGINE ? { "x-guild-machine-id": machineId() } : {}) },
        // A hung connection (proxy, tunnel, stalled body) must surface as an
        // error block. Delivery may already have committed; retries must
        // reuse the same user_message_id and immutable payload.
        signal: AbortSignal.timeout(30_000),
      },
    );
  } catch (e) {
    if (e instanceof DOMException && e.name === "TimeoutError") {
      throw new ApiError("timeout", "send timed out — delivery is unknown; retry this send to check or complete it", 0);
    }
    throw e;
  }
  if (acknowledgment?.accepted !== true) throw new ApiError("not_accepted", "Chat command was not accepted", 200);
}

/// Stops the chat's in-flight turn. The delivered prefix stays in history
/// (persisted as an interrupted assistant event). Resolves false on 409
/// (nothing generating — the turn already ended between the caller's
/// render and the click) so the caller lifts its optimistic stopping state
/// at once; true when the server accepted the stop.
export async function stopChat(chatId: string): Promise<boolean> {
  try {
    await request<unknown>("POST", `${thread(chatId)}/stop`, undefined, { headers: clientHeaders() });
    return true;
  } catch (e) {
    if (conflict(e)) return false;
    throw e;
  }
}

/** Promote an existing queued input to cancel the active turn and dispatch next. */
export async function stopAndSendQueued(
  chatId: string,
  messageId: string,
): Promise<"stopping_and_sending" | "pending" | "placed"> {
  try {
    await request<unknown>(
      "POST",
      `${thread(chatId)}/pending/${encodeURIComponent(messageId)}/stop-and-send`,
      undefined,
      { headers: clientHeaders() },
    );
    return "stopping_and_sending";
  } catch (e) {
    if (conflict(e)) return e.code === "not_admitted" ? "pending" : "placed";
    throw e;
  }
}

/** Withdraws one queued (not yet placed) mid-turn send — the queued-chip
 *  trash button. False = it just got placed (409): refresh, the message is
 *  already transitioning to a delivered transcript bubble. */
export async function withdrawQueued(chatId: string, messageId: string): Promise<boolean> {
  try {
    await request<unknown>("DELETE", `${thread(chatId)}/pending/${encodeURIComponent(messageId)}`, undefined, {
      headers: clientHeaders(),
    });
    return true;
  } catch (e) {
    if (conflict(e)) return false;
    throw e;
  }
}

function isValidCompactionTaskId(taskId: unknown): boolean {
  if (typeof taskId === "number") return Number.isSafeInteger(taskId) && taskId >= 1;
  if (typeof taskId === "string") return taskId.trim().length > 0;
  return false;
}

/** Starts or completes a manual compaction. Returns `{ started: true, seq?, compacted? }`
 *  when the server accepted or completed compaction, or `{ started: false, confirmedNotNeeded: true, reason? }`
 *  only when the server explicitly confirmed no compaction was needed or did not compact. */
export async function compactChat(
  chatId: string,
): Promise<
  | { started: true; seq?: number; compacted?: boolean }
  | { started: false; confirmedNotNeeded: boolean; reason?: string }
> {
  const res = await request<{
    ok?: boolean;
    task_id?: number | string | null;
    seq?: number;
    needed?: boolean;
    compacted?: boolean;
    status?: string;
    reason?: string;
  }>("POST", `${thread(chatId)}/compact`, undefined, {
    headers: clientHeaders(),
  });
  const reason = typeof res.reason === "string" && res.reason.trim() !== "" ? res.reason.trim() : undefined;
  const isNoop =
    res.needed === false ||
    res.status === "not_needed" ||
    res.status === "no_op" ||
    res.status === "noop" ||
    (res.ok === false && res.compacted === false);
  if (isNoop) {
    return { started: false, confirmedNotNeeded: true, ...(reason !== undefined ? { reason } : {}) };
  }
  const isCompacted = res.compacted === true || res.status === "compacted";
  if (res.task_id === null && !isCompacted) {
    return { started: false, confirmedNotNeeded: true, ...(reason !== undefined ? { reason } : {}) };
  }
  if (res.task_id !== undefined && res.task_id !== null) {
    const emptySyncTaskId = isCompacted && res.task_id === "";
    if (!emptySyncTaskId && !isValidCompactionTaskId(res.task_id)) {
      throw new ApiError("invalid_response", "Invalid compaction task response", 200);
    }
  }
  return {
    started: true,
    ...(typeof res.seq === "number" ? { seq: res.seq } : {}),
    ...(isCompacted ? { compacted: true } : {}),
  };
}
