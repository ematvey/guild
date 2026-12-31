// Top-level first-class Boards REST API client.

import type {
  BoardStatus,
  ChannelTask,
  CreateChannelTaskRequest,
  UpsertBoardStatusRequest,
} from "./channel-tasks";
import { request } from "./request";
import type { SwarmProfileSummary } from "./swarms";

export interface BoardSwarmSummary {
  id: string;
  slug: string;
  label: string;
  description: string;
  participant_count: number;
}

export interface Board {
  id: string;
  org_id: string;
  board_key: string;
  name: string;
  description: string;
  next_task_number: number;
  member_profile_ids: string[];
  member_swarm_ids: string[];
  member_profiles: SwarmProfileSummary[];
  member_swarms: BoardSwarmSummary[];
  task_count: number;
  created_at: string;
  updated_at: string;
}

export interface CreateBoardInput {
  board_key?: string;
  name: string;
  description?: string;
  member_profile_ids?: string[];
  member_swarm_ids?: string[];
}

export interface UpdateBoardInput {
  board_key?: string;
  name?: string;
  description?: string;
  member_profile_ids?: string[];
  member_swarm_ids?: string[];
}

export interface CreateBoardTaskInput extends CreateChannelTaskRequest {
  board_id?: string | null;
  coordinator_profile_id?: string | null;
  source_channel_id?: string | null;
}

/** Lists all Boards in the caller's organization, optionally filtered by member profile ID. */
export async function listBoards(profileId?: string): Promise<Board[]> {
  const qs = profileId ? `?profile_id=${encodeURIComponent(profileId)}` : "";
  const res = await request<{ boards?: Board[] }>("GET", `/api/v1/boards${qs}`);
  return res?.boards ?? [];
}

/** Fetches a single Board by ID or board_key. */
export async function getBoard(boardId: string): Promise<Board> {
  const res = await request<{ board: Board }>(
    "GET",
    `/api/v1/boards/${encodeURIComponent(boardId)}`,
  );
  return res.board;
}

/** Creates a new first-class Board. */
export async function createBoard(input: CreateBoardInput): Promise<Board> {
  const res = await request<{ board: Board }>("POST", "/api/v1/boards", input);
  return res.board;
}

/** Updates an existing Board. */
export async function updateBoard(
  boardId: string,
  patch: UpdateBoardInput,
): Promise<Board> {
  const res = await request<{ board: Board }>(
    "PATCH",
    `/api/v1/boards/${encodeURIComponent(boardId)}`,
    patch,
  );
  return res.board;
}

/** Deletes a Board. */
export async function deleteBoard(boardId: string): Promise<void> {
  await request<void>("DELETE", `/api/v1/boards/${encodeURIComponent(boardId)}`);
}

/** Lists tasks on a Board. */
export async function listBoardTasks(boardId: string): Promise<ChannelTask[]> {
  const res = await request<{ tasks?: ChannelTask[] }>(
    "GET",
    `/api/v1/boards/${encodeURIComponent(boardId)}/tasks`,
  );
  return res?.tasks ?? [];
}

/** Creates a task on a Board (allocating `<board_key>-<N>`). */
export async function createBoardTask(
  boardId: string,
  input: CreateBoardTaskInput,
): Promise<ChannelTask> {
  const res = await request<{ task: ChannelTask }>(
    "POST",
    `/api/v1/boards/${encodeURIComponent(boardId)}/tasks`,
    input,
  );
  return res.task;
}

/** Lists workflow statuses and attached agent listeners for a Board. */
export async function listBoardStatusesByBoard(boardId: string): Promise<BoardStatus[]> {
  const res = await request<{ statuses?: BoardStatus[] }>(
    "GET",
    `/api/v1/boards/${encodeURIComponent(boardId)}/statuses`,
  );
  return res?.statuses ?? [];
}

/** Creates or updates a status column on a Board. */
export async function upsertBoardStatusByBoard(
  boardId: string,
  slug: string,
  input: UpsertBoardStatusRequest,
): Promise<BoardStatus> {
  const res = await request<{ status: BoardStatus }>(
    "PUT",
    `/api/v1/boards/${encodeURIComponent(boardId)}/statuses/${encodeURIComponent(slug)}`,
    input,
  );
  return res.status;
}

/** Deletes a custom status column on a Board (moving its cards back to Queued). */
export async function deleteBoardStatusByBoard(
  boardId: string,
  slug: string,
): Promise<void> {
  await request<void>(
    "DELETE",
    `/api/v1/boards/${encodeURIComponent(boardId)}/statuses/${encodeURIComponent(slug)}`,
  );
}
