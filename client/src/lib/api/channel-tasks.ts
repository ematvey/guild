// Tasks REST API client: first-class tasks across global `/tasks`, projects,
// and channels, plus legacy channel-scoped helpers.

import type { ChannelTask, ChannelTaskStatus } from "@guild/wire/rest";
import { request } from "./request";

export type { ChannelTask, ChannelTaskStatus };

export interface CreateChannelTaskRequest {
  title: string;
  description?: string;
  status?: ChannelTaskStatus;
  channel_id?: string | null;
  project_id?: string | null;
  assignee_type?: "member" | "profile" | null;
  assignee_id?: string | null;
  parent_task_id?: string | null;
  blocked_by_task_id?: string | null;
  source_message_id?: string | null;
  position?: number;
}

export interface UpdateChannelTaskRequest {
  title?: string;
  description?: string;
  status?: ChannelTaskStatus;
  channel_id?: string | null;
  project_id?: string | null;
  assignee_type?: "member" | "profile" | null;
  assignee_id?: string | null;
  parent_task_id?: string | null;
  blocked_by_task_id?: string | null;
  position?: number;
}

export interface ListTasksParams {
  channelId?: string;
  projectId?: string;
  status?: ChannelTaskStatus;
  mine?: boolean;
  needsReview?: boolean;
}

/** Lists tasks visible to the caller, optionally filtered by channel, project, or status. */
export async function listAllTasks(params?: ListTasksParams): Promise<ChannelTask[]> {
  const qs = new URLSearchParams();
  if (params?.channelId) qs.set("channel_id", params.channelId);
  if (params?.projectId) qs.set("project_id", params.projectId);
  if (params?.status) qs.set("status", params.status);
  if (params?.mine) qs.set("mine", "true");
  if (params?.needsReview) qs.set("needs_review", "true");
  const suffix = qs.size > 0 ? `?${qs.toString()}` : "";
  const res = await request<{ tasks?: ChannelTask[] }>("GET", `/api/v1/tasks${suffix}`);
  return res?.tasks ?? [];
}

/** Creates a new first-class task (standalone, project-linked, or channel-linked). */
export async function createTask(input: CreateChannelTaskRequest): Promise<ChannelTask> {
  return request<ChannelTask>("POST", "/api/v1/tasks", input);
}

/** Updates fields on an existing task. */
export async function updateTask(
  taskId: string,
  patch: UpdateChannelTaskRequest,
): Promise<ChannelTask> {
  return request<ChannelTask>("PATCH", `/api/v1/tasks/${encodeURIComponent(taskId)}`, patch);
}

/** Deletes a task. */
export async function deleteTask(taskId: string): Promise<void> {
  await request<{ ok: boolean }>("DELETE", `/api/v1/tasks/${encodeURIComponent(taskId)}`);
}

/** Atomically claims a queued task (throws 409 ApiError if already claimed). */
export async function claimTask(
  taskId: string,
  expectedClaimVersion?: number,
): Promise<ChannelTask> {
  const body =
    expectedClaimVersion !== undefined
      ? { expected_claim_version: expectedClaimVersion }
      : undefined;
  return request<ChannelTask>(
    "POST",
    `/api/v1/tasks/${encodeURIComponent(taskId)}/claim`,
    body,
  );
}

/** Triggers a run for a task assigned to an Execution Profile. */
export async function runTask(taskId: string): Promise<ChannelTask> {
  return request<ChannelTask>("POST", `/api/v1/tasks/${encodeURIComponent(taskId)}/run`);
}

export interface BoardStatusListener {
  id: string;
  slug: string;
  label: string;
}

export interface BoardStatus {
  id?: string;
  slug: string;
  label: string;
  color: string;
  position: number;
  listener_profile_ids: string[];
  listeners: BoardStatusListener[];
}

export interface UpsertBoardStatusRequest {
  slug?: string;
  label: string;
  color?: string;
  position?: number;
  listener_profile_ids: string[];
}

/** Lists workflow statuses and attached listening agents for a channel board. */
export async function listBoardStatuses(channelId: string): Promise<BoardStatus[]> {
  const res = await request<{ statuses?: BoardStatus[] }>(
    "GET",
    `/api/v1/channels/${encodeURIComponent(channelId)}/board-statuses`,
  );
  return res?.statuses ?? [];
}

/** Creates or updates a board status column and its listening agent profiles. */
export async function upsertBoardStatus(
  channelId: string,
  input: UpsertBoardStatusRequest,
): Promise<BoardStatus[]> {
  const res = await request<{ statuses?: BoardStatus[] }>(
    "PUT",
    `/api/v1/channels/${encodeURIComponent(channelId)}/board-statuses`,
    input,
  );
  return res?.statuses ?? [];
}

/** Deletes a custom board status column (moving any cards in it back to Queued). */
export async function deleteBoardStatus(
  channelId: string,
  slug: string,
): Promise<BoardStatus[]> {
  const res = await request<{ statuses?: BoardStatus[] }>(
    "DELETE",
    `/api/v1/channels/${encodeURIComponent(channelId)}/board-statuses/${encodeURIComponent(slug)}`,
  );
  return res?.statuses ?? [];
}

export interface TaskComment {
  id: string;
  task_id: string;
  kind: "comment" | "event";
  author_user_id: string | null;
  author_profile_id: string | null;
  author_label: string;
  author_avatar_url: string | null;
  body: string;
  created_at: string;
}

/** Lists activity events and comments for a task. */
export async function listTaskComments(taskId: string): Promise<TaskComment[]> {
  const res = await request<{ comments?: TaskComment[] } | TaskComment[]>(
    "GET",
    `/api/v1/tasks/${encodeURIComponent(taskId)}/comments`,
  );
  if (Array.isArray(res)) return res;
  return res?.comments ?? [];
}

/** Posts a new comment on a task. */
export async function postTaskComment(taskId: string, body: string): Promise<TaskComment> {
  return request<TaskComment>(
    "POST",
    `/api/v1/tasks/${encodeURIComponent(taskId)}/comments`,
    { body },
  );
}

/** Lists all tasks for a channel. */
export async function listChannelTasks(channelId: string): Promise<ChannelTask[]> {
  const res = await request<{ tasks?: ChannelTask[] }>(
    "GET",
    `/api/v1/channels/${encodeURIComponent(channelId)}/tasks`,
  );
  return res?.tasks ?? [];
}

/** Creates a new task in a channel. */
export async function createChannelTask(
  channelId: string,
  req: CreateChannelTaskRequest,
): Promise<ChannelTask> {
  return request<ChannelTask>(
    "POST",
    `/api/v1/channels/${encodeURIComponent(channelId)}/tasks`,
    req,
  );
}

/** Updates fields on an existing channel task. */
export async function updateChannelTask(
  channelId: string,
  taskId: string,
  patch: UpdateChannelTaskRequest,
): Promise<ChannelTask> {
  return request<ChannelTask>(
    "PATCH",
    `/api/v1/channels/${encodeURIComponent(channelId)}/tasks/${encodeURIComponent(taskId)}`,
    patch,
  );
}

/** Deletes a task from a channel. */
export async function deleteChannelTask(channelId: string, taskId: string): Promise<void> {
  await request<{ ok: boolean }>(
    "DELETE",
    `/api/v1/channels/${encodeURIComponent(channelId)}/tasks/${encodeURIComponent(taskId)}`,
  );
}

/** Atomically claims a queued task (throws 409 ApiError if already claimed). */
export async function claimChannelTask(channelId: string, taskId: string): Promise<ChannelTask> {
  return request<ChannelTask>(
    "POST",
    `/api/v1/channels/${encodeURIComponent(channelId)}/tasks/${encodeURIComponent(taskId)}/claim`,
  );
}

/** Triggers a run for a task assigned to an Execution Profile. */
export async function runChannelTask(channelId: string, taskId: string): Promise<ChannelTask> {
  return request<ChannelTask>(
    "POST",
    `/api/v1/channels/${encodeURIComponent(channelId)}/tasks/${encodeURIComponent(taskId)}/run`,
  );
}
