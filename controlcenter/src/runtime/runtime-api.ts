// Control Center REST client for stateless execution profiles.
// Paths use /api/v1/... which clientApiPath() rewrites to /api/v1/control/... in Control Center builds.

import { request } from "../../../client/src/lib/api/request";

export type HookEvent = "on_session_start" | "before_turn" | "after_turn" | "on_subagent_complete" | "on_session_end";

export interface MCPPolicy {
  mode?: string;
  integrations?: string[];
  tool_allowlist?: string[];
  tool_denylist?: string[];
  approval_required_tools?: string[];
  include_guild_history_tools?: boolean;
  include_machine_tools?: boolean;
  include_app_tools?: boolean;
}

export interface EgressProfileConfig {
  name?: string;
  https_allowlist?: string[];
  tls_allowlist?: string[];
  include_mitm_cert?: boolean;
}

export interface LifecycleHook {
  id?: string;
  event: HookEvent;
  mcp_url: string;
  tool_name: string;
  timeout_ms?: number;
  fail_open?: boolean;
  inject_as_instructions?: boolean;
  headers?: Record<string, string>;
  args_template?: Record<string, unknown>;
  [key: string]: unknown;
}

export interface HooksConfig {
  hooks: LifecycleHook[];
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
  hooks_config?: HooksConfig | LifecycleHook[] | null;
  subagent_policy: SubagentPolicy;
  allowed_roles: string[];
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  revision: number;
  created_at: string;
  updated_at: string;
}

export interface UpsertProfileInput {
  slug: string;
  label: string;
  description: string;
  harness_id?: string;
  model_route: string;
  system_prompt: string;
  mcp_policy?: MCPPolicy;
  egress_profile?: EgressProfileConfig;
  hooks_config?: HooksConfig | null;
  subagent_policy: SubagentPolicy;
  allowed_roles: string[];
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
}

/** Normalizes hooks_config from either the canonical JSON array or `{ hooks: [...] }` form. */
export function normalizeLifecycleHooks(raw: ProfileRow["hooks_config"]): LifecycleHook[] {
  if (!raw) return [];
  if (Array.isArray(raw)) return raw;
  return Array.isArray(raw.hooks) ? raw.hooks : [];
}

const PROFILES_BASE = "/api/v1/org/profiles";

export const listProfiles = () => request<{ profiles: ProfileRow[] }>("GET", PROFILES_BASE);

export const getProfile = (id: string) => request<ProfileRow>("GET", `${PROFILES_BASE}/${encodeURIComponent(id)}`);

export const createProfile = (body: UpsertProfileInput) => request<ProfileRow>("POST", PROFILES_BASE, body);

export const updateProfile = (id: string, body: UpsertProfileInput) =>
  request<ProfileRow>("PUT", `${PROFILES_BASE}/${encodeURIComponent(id)}`, body);

export const deleteProfile = (id: string) =>
  request<{ deleted: boolean }>("DELETE", `${PROFILES_BASE}/${encodeURIComponent(id)}`);
