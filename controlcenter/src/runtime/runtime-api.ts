// Control Center REST client for Guild v0.9 Runtime: Harnesses and Stateless Execution Profiles.
// Paths use /api/v1/... which clientApiPath() rewrites to /api/v1/control/... in Control Center builds.

import { request } from "../../../client/src/lib/api/request";

export type SnapshotFidelity = "none" | "volumes" | "disk" | "memory";

export type HookEvent = "on_session_start" | "before_turn" | "after_turn" | "on_subagent_complete" | "on_session_end";

export interface HarnessCapabilities {
  harness_id?: string;
  harness_version?: string;
  supports_thinking: boolean;
  supports_compaction: boolean;
  compaction_command?: string;
  supports_steering: boolean;
  supports_approvals: boolean;
  supports_ask_user: boolean;
  supports_subagents: boolean;
  context_window_tokens?: number;
  supported_protocols?: string[];
}

export interface HarnessRow {
  id: string;
  org_id?: string | null;
  slug: string;
  label: string;
  description: string;
  image_ref: string;
  capabilities: HarnessCapabilities;
  default_cpu_millicores: number;
  default_memory_bytes: number;
  snapshot_fidelity: SnapshotFidelity | string;
  wakeup_probe_port: number;
  wakeup_probe_path: string;
  worker_pool: string;
  idle_timeout_seconds: number;
  default_env: Record<string, string>;
  builtin: boolean;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface UpsertHarnessInput {
  slug: string;
  label: string;
  description: string;
  image_ref: string;
  capabilities: HarnessCapabilities;
  default_cpu_millicores: number;
  default_memory_bytes: number;
  snapshot_fidelity: SnapshotFidelity;
  wakeup_probe_port: number;
  wakeup_probe_path: string;
  worker_pool: string;
  idle_timeout_seconds: number;
  default_env?: Record<string, string>;
  enabled: boolean;
}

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
  harness_id: string;
  model_route: string;
  system_prompt: string;
  mcp_policy?: MCPPolicy;
  egress_profile?: EgressProfileConfig;
  hooks_config?: HooksConfig;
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

/** Validates that a container image reference is pinned to a 64-hex SHA-256 digest. */
export function isDigestPinnedImage(ref: string): boolean {
  const trimmed = ref.trim();
  const idx = trimmed.lastIndexOf("@sha256:");
  if (idx <= 0) return false;
  const digest = trimmed.slice(idx + "@sha256:".length);
  return /^[a-f0-9]{64}$/i.test(digest);
}

const HARNESSES_BASE = "/api/v1/org/harnesses";
const PROFILES_BASE = "/api/v1/org/profiles";

// ---- Harnesses ----

export const listHarnesses = () => request<{ harnesses: HarnessRow[] }>("GET", HARNESSES_BASE);

export const getHarness = (id: string) => request<HarnessRow>("GET", `${HARNESSES_BASE}/${encodeURIComponent(id)}`);

export const createHarness = (body: UpsertHarnessInput) => request<HarnessRow>("POST", HARNESSES_BASE, body);

export const updateHarness = (id: string, body: UpsertHarnessInput) =>
  request<HarnessRow>("PUT", `${HARNESSES_BASE}/${encodeURIComponent(id)}`, body);

export const deleteHarness = (id: string) =>
  request<{ deleted: boolean }>("DELETE", `${HARNESSES_BASE}/${encodeURIComponent(id)}`);

// ---- Profiles ----

export const listProfiles = () => request<{ profiles: ProfileRow[] }>("GET", PROFILES_BASE);

export const getProfile = (id: string) => request<ProfileRow>("GET", `${PROFILES_BASE}/${encodeURIComponent(id)}`);

export const createProfile = (body: UpsertProfileInput) => request<ProfileRow>("POST", PROFILES_BASE, body);

export const updateProfile = (id: string, body: UpsertProfileInput) =>
  request<ProfileRow>("PUT", `${PROFILES_BASE}/${encodeURIComponent(id)}`, body);

export const deleteProfile = (id: string) =>
  request<{ deleted: boolean }>("DELETE", `${PROFILES_BASE}/${encodeURIComponent(id)}`);
