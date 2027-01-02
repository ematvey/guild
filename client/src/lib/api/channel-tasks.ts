// Tasks REST API client: first-class tasks across global `/tasks`, projects,
// and channels, plus legacy channel-scoped helpers.

import type { ChannelTask as WireChannelTask, ChannelTaskStatus } from "@guild/wire/rest";
import { request } from "./request";
import type { SwarmInstance, SwarmStatus } from "./swarms";

export type ChannelTaskAssigneeType = "member" | "profile" | "swarm" | null;

export interface ChannelTask extends Omit<WireChannelTask, "assignee_type"> {
  assignee_type: ChannelTaskAssigneeType;
  swarm_instance_id?: string | null;
  swarm_instance_slug?: string;
}

export type { ChannelTaskStatus };

export interface CreateChannelTaskRequest {
  title: string;
  description?: string;
  status?: ChannelTaskStatus;
  channel_id?: string | null;
  project_id?: string | null;
  owner_user_id?: string | null;
  reviewer_user_id?: string | null;
  assignee_type?: ChannelTaskAssigneeType;
  assignee_id?: string | null;
  parent_task_id?: string | null;
  blocked_by_task_id?: string | null;
  source_message_id?: string | null;
  position?: number;
}

export interface UpdateChannelTaskRequest {
  expected_claim_version?: number;
  title?: string;
  description?: string;
  status?: ChannelTaskStatus;
  channel_id?: string | null;
  project_id?: string | null;
  owner_user_id?: string | null;
  reviewer_user_id?: string | null;
  assignee_type?: ChannelTaskAssigneeType;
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
export async function updateTask(taskId: string, patch: UpdateChannelTaskRequest): Promise<ChannelTask> {
  return request<ChannelTask>("PATCH", `/api/v1/tasks/${encodeURIComponent(taskId)}`, patch);
}

/** Deletes a task. */
export async function deleteTask(taskId: string): Promise<void> {
  await request<{ ok: boolean }>("DELETE", `/api/v1/tasks/${encodeURIComponent(taskId)}`);
}

/** Atomically claims a queued task (throws 409 ApiError if already claimed). */
export async function claimTask(taskId: string, expectedClaimVersion?: number): Promise<ChannelTask> {
  const body = expectedClaimVersion !== undefined ? { expected_claim_version: expectedClaimVersion } : undefined;
  return request<ChannelTask>("POST", `/api/v1/tasks/${encodeURIComponent(taskId)}/claim`, body);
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

export type ColumnWorkflowTrigger = "on_enter" | "on_create" | "on_enter_or_create" | "on_comment";

export type ColumnWorkflowExecutionMode = "auto_claim" | "spawn_swarm_worker" | "notify_only";

export interface ColumnWorkflowRule {
  id: string;
  profile_id: string;
  enabled: boolean;
  trigger: ColumnWorkflowTrigger;
  condition_unassigned_only: boolean;
  condition_title_contains: string;
  condition_source_status: string;
  execution_mode: ColumnWorkflowExecutionMode;
  auto_move_to_status: string;
  instructions: string;
}

export interface BoardStatus {
  id?: string;
  slug: string;
  label: string;
  description?: string;
  color: string;
  position: number;
  listener_profile_ids: string[];
  listeners: BoardStatusListener[];
  workflow_rules?: ColumnWorkflowRule[];
}

export interface UpsertBoardStatusRequest {
  slug?: string;
  label: string;
  description?: string;
  color?: string;
  position?: number;
  listener_profile_ids?: string[];
  workflow_rules?: ColumnWorkflowRule[];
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
export async function upsertBoardStatus(channelId: string, input: UpsertBoardStatusRequest): Promise<BoardStatus[]> {
  const res = await request<{ statuses?: BoardStatus[] }>(
    "PUT",
    `/api/v1/channels/${encodeURIComponent(channelId)}/board-statuses`,
    input,
  );
  return res?.statuses ?? [];
}

/** Deletes a custom board status column (moving any cards in it back to Queued). */
export async function deleteBoardStatus(channelId: string, slug: string): Promise<BoardStatus[]> {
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
  parent_comment_id?: string | null;
  sender_handle?: string;
  body: string;
  created_at: string;
}

export type TaskSwarmStatus = SwarmStatus;

/** Lists activity events and comments for a task. */
export async function listTaskComments(taskId: string): Promise<TaskComment[]> {
  const res = await request<{ comments?: TaskComment[] } | TaskComment[]>(
    "GET",
    `/api/v1/tasks/${encodeURIComponent(taskId)}/comments`,
  );
  if (Array.isArray(res)) return res;
  return res?.comments ?? [];
}

/** Posts a new comment (or threaded reply) on a task's Message Board. */
export async function postTaskComment(
  taskId: string,
  body: string,
  parentCommentId?: string | null,
): Promise<TaskComment> {
  const payload: { body: string; parent_comment_id?: string } = { body };
  if (parentCommentId) payload.parent_comment_id = parentCommentId;
  return request<TaskComment>("POST", `/api/v1/tasks/${encodeURIComponent(taskId)}/comments`, payload);
}

/** Loads the unified SwarmInstance linked to a task (or null if unassigned). */
export async function getTaskSwarm(
  taskId: string,
  opts?: { includeDormant?: boolean; limit?: number },
): Promise<SwarmInstance | null> {
  const qs = new URLSearchParams();
  if (opts?.includeDormant) qs.set("include_dormant", "1");
  if (opts?.limit && opts.limit > 0) qs.set("limit", String(opts.limit));
  const suffix = qs.size > 0 ? `?${qs.toString()}` : "";
  const res = await request<SwarmInstance & { id?: string }>(
    "GET",
    `/api/v1/tasks/${encodeURIComponent(taskId)}/swarm${suffix}`,
  );
  if (!res || !res.id) return null;
  return res;
}

/** Explicit review sign-off: Approve & Complete or Request Changes (waking the team). */
export async function reviewTask(
  taskId: string,
  action: "approve" | "request_changes",
  feedback?: string,
): Promise<ChannelTask> {
  return request<ChannelTask>("POST", `/api/v1/tasks/${encodeURIComponent(taskId)}/review`, {
    action,
    feedback: feedback ?? "",
  });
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
export async function createChannelTask(channelId: string, req: CreateChannelTaskRequest): Promise<ChannelTask> {
  return request<ChannelTask>("POST", `/api/v1/channels/${encodeURIComponent(channelId)}/tasks`, req);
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

export interface ChannelBoardSummary {
  id: string;
  name: string;
  board_key?: string;
}

/** Fetches the current Jira-style board code (e.g. "RES", "FAC") for a channel. */
export async function getChannelBoardKey(channelId: string): Promise<string> {
  const ch = await request<ChannelBoardSummary>("GET", `/api/v1/channels/${encodeURIComponent(channelId)}`);
  return ch?.board_key ?? "";
}

/** Updates a channel's Jira-style board code (uppercase alphanumeric, 2–10 chars). */
export async function updateChannelBoardKey(channelId: string, boardKey: string): Promise<ChannelBoardSummary> {
  return request<ChannelBoardSummary>("PATCH", `/api/v1/channels/${encodeURIComponent(channelId)}`, {
    board_key: boardKey,
  });
}

export async function markTaskMentionRead(taskId: string, commentId: string): Promise<void> {
  await request<void>(
    "POST",
    `/api/v1/tasks/${encodeURIComponent(taskId)}/comments/${encodeURIComponent(commentId)}/read`,
    {},
  );
}
