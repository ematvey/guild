// Channels REST API client: org-wide and shared multiplayer text channels.

import { request } from "./request";

export type ChannelVisibility = "private" | "shared" | "org";
export type ChannelAccessLevel = "owner" | "edit" | "read";

export interface ChannelSummary {
  id: string;
  name: string;
  topic: string;
  owner_user_id: string;
  owner_label: string;
  visibility: ChannelVisibility;
  access_level: ChannelAccessLevel;
  archived: boolean;
  last_seq: number;
  last_message_at: string | null;
  unread_count: number;
  member_count: number;
  created_at: string;
  updated_at: string;
}

export interface ChannelMessage {
  id: string;
  channel_id: string;
  seq: number;
  author_user_id: string | null;
  author_label: string;
  author_avatar_url: string | null;
  body: string;
  created_at: string;
}

export interface ChannelAccessInput {
  subject_kind: "org" | "team" | "user";
  subject_id?: string | null;
  level: "read" | "edit";
}

export interface CreateChannelRequest {
  name: string;
  topic?: string;
  access?: ChannelAccessInput[];
}

export interface UpdateChannelRequest {
  name?: string;
  topic?: string;
  archived?: boolean;
}

export interface ChannelMessagesPage {
  messages: ChannelMessage[];
  has_more: boolean;
  last_seq: number;
}

/** Lists channels visible to the signed-in member. */
export async function listChannels(): Promise<ChannelSummary[]> {
  const res = await request<{ channels?: ChannelSummary[] }>("GET", "/api/v1/channels");
  return res?.channels ?? [];
}

/** Creates a new channel; throws ApiError on validation/conflict failure. */
export async function createChannel(req: CreateChannelRequest): Promise<ChannelSummary> {
  const res = await request<{ channel: ChannelSummary }>("POST", "/api/v1/channels", req);
  return res.channel;
}

/** Fetches one channel's summary metadata. */
export async function getChannel(id: string): Promise<ChannelSummary> {
  const res = await request<{ channel: ChannelSummary }>("GET", `/api/v1/channels/${encodeURIComponent(id)}`);
  return res.channel;
}

/** Updates a channel's name, topic, or archived state. */
export async function updateChannel(id: string, patch: UpdateChannelRequest): Promise<ChannelSummary> {
  const res = await request<{ channel: ChannelSummary }>("PATCH", `/api/v1/channels/${encodeURIComponent(id)}`, patch);
  return res.channel;
}

/** Deletes a channel (owner or admin). */
export async function deleteChannel(id: string): Promise<void> {
  await request<void>("DELETE", `/api/v1/channels/${encodeURIComponent(id)}`);
}

/** Loads a page of channel messages (newest first or before `beforeSeq`). */
export async function listChannelMessages(
  id: string,
  opts?: { beforeSeq?: number; limit?: number },
): Promise<ChannelMessagesPage> {
  const params = new URLSearchParams();
  if (opts?.beforeSeq !== undefined) params.set("before_seq", String(opts.beforeSeq));
  if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
  const qs = params.toString();
  const res = await request<ChannelMessagesPage>(
    "GET",
    `/api/v1/channels/${encodeURIComponent(id)}/messages${qs ? `?${qs}` : ""}`,
  );
  return {
    messages: res?.messages ?? [],
    has_more: Boolean(res?.has_more),
    last_seq: res?.last_seq ?? 0,
  };
}

/** Posts a new message to a channel. */
export async function postChannelMessage(id: string, body: string, clientMsgId?: string): Promise<ChannelMessage> {
  const res = await request<{ message: ChannelMessage }>(
    "POST",
    `/api/v1/channels/${encodeURIComponent(id)}/messages`,
    clientMsgId ? { body, client_msg_id: clientMsgId } : { body },
  );
  return res.message;
}

/** Advances the member's read cursor for a channel. */
export async function markChannelRead(id: string, seq: number): Promise<void> {
  await request<void>("POST", `/api/v1/channels/${encodeURIComponent(id)}/read`, { seq });
}
