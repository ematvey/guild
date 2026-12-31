// Top-level org-wide Agent Swarms REST API client.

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
  id: string;
  org_id: string;
  slug: string;
  label: string;
  description: string;
  lead_profile_id: string | null;
  lead_profile?: SwarmProfileSummary;
  participant_profile_ids: string[];
  participants: SwarmProfileSummary[];
  instructions: string;
  coordination?: import("./coordination").Coordination;
  max_turns: number;
  machine_pool?: string;
  next_instance_seq: number;
  created_at: string;
  updated_at: string;
}

export interface CreateAgentSwarmInput {
  slug?: string;
  label: string;
  description?: string;
  lead_profile_id?: string | null;
  participant_profile_ids?: string[];
  instructions?: string;
  coordination?: import("./coordination").Coordination;
  max_turns?: number;
  machine_pool?: string;
}

export interface UpdateAgentSwarmInput {
  slug?: string;
  label?: string;
  description?: string;
  lead_profile_id?: string | null;
  participant_profile_ids?: string[];
  instructions?: string;
  coordination?: import("./coordination").Coordination;
  max_turns?: number;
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
