// Team Agent Swarms REST API client.

import type { UpsertProfileInput } from "../../views/org/runtime/runtime-api";
import { request } from "./request";

export interface SwarmProfileSummary {
  id: string;
  slug: string;
  label: string;
  role_summary: string;
  runtime_kind: string;
  harness: string;
  model_route?: string;
}

export interface AgentSwarm {
  team_id: string;
  team_name: string;
  instances?: SwarmInstance[];
  can_start?: boolean;
  id: string;
  org_id: string;
  slug: string;
  label: string;
  description: string;
  participant_profile_ids: string[];
  participants: SwarmProfileSummary[];
  instructions: string;
  machine_pool?: string;
  next_instance_seq: number;
  created_at: string;
  updated_at: string;
}

export interface CreateAgentSwarmInput {
  team_id: string;
  slug?: string;
  label: string;
  description?: string;
  participant_profile_ids?: string[];
  new_participants?: UpsertProfileInput[];
  instructions?: string;
  machine_pool?: string;
}

export interface UpdateAgentSwarmInput {
  participant_updates?: Record<string, UpsertProfileInput>;
  team_id?: string;
  slug?: string;
  label?: string;
  description?: string;
  participant_profile_ids?: string[];
  new_participants?: UpsertProfileInput[];
  instructions?: string;
  machine_pool?: string;
}

/** Lists all Agent Swarms configured for the caller's organization. */
export async function listSwarms(): Promise<AgentSwarm[]> {
  const res = await request<{ swarms?: AgentSwarm[] }>("GET", "/api/v1/swarms");
  return res?.swarms ?? [];
}

/** Fetches a single Agent Swarm by ID (or slug). */
export async function getSwarm(swarmId: string): Promise<AgentSwarm> {
  const res = await request<{ swarm: AgentSwarm }>("GET", `/api/v1/swarms/${encodeURIComponent(swarmId)}`);
  return res.swarm;
}

/** Creates a new org-level Agent Swarm. */
export async function createSwarm(input: CreateAgentSwarmInput): Promise<AgentSwarm> {
  const res = await request<{ swarm: AgentSwarm }>("POST", "/api/v1/swarms", input);
  return res.swarm;
}

/** Updates an existing Agent Swarm. */
export async function updateSwarm(swarmId: string, patch: UpdateAgentSwarmInput): Promise<AgentSwarm> {
  const res = await request<{ swarm: AgentSwarm }>("PATCH", `/api/v1/swarms/${encodeURIComponent(swarmId)}`, patch);
  return res.swarm;
}

/** Deletes an Agent Swarm. */
export async function deleteSwarm(swarmId: string): Promise<void> {
  await request<void>("DELETE", `/api/v1/swarms/${encodeURIComponent(swarmId)}`);
}

export interface SwarmWorkspace {
  id: string;
  files: { path: string; author: string; revision: string; time: string }[];
  topics: { topic: string; author: string; body: string; time: string }[];
}
export interface SwarmInstance {
  workspace?: SwarmWorkspace;
  id: string;
  slug: string;
  task_id?: string;
  peers: {
    handle: string;
    working: boolean;
    status?: "idle" | "working" | "paused" | "done" | "failed";
    profile_label?: string;
    chat_id?: string | null;
    turn_count?: number;
    turn_started_at?: string | null;
    last_activity_at?: string | null;
    status_reason?: string;
  }[];
  posts: { addressed_handles?: string[]; author: string; body: string; created_at: string }[];
}

export function postToSwarm(swarmId: string, instanceId: string | undefined, body: string, taskId?: string) {
  return request<{ id: string }>(
    "POST",
    instanceId ? `/api/v1/swarm-instances/${instanceId}/messages` : `/api/v1/swarms/${swarmId}/start`,
    { body, task_id: taskId },
  );
}

export function endSwarm(id: string) {
  return request("POST", `/api/v1/swarm-instances/${id}/end`, {});
}
