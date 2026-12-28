// Channel Tasks REST API client: per-channel Kanban task boards and agent runs.

import type { ChannelTask, ChannelTaskStatus } from "@guild/wire/rest";
import { request } from "./request";

export type { ChannelTask, ChannelTaskStatus };

export interface CreateChannelTaskRequest {
  title: string;
  description?: string;
  status?: ChannelTaskStatus;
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
  assignee_type?: "member" | "profile" | null;
  assignee_id?: string | null;
  parent_task_id?: string | null;
  blocked_by_task_id?: string | null;
  position?: number;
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
