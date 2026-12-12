// Control Center REST client for Guild Gateway: Integrations catalog, instances,
// multi-connection shared tiers, Member Auth, interactive Access Tester,
// team onboarding policies, tool curation, Effective Member-to-Tool Access Matrix,
// Audit log, and Hosted LLM Gateway.

import { request } from "../../../client/src/lib/api/request";

export type ToolCeiling = "read" | "write" | "admin";
export type AudienceMode = "org" | "roles" | "admins";
export type MemberAuthMethod = "oauth_dcr" | "oauth_static" | "personal_token";
export type IntegrationMode = "shared" | "per_user_oauth" | "both";

export interface CatalogToolPreview {
  name: string;
  description?: string;
}

export interface CatalogEntry {
  key: string;
  name: string;
  short_description: string;
  category: string;
  runtime: string;
  default_mode: "shared" | "per_user_oauth";
  fixed_url?: string;
  static_oauth_required: boolean;
  allow_member_auth?: boolean;
  supported_member_auth_modes?: MemberAuthMethod[];
  auth_summary?: string;
  headers?: string[];
  tool_preview?: CatalogToolPreview[];
  source: string;
  icon_url?: string;
}

export interface TeamGrant {
  ceiling: "read" | "write";
  required?: boolean;
}

export interface ToolCuration {
  enabled?: boolean;
  class?: ToolCeiling;
  always_ask?: boolean;
}

export interface DiscoveredTool {
  name: string;
  description?: string;
  class: ToolCeiling;
}

export interface OAuthClientConfig {
  client_id?: string;
  scopes?: string[];
  authorization_url?: string;
  token_url?: string;
  static_oauth_required?: boolean;
}

export interface SharedConnectionRow {
  name: string;
  label: string;
  priority: number;
  enabled: boolean;
  url_override?: string;
  ceiling: ToolCeiling;
  audience_mode: AudienceMode;
  allowed_roles: string[];
  effective_roles: string[];
  allow_autonomous: boolean;
  tool_overrides: Record<string, boolean>;
  config: Record<string, unknown>;
  secret_keys: string[];
  updated_at: string;
}

export interface UpsertSharedConnectionBody {
  name?: string;
  label: string;
  priority?: number;
  enabled: boolean;
  url_override?: string;
  ceiling: ToolCeiling;
  audience_mode: AudienceMode;
  allowed_roles: string[];
  allow_autonomous: boolean;
  tool_overrides?: Record<string, boolean>;
  config?: Record<string, unknown>;
  secrets?: Record<string, string>;
}

export interface MemberAuthConfig {
  enabled: boolean;
  method: MemberAuthMethod;
  url_override?: string;
  ceiling: ToolCeiling;
  audience_mode: AudienceMode;
  allowed_roles: string[];
  effective_roles: string[];
  oauth_config: OAuthClientConfig;
  token_header?: string;
  token_prefix?: string;
  required_teams: string[];
  secret_keys: string[];
}

export interface MemberAuthInput {
  enabled: boolean;
  method: MemberAuthMethod;
  url_override?: string;
  ceiling: ToolCeiling;
  audience_mode: AudienceMode;
  allowed_roles: string[];
  oauth_config?: OAuthClientConfig;
  token_header?: string;
  token_prefix?: string;
  required_teams: string[];
  secrets?: Record<string, string>;
}

export interface IntegrationRow {
  org_id: string;
  name: string;
  kind: string;
  label: string;
  mode: IntegrationMode;
  url: string;
  enabled: boolean;
  allow_member_auth?: boolean;
  supported_member_auth_modes?: MemberAuthMethod[];
  auth_summary?: string;
  config: Record<string, unknown>;
  oauth_config?: OAuthClientConfig;
  audience_mode?: "admins" | "org" | "team";
  audience_ceiling?: "read" | "write";
  team_grants?: Record<string, TeamGrant>;
  tool_curation: Record<string, ToolCuration>;
  discovered_tools: DiscoveredTool[];
  secret_keys?: string[];
  shared_connections: SharedConnectionRow[];
  member_auth: MemberAuthConfig;
  last_probe_status: string;
  last_probe_error?: string;
  last_probed_at?: string | null;
  updated_at: string;
}

export interface UpsertIntegrationBody {
  kind: string;
  label: string;
  url: string;
  enabled: boolean;
  mode?: IntegrationMode;
  config?: Record<string, unknown>;
  oauth_config?: OAuthClientConfig;
  audience_mode?: "admins" | "org" | "team";
  audience_ceiling?: "read" | "write";
  team_grants?: Record<string, TeamGrant>;
  tool_curation?: Record<string, ToolCuration>;
  member_auth?: MemberAuthInput;
  shared_connections?: UpsertSharedConnectionBody[];
  secrets?: Record<string, string>;
}

export interface AccessibleTool {
  integration: string;
  integration_label: string;
  tool: string;
  class: string;
  always_ask?: boolean;
  mode: string;
  connection_status: string;
}

export interface AccessMatrixEntry {
  user_id: string;
  email: string;
  display_name?: string;
  avatar_url?: string;
  role: string;
  teams: string[];
  oidc_roles?: string[];
  missing_required: string[];
  tools: AccessibleTool[];
}

export interface AccessTestUser {
  id: string;
  email: string;
  display_name?: string;
  avatar_url?: string;
  role: string;
  teams: string[];
  oidc_roles: string[];
}

export interface AccessTestTeam {
  id: string;
  name: string;
  member_count: number;
}

export interface AccessTestDirectoryResponse {
  integration: string;
  role_prefix: string;
  users: AccessTestUser[];
  teams: AccessTestTeam[];
}

export interface AccessTestConnection {
  name: string;
  kind: "personal" | "shared";
  label: string;
  priority: number;
  enabled: boolean;
  ceiling: ToolCeiling;
  audience_mode: AudienceMode;
  effective_roles: string[];
  allow_autonomous?: boolean;
  qualified: boolean;
  admin_override?: boolean;
  connected: boolean;
  status: string;
  is_winner: boolean;
  winning_tool_count: number;
  reason: string;
}

export interface AccessTestTool {
  name: string;
  class: ToolCeiling;
  enabled: boolean;
  always_ask?: boolean;
  allowed: boolean;
  winning_connection?: string;
  reason: string;
}

export interface AccessTestMemberSummary {
  total: number;
  connected: number;
  missing: number;
}

export interface AccessTestEvalResponse {
  integration: string;
  role_prefix: string;
  subject_type: "user" | "team";
  user?: AccessTestUser;
  team?: AccessTestTeam;
  roles: string[];
  common_roles?: string[];
  teams: string[];
  onboarding_required: boolean;
  onboarding_required_teams?: string[];
  personal_status: string;
  member_summary?: AccessTestMemberSummary;
  connections: AccessTestConnection[];
  tools: AccessTestTool[];
}

export interface TeamOnboardingOption {
  name: string;
  label: string;
  kind: string;
  method: MemberAuthMethod;
  required: boolean;
  allow_member_auth?: boolean;
}

export interface TeamOnboardingResponse {
  team: string;
  integrations: string[];
  available_integrations: TeamOnboardingOption[];
}

export interface AuditEventRow {
  id: string;
  user_email?: string;
  integration_name: string;
  connection_name?: string;
  tool_name: string;
  via: string;
  outcome: string;
  latency_ms: number;
  error_text?: string;
  created_at: string;
}

export interface LLMProviderRow {
  id: string;
  provider: string;
  protocol: "openai" | "anthropic";
  base_url: string;
  has_key: boolean;
  updated_at: string;
}

export interface LLMModelRouteRow {
  org_id?: string;
  model: string;
  alias: string;
  upstream_model: string;
  provider: string;
  enabled: boolean;
  context_window: number;
  price_per_mtok_in_usd: number;
  price_per_mtok_out_usd: number;
  monthly_spend_limit_usd?: number | null;
  reasoning: boolean;
  modalities: string[];
  max_output_tokens?: number | null;
  temperature?: number | null;
}

export interface UpsertLLMModelRouteBody {
  original_model?: string;
  model?: string;
  alias: string;
  upstream_model: string;
  provider: string;
  enabled: boolean;
  context_window: number;
  price_per_mtok_in_usd: number;
  price_per_mtok_out_usd: number;
  monthly_spend_limit_usd?: number | null;
  reasoning: boolean;
  modalities: string[];
  max_output_tokens?: number | null;
  temperature?: number | null;
}

export interface OrgAPIKeyRow {
  id: string;
  org_id: string;
  created_by: string;
  name: string;
  prefix: string;
  created_at: string;
  revoked_at?: string | null;
  user_id?: string | null;
}

export interface OrgTeamRow {
  id: string;
  name: string;
  member_count?: number;
}

const BASE = "/api/v1/gateway";

export function normalizeRolePrefix(rolePrefix?: string): string {
  const trimmed = (rolePrefix ?? "").trim();
  return trimmed || "mcp:";
}

export function defaultSharedRole(rolePrefix: string, slug: string, connName: string): string {
  const prefix = normalizeRolePrefix(rolePrefix);
  const cleanConn = connName.trim();
  if (!cleanConn || cleanConn === "default") return `${prefix}${slug}`;
  return `${prefix}${slug}:${cleanConn}`;
}

export function defaultMemberRole(rolePrefix: string, slug: string): string {
  return `${normalizeRolePrefix(rolePrefix)}${slug}:personal`;
}

export const ALL_MEMBER_AUTH_METHODS: readonly MemberAuthMethod[] = ["oauth_dcr", "oauth_static", "personal_token"];

export const MEMBER_AUTH_GUIDANCE: Record<MemberAuthMethod, string> = {
  oauth_dcr: "App-less OAuth — members sign in directly with zero OAuth app registration required.",
  oauth_static: "Requires registering an OAuth app with the provider (Client ID + Client Secret).",
  personal_token: "Members paste their own personal API key / access token.",
};

export function isMemberAuthAllowed(item?: { allow_member_auth?: boolean } | null): boolean {
  return item?.allow_member_auth !== false;
}

export function getSupportedMemberAuthModes(
  item?: {
    allow_member_auth?: boolean;
    supported_member_auth_modes?: MemberAuthMethod[];
  } | null,
): MemberAuthMethod[] {
  if (item?.allow_member_auth === false) return [];
  const raw = item?.supported_member_auth_modes;
  if (raw && raw.length > 0) {
    const seen = new Set<MemberAuthMethod>();
    const out: MemberAuthMethod[] = [];
    for (const m of raw) {
      if ((m === "oauth_dcr" || m === "oauth_static" || m === "personal_token") && !seen.has(m)) {
        seen.add(m);
        out.push(m);
      }
    }
    if (out.length > 0) return out;
  }
  return [...ALL_MEMBER_AUTH_METHODS];
}

export function getDefaultMemberAuthMethod(
  item?: {
    supported_member_auth_modes?: MemberAuthMethod[];
    static_oauth_required?: boolean;
  } | null,
): MemberAuthMethod {
  const raw = item?.supported_member_auth_modes;
  if (raw && raw.length > 0) {
    const first = raw[0];
    if (first === "oauth_dcr" || first === "oauth_static" || first === "personal_token") {
      return first;
    }
  }
  return item?.static_oauth_required ? "oauth_static" : "oauth_dcr";
}

export function memberAuthMethodSummary(method: MemberAuthMethod): string {
  if (method === "oauth_static") return "OAuth App required";
  if (method === "personal_token") return "Personal token";
  return "App-less OAuth";
}

export function getAuthCapabilityLabel(
  item?: {
    auth_summary?: string;
    allow_member_auth?: boolean;
    supported_member_auth_modes?: MemberAuthMethod[];
    default_mode?: "shared" | "per_user_oauth";
    static_oauth_required?: boolean;
    member_auth?: MemberAuthConfig;
    mode?: IntegrationMode;
    kind?: string;
  } | null,
  fallbackCatalog?: CatalogEntry | null,
): string {
  const summary = item?.auth_summary?.trim() || fallbackCatalog?.auth_summary?.trim();
  if (summary) return summary;

  const allowMember =
    item?.allow_member_auth !== undefined ? item.allow_member_auth : fallbackCatalog?.allow_member_auth;
  if (allowMember === false) return "Shared only";

  const modes = item?.supported_member_auth_modes?.length
    ? item.supported_member_auth_modes
    : fallbackCatalog?.supported_member_auth_modes;
  if (modes && modes.length > 0) {
    return memberAuthMethodSummary(modes[0]);
  }

  const defaultMode = item?.default_mode ?? fallbackCatalog?.default_mode;
  const staticReq = item?.static_oauth_required ?? fallbackCatalog?.static_oauth_required;
  if (defaultMode === "per_user_oauth") {
    return staticReq ? "OAuth App required" : "App-less OAuth";
  }

  if (item?.member_auth?.enabled) {
    return memberAuthMethodSummary(item.member_auth.method);
  }

  if (defaultMode === "shared") return "Shared only";
  if (item?.kind === "custom") return "Custom";
  return item?.mode === "per_user_oauth" ? "App-less OAuth" : "Shared only";
}

export function getMemberAuthCapabilityLabel(
  item: {
    auth_summary?: string;
    supported_member_auth_modes?: MemberAuthMethod[];
    member_auth?: MemberAuthConfig;
  },
  activeMethod?: MemberAuthMethod,
): string {
  const summary = item.auth_summary?.trim();
  if (summary && summary !== "Shared only" && summary !== "Custom") {
    return summary;
  }
  if (item.supported_member_auth_modes && item.supported_member_auth_modes.length > 0) {
    return memberAuthMethodSummary(item.supported_member_auth_modes[0]);
  }
  return memberAuthMethodSummary(activeMethod ?? item.member_auth?.method ?? "oauth_dcr");
}

export function toMemberAuthInput(ma?: MemberAuthConfig): MemberAuthInput {
  return {
    enabled: Boolean(ma?.enabled),
    method: ma?.method ?? "oauth_dcr",
    url_override: ma?.url_override ?? "",
    ceiling: ma?.ceiling ?? "write",
    audience_mode: ma?.audience_mode ?? "org",
    allowed_roles: ma?.allowed_roles ?? [],
    oauth_config: ma?.oauth_config ?? {},
    ...(ma?.token_header !== undefined ? { token_header: ma.token_header } : {}),
    ...(ma?.token_prefix !== undefined ? { token_prefix: ma.token_prefix } : {}),
    required_teams: ma?.required_teams ?? [],
  };
}

export const listCatalog = (q = "", category = "") => {
  const params = new URLSearchParams();
  if (q.trim()) params.set("q", q.trim());
  if (category.trim()) params.set("category", category.trim());
  const qs = params.toString();
  return request<{ entries: CatalogEntry[] }>("GET", `${BASE}/catalog${qs ? `?${qs}` : ""}`);
};

export const listIntegrations = () =>
  request<{ role_prefix?: string; integrations: IntegrationRow[] }>("GET", `${BASE}/integrations`);

export const upsertIntegration = (slug: string, body: UpsertIntegrationBody) =>
  request<{ integration: IntegrationRow }>("PUT", `${BASE}/integrations/${encodeURIComponent(slug)}`, body);

export const deleteIntegration = (slug: string) =>
  request<{ deleted: boolean }>("DELETE", `${BASE}/integrations/${encodeURIComponent(slug)}`);

export const upsertSharedConnection = (slug: string, conn: string, body: UpsertSharedConnectionBody) =>
  request<{ connection: SharedConnectionRow; integration: IntegrationRow }>(
    "PUT",
    `${BASE}/integrations/${encodeURIComponent(slug)}/connections/${encodeURIComponent(conn)}`,
    body,
  );

export const deleteSharedConnection = (slug: string, conn: string) =>
  request<{ deleted: boolean; integration: IntegrationRow }>(
    "DELETE",
    `${BASE}/integrations/${encodeURIComponent(slug)}/connections/${encodeURIComponent(conn)}`,
  );

export const reorderSharedConnections = (slug: string, order: string[]) =>
  request<{ integration: IntegrationRow; shared_connections: SharedConnectionRow[] }>(
    "POST",
    `${BASE}/integrations/${encodeURIComponent(slug)}/connections/reorder`,
    { order },
  );

export const probeIntegration = (slug: string, connection?: string) =>
  request<{ ok: boolean; tools: DiscoveredTool[]; probed_connection?: string; error?: string }>(
    "POST",
    `${BASE}/integrations/${encodeURIComponent(slug)}/probe`,
    connection ? { connection } : undefined,
  );

export const getAccessTestDirectory = (slug: string) =>
  request<AccessTestDirectoryResponse>("GET", `${BASE}/integrations/${encodeURIComponent(slug)}/access-test`);

export const runAccessTest = (slug: string, target: { user_id: string } | { team: string }) => {
  const params = new URLSearchParams();
  if ("user_id" in target) {
    params.set("user_id", target.user_id);
  } else {
    params.set("team", target.team);
  }
  return request<AccessTestEvalResponse>(
    "GET",
    `${BASE}/integrations/${encodeURIComponent(slug)}/access-test?${params.toString()}`,
  );
};

export const getTeamOnboarding = (team: string) =>
  request<TeamOnboardingResponse>("GET", `${BASE}/teams/${encodeURIComponent(team)}/onboarding`);

export const setTeamOnboarding = (team: string, integrations: string[]) =>
  request<TeamOnboardingResponse>("PUT", `${BASE}/teams/${encodeURIComponent(team)}/onboarding`, { integrations });

export const getAccessMatrix = () => request<{ members: AccessMatrixEntry[] }>("GET", `${BASE}/access-matrix`);

export const listAudit = (slug = "", limit = 100) =>
  request<{ events: AuditEventRow[] }>(
    "GET",
    slug ? `${BASE}/integrations/${encodeURIComponent(slug)}/audit?limit=${limit}` : `${BASE}/audit?limit=${limit}`,
  );

export const listOrgTeams = () => request<{ teams: OrgTeamRow[] }>("GET", "/api/v1/admin/teams");

export const listLLMProviders = () => request<{ providers: LLMProviderRow[] }>("GET", `${BASE}/llm/providers`);

export const upsertLLMProvider = (
  provider: string,
  body: { protocol: "openai" | "anthropic"; base_url: string; api_key?: string },
) => request<{ provider: LLMProviderRow }>("PUT", `${BASE}/llm/providers/${encodeURIComponent(provider)}`, body);

export const deleteLLMProvider = (provider: string) =>
  request<{ deleted: boolean }>("DELETE", `${BASE}/llm/providers/${encodeURIComponent(provider)}`);

export const listLLMRoutes = () => request<{ routes: LLMModelRouteRow[] }>("GET", `${BASE}/llm/routes`);

export const upsertLLMRoute = (model: string, body: UpsertLLMModelRouteBody) =>
  request<{ route: LLMModelRouteRow }>("PUT", `${BASE}/llm/routes/${encodeURIComponent(model)}`, body);

export const deleteLLMRoute = (model: string) =>
  request<{ deleted: boolean }>("DELETE", `${BASE}/llm/routes/${encodeURIComponent(model)}`);

export const listOrgAPIKeys = () => request<{ keys: OrgAPIKeyRow[] }>("GET", "/api/v1/admin/api-keys");

export const createOrgAPIKey = (name: string) =>
  request<{ key: OrgAPIKeyRow; plaintext: string }>("POST", "/api/v1/admin/api-keys", { name });

export const deleteOrgAPIKey = (id: string) =>
  request<Record<string, never>>("DELETE", `/api/v1/admin/api-keys/${encodeURIComponent(id)}`);
