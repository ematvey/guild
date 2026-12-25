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

export function isActiveSubagentStatus(status: string): boolean {
  return status === "spawning" || status === "running" || status === "waiting_approval" || status === "pending";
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
