// Control Center REST client for stateless execution profiles.
// Paths use /api/v1/... which clientApiPath() rewrites to /api/v1/control/... in Control Center builds.

import { request } from "../../../lib/api/request";

export interface MCPPolicy {
  mode?: string;
  integrations?: string[];
  tool_allowlist?: string[];
  tool_denylist?: string[];
  approval_required_tools?: string[];
  include_guild_history_tools?: boolean;
  include_machine_tools?: boolean;
  include_app_tools?: boolean;
  include_space_tools?: boolean;
}

export interface EgressProfileConfig {
  name?: string;
  https_allowlist?: string[];
  tls_allowlist?: string[];
  include_mitm_cert?: boolean;
}

export interface SubagentPolicy {
  enabled: boolean;
  max_depth?: number;
  max_concurrent?: number;
  max_total_per_turn?: number;
  allowed_profiles?: string[];
  default_model_route?: string;
  default_timeout_seconds?: number;
  max_timeout_seconds?: number;
  sync_approval_mode?: string;
  async_approval_mode?: string;
}

export interface ProfileRow {
  swarm_id?: string;
  sponsor_id?: string;
  sponsor_name?: string;
  id: string;
  org_id: string;
  slug: string;
  label: string;
  description: string;
  harness_id: string;
  model_route: string;
  system_prompt: string;
  mcp_policy: MCPPolicy;
  egress_profile: EgressProfileConfig;
  subagent_policy: SubagentPolicy;
  allowed_teams: string[];
  default_space_ids?: string[];
  runtime_kind?: "guild" | "external_harness" | string;
  session_mode?: "per_task" | "singleton" | string;
  singleton_chat_id?: string | null;
  can_invoke?: string[];
  external_harness?: string;
  machine_pool?: string;
  dream_enabled?: boolean;
  dream_interval_hours?: number;
  dream_min_events?: number;
  last_dream_at?: string | null;
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  revision: number;
  created_at: string;
  updated_at: string;
}

export interface UpsertProfileInput {
  sponsor_id?: string;
  slug: string;
  label: string;
  description: string;
  harness_id?: string;
  model_route: string;
  system_prompt: string;
  mcp_policy?: MCPPolicy;
  egress_profile?: EgressProfileConfig;
  subagent_policy: SubagentPolicy;
  allowed_teams: string[];
  default_space_ids?: string[];
  runtime_kind?: string;
  session_mode?: string;
  can_invoke?: string[];
  external_harness?: string;
  machine_pool?: string;
  dream_enabled?: boolean;
  dream_interval_hours?: number;
  dream_min_events?: number;
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
}

const PROFILES_BASE = "/api/v1/org/profiles";

export const listProfiles = () => request<{ profiles: ProfileRow[] }>("GET", PROFILES_BASE);

export const getProfile = (id: string) => request<ProfileRow>("GET", `${PROFILES_BASE}/${encodeURIComponent(id)}`);

export const createProfile = (body: UpsertProfileInput) => request<ProfileRow>("POST", PROFILES_BASE, body);

export const updateProfile = (id: string, body: UpsertProfileInput) =>
  request<ProfileRow>("PUT", `${PROFILES_BASE}/${encodeURIComponent(id)}`, body);

export const deleteProfile = (id: string) =>
  request<{ deleted: boolean }>("DELETE", `${PROFILES_BASE}/${encodeURIComponent(id)}`);

export interface AgentMemoryFile {
  id: string;
  org_id: string;
  profile_id: string;
  path: string;
  title: string;
  content: string;
  updated_by: string;
  created_at: string;
  updated_at: string;
}

export interface AgentDreamRun {
  id: string;
  org_id: string;
  profile_id: string;
  status: "running" | "completed" | "skipped" | "failed" | string;
  trigger: string;
  summary: string;
  files_changed: string[];
  sources_scanned: number;
  error?: string;
  started_at: string;
  finished_at?: string | null;
}

export interface AgentMemorySnapshot {
  profile_id: string;
  dream_enabled: boolean;
  dream_interval_hours: number;
  dream_min_events: number;
  last_dream_at?: string | null;
  files: AgentMemoryFile[];
  dream_runs: AgentDreamRun[];
}

export const getProfileMemory = (id: string) =>
  request<AgentMemorySnapshot>("GET", `/api/v1/profiles/${encodeURIComponent(id)}/memory`);

export interface MemoryRevision {
  revision: number;
  title: string;
  content: string;
  updated_by: string;
  updated_at: string;
}

export const previousMemoryRevision = (profileId: string, fileId: string, before?: number) =>
  request<{ previous: MemoryRevision | null }>(
    "GET",
    `/api/v1/profiles/${encodeURIComponent(profileId)}/memory/files/${encodeURIComponent(fileId)}/history` +
      (before ? `?before=${before}` : ""),
  );

export const upsertProfileMemoryFile = (
  id: string,
  body: { path: string; title?: string; content: string; file_id?: string; expected_updated_at?: string },
) => request<AgentMemoryFile>("PUT", `/api/v1/profiles/${encodeURIComponent(id)}/memory/files`, body);

export const deleteProfileMemoryFile = (id: string, path: string) =>
  request<{ deleted: boolean }>(
    "DELETE",
    `/api/v1/profiles/${encodeURIComponent(id)}/memory/files/${encodeURIComponent(path)}`,
  );

export const triggerProfileDream = (id: string) =>
  request<AgentDreamRun>("POST", `/api/v1/profiles/${encodeURIComponent(id)}/dream`, {});

export interface ResponsibilityChange {
  revision: number;
  changed_at: string;
  summary: string;
}

export const responsibilityHistory = (profileId: string, before?: number) =>
  request<ResponsibilityChange[]>(
    "GET",
    `/api/v1/profiles/${encodeURIComponent(profileId)}/responsibility-history` + (before ? `?before=${before}` : ""),
  );
