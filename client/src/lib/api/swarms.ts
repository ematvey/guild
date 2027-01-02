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

/** Lists both Agent Swarm templates and all active direct SwarmInstances (including ad-hoc). */
export async function listSwarmsWithInstances(): Promise<{ swarms: AgentSwarm[]; instances: SwarmInstance[] }> {
  const res = await request<{ swarms?: AgentSwarm[]; instances?: SwarmInstance[] }>("GET", "/api/v1/swarms");
  return {
    swarms: res?.swarms ?? [],
    instances: res?.instances ?? [],
  };
}

/** Lists all active direct SwarmInstances visible to the caller. */
export async function listSwarmInstances(): Promise<SwarmInstance[]> {
  const res = await request<{ instances?: SwarmInstance[] }>("GET", "/api/v1/swarm-instances");
  return res?.instances ?? [];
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
  role_summary?: string;
  system_prompt?: string;
  machine_pool?: string;
  harness_id?: string;
  mcp_policy?: MCPPolicy;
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
  label?: string;
  instructions?: string;
  machine_pool?: string;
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
  label?: string;
  role_summary?: string;
  system_prompt?: string;
  model_route?: string;
  model_override?: string;
  runtime_kind?: string;
  external_harness?: string;
  machine_pool?: string;
  harness_id?: string;
  mcp_policy?: MCPPolicy;
  brief?: string;
  start?: boolean;
}

export interface CreateAdHocSwarmInput {
  personal?: boolean;
  team_id?: string;
  template_swarm_id?: string;
  label: string;
  slug?: string;
  instructions?: string;
  machine_pool?: string;
  task_id?: string;
  message?: string;
  participants: AddSwarmPeerInput[];
}

export interface UpdateSwarmInstanceInput {
  label?: string;
  instructions?: string;
  machine_pool?: string;
}

export interface UpdateSwarmPeerInput {
  status?: SwarmStatus;
  handle?: string;
  brief?: string;
  label?: string;
  role_summary?: string;
  system_prompt?: string;
  model_route?: string;
  runtime_kind?: string;
  external_harness?: string;
  machine_pool?: string;
  harness_id?: string;
  mcp_policy?: MCPPolicy;
}

export interface SaveSwarmTemplateInput {
  label?: string;
  slug?: string;
  description?: string;
  team_id?: string;
}

export async function createAdHocSwarm(input: CreateAdHocSwarmInput): Promise<SwarmInstance> {
  return request<SwarmInstance>("POST", "/api/v1/swarm-instances", input);
}

export async function updateSwarmInstance(instanceId: string, patch: UpdateSwarmInstanceInput): Promise<SwarmInstance> {
  return request<SwarmInstance>("PATCH", `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}`, patch);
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

export function updateSwarmPeer(
  instanceId: string,
  peerId: string,
  patch: SwarmStatus | UpdateSwarmPeerInput,
): Promise<SwarmPeer> {
  const body = typeof patch === "string" ? { status: patch } : patch;
  return request<SwarmPeer>(
    "PATCH",
    `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}/peers/${encodeURIComponent(peerId)}`,
    body,
  );
}

export function retireSwarmPeer(instanceId: string, peerId: string): Promise<SwarmPeer> {
  return request<SwarmPeer>(
    "DELETE",
    `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}/peers/${encodeURIComponent(peerId)}`,
  );
}

export async function saveSwarmInstanceAsTemplate(
  instanceId: string,
  input: SaveSwarmTemplateInput = {},
): Promise<AgentSwarm> {
  const res = await request<{ swarm: AgentSwarm }>(
    "POST",
    `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}/save-template`,
    input,
  );
  return res.swarm;
}

export function setSwarmInstancePaused(instanceId: string, paused: boolean): Promise<SwarmInstance> {
  const action = paused ? "pause" : "resume";
  return request<SwarmInstance>("POST", `/api/v1/swarm-instances/${encodeURIComponent(instanceId)}/${action}`, {});
}

export function endSwarm(id: string) {
  return request("POST", `/api/v1/swarm-instances/${encodeURIComponent(id)}/end`, {});
}
