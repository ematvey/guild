// Channels REST API client: org-wide and shared multiplayer text channels.

import type { ChannelMessage as WireChannelMessage, ChannelSummary } from "@guild/wire/rest";
import { request, requestResponse } from "./request";

export interface ChannelAttachment {
  id: string;
  filename: string;
  content_type: string;
  size_bytes: number;
  url: string;
}

export type ChannelMessage = WireChannelMessage & {
  author_profile_id?: string | null;
  parent_message_id?: string | null;
  reply_count?: number;
  last_reply_at?: string | null;
  attachments?: ChannelAttachment[];
};

export type { ChannelSummary };
export type ChannelVisibility = ChannelSummary["visibility"];
export type ChannelAccessLevel = ChannelSummary["access_level"];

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
  root_message?: ChannelMessage | null;
}

export interface ChannelMember {
  id: string;
  label: string;
  email: string;
  avatar_url: string | null;
  access_level: "owner" | "edit" | "read";
}

/** Lists effective members of a channel. */
export async function listChannelMembers(id: string): Promise<ChannelMember[]> {
  const res = await request<{ members?: ChannelMember[] }>(
    "GET",
    `/api/v1/channels/${encodeURIComponent(id)}/members`,
  );
  return res?.members ?? [];
}

/** Lists channels visible to the signed-in member. */
export async function listChannels(): Promise<ChannelSummary[]> {
  const res = await request<{ channels?: ChannelSummary[] }>("GET", "/api/v1/channels");
  return res?.channels ?? [];
}

/** Creates a new channel; throws ApiError on validation/conflict failure. */
export async function createChannel(req: CreateChannelRequest): Promise<ChannelSummary> {
  return request<ChannelSummary>("POST", "/api/v1/channels", req);
}

/** Fetches one channel's summary metadata. */
export async function getChannel(id: string): Promise<ChannelSummary> {
  return request<ChannelSummary>("GET", `/api/v1/channels/${encodeURIComponent(id)}`);
}

/** Updates a channel's name, topic, or archived state. */
export async function updateChannel(id: string, patch: UpdateChannelRequest): Promise<ChannelSummary> {
  return request<ChannelSummary>("PATCH", `/api/v1/channels/${encodeURIComponent(id)}`, patch);
}

/** Deletes a channel (owner or admin). */
export async function deleteChannel(id: string): Promise<void> {
  await request<void>("DELETE", `/api/v1/channels/${encodeURIComponent(id)}`);
}

/** Loads a page of channel messages (newest first, before `beforeSeq`, or replies to `parentMessageId`). */
export async function listChannelMessages(
  id: string,
  opts?: { beforeSeq?: number; limit?: number; parentMessageId?: string },
): Promise<ChannelMessagesPage> {
  const params = new URLSearchParams();
  if (opts?.beforeSeq !== undefined) params.set("before_seq", String(opts.beforeSeq));
  if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
  if (opts?.parentMessageId !== undefined && opts.parentMessageId !== "") {
    params.set("parent_message_id", opts.parentMessageId);
  }
  const qs = params.toString();
  const res = await request<ChannelMessagesPage>(
    "GET",
    `/api/v1/channels/${encodeURIComponent(id)}/messages${qs ? `?${qs}` : ""}`,
  );
  return {
    messages: res?.messages ?? [],
    has_more: Boolean(res?.has_more),
    last_seq: res?.last_seq ?? 0,
    ...(res?.root_message !== undefined ? { root_message: res.root_message } : {}),
  };
}

/** Uploads a file attachment for a channel message or thread reply. */
export async function uploadChannelAttachment(channelId: string, file: File): Promise<ChannelAttachment> {
  const form = new FormData();
  form.append("file", file, file.name);
  const res = await requestResponse("POST", `/api/v1/channels/${encodeURIComponent(channelId)}/attachments`, {
    body: form,
  });
  return (await res.json()) as ChannelAttachment;
}

/** Fetches an authenticated channel attachment path as an object URL. */
export async function fetchChannelAttachmentBlobUrl(path: string): Promise<string | null> {
  try {
    const res = await requestResponse("GET", path);
    return URL.createObjectURL(await res.blob());
  } catch {
    return null;
  }
}

/** Posts a new message (or thread reply when `parentMessageId` is set) to a channel. */
export async function postChannelMessage(
  id: string,
  body: string,
  clientMsgId?: string,
  parentMessageId?: string,
  attachmentIds?: string[],
): Promise<ChannelMessage> {
  const payload: {
    body: string;
    client_msg_id?: string;
    parent_message_id?: string;
    attachment_ids?: string[];
  } = { body };
  if (clientMsgId) payload.client_msg_id = clientMsgId;
  if (parentMessageId) payload.parent_message_id = parentMessageId;
  if (attachmentIds && attachmentIds.length > 0) payload.attachment_ids = attachmentIds;
  return request<ChannelMessage>(
    "POST",
    `/api/v1/channels/${encodeURIComponent(id)}/messages`,
    payload,
  );
}

export interface ChannelMentionItem {
  id: string;
  channel_id: string;
  channel_name: string;
  message_id: string;
  parent_message_id?: string | null;
  author_label: string;
  excerpt: string;
  created_at: string;
}

/** Lists unread `@mentions` for the signed-in member across channels. */
export async function listChannelMentions(): Promise<ChannelMentionItem[]> {
  const res = await request<{ mentions?: ChannelMentionItem[] }>("GET", "/api/v1/channels/mentions");
  return res?.mentions ?? [];
}

/** Advances the member's read cursor for a channel. */
export async function markChannelRead(id: string, seq: number): Promise<void> {
  await request<void>("POST", `/api/v1/channels/${encodeURIComponent(id)}/read`, { seq });
}
