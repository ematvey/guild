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

export interface SubagentRunRow {
  id: string;
  org_id: string;
  parent_chat_id: string;
  parent_turn_id: string;
  parent_subagent_id?: string | null;
  child_chat_id?: string | null;
  profile_id?: string | null;
  role: string;
  prompt: string;
  mode: string;
  depth: number;
  status: SubagentRunStatus;
  result_text?: string | null;
  error_text?: string | null;
  started_at?: string | null;
  completed_at?: string | null;
  created_at: string;
}

export interface ThreadSubagentsPage {
  subagents: SubagentRunRow[];
  active_count: number;
  completed_count: number;
  total_count: number;
  hidden_completed_count: number;
  has_more_completed: boolean;
}

export function isActiveSubagentStatus(status: string): boolean {
  return status === "spawning" || status === "running" || status === "waiting_approval" || status === "pending";
}

export function listThreadSubagents(
  chatId: string,
  opts?: { limit?: number; offset?: number; includeAll?: boolean },
): Promise<ThreadSubagentsPage> {
  const qs = new URLSearchParams();
  if (opts?.limit && opts.limit > 0) qs.set("limit", String(opts.limit));
  if (opts?.offset && opts.offset > 0) qs.set("offset", String(opts.offset));
  if (opts?.includeAll) qs.set("include_all", "1");
  const suffix = qs.size > 0 ? `?${qs.toString()}` : "";
  return request<ThreadSubagentsPage>("GET", `/api/v1/threads/${encodeURIComponent(chatId)}/subagents${suffix}`);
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
