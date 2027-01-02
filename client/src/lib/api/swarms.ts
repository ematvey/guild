// Team Agent Swarms and unified SwarmInstance REST API client.

import type { MCPPolicy, ProfileRow, SubagentPolicy, UpsertProfileInput } from "../../views/org/runtime/runtime-api";
import { request } from "./request";

export type SwarmStatus = "idle" | "working" | "paused" | "done" | "failed";

export interface SwarmProfileSummary {
  id: string;
  slug: string;
  label: string;
  role_summary: string;
  runtime_kind: string;
  harness: string;
  model_route?: string;
  swarm_id?: string | null;
  harness_id?: string;
  external_harness?: string;
  machine_pool?: string;
  system_prompt?: string;
  mcp_policy?: MCPPolicy;
  egress_profile?: ProfileRow["egress_profile"];
  subagent_policy?: SubagentPolicy;
  default_space_ids?: string[];
  can_invoke?: string[];
  sponsor_id?: string | null;
  allowed_teams?: string[];
  dream_enabled?: boolean;
  dream_interval_hours?: number;
  dream_min_events?: number;
}

export interface AgentSwarm {
  team_id: string;
  team_name: string;
  owner_user_id?: string;
  personal?: boolean;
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
  team_id?: string;
  personal?: boolean;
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

export interface SwarmPeer {
  id: string;
  instance_id?: string;
  handle: string;
  profile_id?: string;
  profile_slug?: string;
  profile_label?: string;
  working: boolean;
  status: SwarmStatus;
  chat_id?: string | null;
  brief?: string;
  model_override?: string;
  model_route?: string;
  runtime_kind?: string;
  harness?: string;
  machine_id?: string;
  turn_count?: number;
  turn_started_at?: string | null;
  last_activity_at?: string | null;
  status_reason?: string;
  current_focus?: string;
  dormant?: boolean;
  created_at?: string;
}

export interface SwarmPost {
  id: number | string;
  author: string;
  author_user_id?: string | null;
  author_profile_id?: string | null;
  sender_handle?: string;
  recipient_handle?: string;
  addressed_handles?: string[];
  human_reply?: boolean;
  body: string;
  created_at: string;
}

export interface SwarmInstance {
  id: string;
  org_id?: string;
  swarm_id?: string;
  team_id?: string;
  owner_user_id?: string;
  personal?: boolean;
  slug: string;
  task_id?: string;
  assigned?: boolean;
  paused?: boolean;
  total_turns?: number;
  total_peers?: number;
  dormant_count?: number;
  dm_count?: number;
  workspace?: SwarmWorkspace;
  peers: SwarmPeer[];
  posts: SwarmPost[];
  created_at?: string;
  ended_at?: string | null;
}

export interface AddSwarmPeerInput {
  profile_id?: string;
  profile_slug?: string;
  handle?: string;
  brief?: string;
  model_override?: string;
  start?: boolean;
}

export async function getSwarmInstance(
  instanceId: string,
  opts?: { includeDormant?: boolean; limit?: number },
): Promise<SwarmInstance> {
  const qs = new URLSearchParams();
  if (opts?.includeDormant) qs.set("include_dormant", "1");
  if (opts?.limit && opts.limit > 0) qs.set("limit", String(opts.limit));
  const suffix = qs.size > 0 ? `?${qs.toString()}` : "";
  return request<SwarmInstance>("GET", `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}${suffix}`);
}

export function postToSwarm(
  swarmId: string | undefined,
  instanceId: string | undefined,
  body: string,
  taskId?: string,
  addProfileId?: string,
) {
  return request<{ id: string }>(
    "POST",
    instanceId
      ? `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}/messages`
      : `/api/v1/swarms/${encodeURIComponent(swarmId ?? "")}/start`,
    { body, task_id: taskId, add_profile_id: addProfileId },
  );
}

export function addSwarmPeer(instanceId: string, input: AddSwarmPeerInput): Promise<SwarmPeer> {
  return request<SwarmPeer>("POST", `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}/peers`, input);
}

export function updateSwarmPeer(instanceId: string, peerId: string, status: SwarmStatus): Promise<SwarmPeer> {
  return request<SwarmPeer>(
    "PATCH",
    `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}/peers/${encodeURIComponent(peerId)}`,
    { status },
  );
}

export function setSwarmInstancePaused(instanceId: string, paused: boolean): Promise<SwarmInstance> {
  const action = paused ? "pause" : "resume";
  return request<SwarmInstance>("POST", `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}/${action}`, {});
}

export function endSwarm(id: string) {
  return request("POST", `/api/v1/swarm-instances/${encodeURIComponent(id)}/end`, {});
}
