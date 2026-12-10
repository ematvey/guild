// Control Center REST client for Guild Gateway: Integrations catalog, instances,
// tool curation, Keycloak Team audience & required-connection policies,
// Effective Member-to-Tool Access Matrix, Audit log, and Hosted LLM Gateway.

import { request } from "../../../client/src/lib/api/request";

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
  class?: "read" | "write" | "admin";
  always_ask?: boolean;
}

export interface DiscoveredTool {
  name: string;
  description?: string;
  class: "read" | "write" | "admin";
}

export interface OAuthClientConfig {
  client_id?: string;
  scopes?: string[];
  authorization_url?: string;
  token_url?: string;
  static_oauth_required?: boolean;
}

export interface IntegrationRow {
  org_id: string;
  name: string;
  kind: string;
  label: string;
  mode: "shared" | "per_user_oauth";
  url: string;
  enabled: boolean;
  config: Record<string, unknown>;
  oauth_config: OAuthClientConfig;
  audience_mode: "admins" | "org" | "team";
  audience_ceiling: "read" | "write";
  team_grants: Record<string, TeamGrant>;
  tool_curation: Record<string, ToolCuration>;
  discovered_tools: DiscoveredTool[];
  secret_keys: string[];
  last_probe_status: string;
  last_probe_error?: string;
  last_probed_at?: string | null;
  updated_at: string;
}

export interface UpsertIntegrationBody {
  kind: string;
  label: string;
  mode: "shared" | "per_user_oauth";
  url: string;
  enabled: boolean;
  oauth_config?: OAuthClientConfig;
  audience_mode: "admins" | "org" | "team";
  audience_ceiling: "read" | "write";
  team_grants: Record<string, TeamGrant>;
  tool_curation: Record<string, ToolCuration>;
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
  role: string;
  teams: string[];
  missing_required: string[];
  tools: AccessibleTool[];
}

export interface AuditEventRow {
  id: string;
  user_email?: string;
  integration_name: string;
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
  model: string;
  alias: string;
  upstream_model: string;
  provider: string;
  enabled: boolean;
  context_window: number;
  price_per_mtok_in_usd: number;
  price_per_mtok_out_usd: number;
  monthly_spend_limit_usd?: number | null;
}

export interface OrgTeamRow {
  id: string;
  name: string;
  member_count?: number;
}

const BASE = "/api/v1/control/gateway";

export const listCatalog = (q = "", category = "") => {
  const params = new URLSearchParams();
  if (q.trim()) params.set("q", q.trim());
  if (category.trim()) params.set("category", category.trim());
  const qs = params.toString();
  return request<{ entries: CatalogEntry[] }>("GET", `${BASE}/catalog${qs ? `?${qs}` : ""}`);
};

export const listIntegrations = () => request<{ integrations: IntegrationRow[] }>("GET", `${BASE}/integrations`);

export const upsertIntegration = (slug: string, body: UpsertIntegrationBody) =>
  request<{ integration: IntegrationRow }>("PUT", `${BASE}/integrations/${encodeURIComponent(slug)}`, body);

export const deleteIntegration = (slug: string) =>
  request<{ deleted: boolean }>("DELETE", `${BASE}/integrations/${encodeURIComponent(slug)}`);

export const probeIntegration = (slug: string) =>
  request<{ ok: boolean; tools: DiscoveredTool[]; error?: string }>(
    "POST",
    `${BASE}/integrations/${encodeURIComponent(slug)}/probe`,
  );

export const getAccessMatrix = () => request<{ members: AccessMatrixEntry[] }>("GET", `${BASE}/access-matrix`);

export const listAudit = (slug = "", limit = 100) =>
  request<{ events: AuditEventRow[] }>(
    "GET",
    slug ? `${BASE}/integrations/${encodeURIComponent(slug)}/audit?limit=${limit}` : `${BASE}/audit?limit=${limit}`,
  );

export const listOrgTeams = () => request<{ teams: OrgTeamRow[] }>("GET", "/api/v1/teams");

export const listLLMProviders = () => request<{ providers: LLMProviderRow[] }>("GET", `${BASE}/llm/providers`);

export const upsertLLMProvider = (
  provider: string,
  body: { protocol: "openai" | "anthropic"; base_url: string; api_key?: string },
) => request<{ provider: LLMProviderRow }>("PUT", `${BASE}/llm/providers/${encodeURIComponent(provider)}`, body);

export const deleteLLMProvider = (provider: string) =>
  request<{ deleted: boolean }>("DELETE", `${BASE}/llm/providers/${encodeURIComponent(provider)}`);

export const listLLMRoutes = () => request<{ routes: LLMModelRouteRow[] }>("GET", `${BASE}/llm/routes`);

export const upsertLLMRoute = (model: string, body: Omit<LLMModelRouteRow, "model">) =>
  request<{ route: LLMModelRouteRow }>("PUT", `${BASE}/llm/routes/${encodeURIComponent(model)}`, body);

export const deleteLLMRoute = (model: string) =>
  request<{ deleted: boolean }>("DELETE", `${BASE}/llm/routes/${encodeURIComponent(model)}`);
