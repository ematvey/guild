// Work UI REST client for v0.9 Runtime: member-available Execution Profiles,
// Thread mid-turn steering, and Thread-scoped Native Subagents.

import { request } from "./request";

export type SubagentRunStatus =
  | "spawning"
  | "running"
  | "waiting_approval"
  | "completed"
  | "failed"
  | "cancelled"
  | "timed_out"
  | "pending";

export type SubagentStatus = SubagentRunStatus;

export interface WorkProfileRow {
  id: string;
  org_id: string;
  slug: string;
  label: string;
  description: string;
  harness_id: string;
  model_route: string;
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  revision: number;
  created_at: string;
  updated_at: string;
}

export interface SubagentRunRow {
  id: string;
  org_id: string;
  parent_chat_id: string;
  parent_turn_id?: string | null;
  child_chat_id?: string | null;
  parent_subagent_id?: string | null;
  profile_id?: string | null;
  actor_uid?: string | null;
  actor_name?: string | null;
  request_id?: string | null;
  role: string;
  prompt: string;
  mode: "sync" | "async" | string;
  depth: number;
  status: SubagentRunStatus | string;
  model_route?: string;
  tool_allowlist?: string[];
  result_text?: string | null;
  error_text?: string | null;
  started_at?: string | null;
  completed_at?: string | null;
  delivered_at?: string | null;
  created_at: string;
  updated_at: string;
}

export function isActiveSubagentStatus(status: string): boolean {
  return status === "spawning" || status === "running" || status === "waiting_approval" || status === "pending";
}

export function listWorkProfiles(): Promise<{ profiles: WorkProfileRow[] }> {
  return request<{ profiles: WorkProfileRow[] }>("GET", "/api/v1/profiles");
}

export function listThreadSubagents(chatId: string): Promise<{ subagents: SubagentRunRow[] }> {
  return request<{ subagents: SubagentRunRow[] }>("GET", `/api/v1/threads/${encodeURIComponent(chatId)}/subagents`);
}

export function steerThread(chatId: string, text: string): Promise<{ steered?: boolean; ok?: boolean }> {
  return request<{ steered?: boolean; ok?: boolean }>("POST", `/api/v1/threads/${encodeURIComponent(chatId)}/steer`, {
    text,
  });
}

export function steerSubagent(id: string, text: string): Promise<{ steered?: boolean; ok?: boolean }> {
  return request<{ steered?: boolean; ok?: boolean }>("POST", `/api/v1/subagents/${encodeURIComponent(id)}/steer`, {
    text,
  });
}

export function cancelSubagent(id: string, reason?: string): Promise<{ cancelled?: boolean; ok?: boolean }> {
  return request<{ cancelled?: boolean; ok?: boolean }>(
    "POST",
    `/api/v1/subagents/${encodeURIComponent(id)}/cancel`,
    reason ? { reason } : {},
  );
}
