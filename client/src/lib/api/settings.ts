// Settings wire calls: org identity, users, teams, MCP and usage.
// Views render; this module owns every endpoint path so a settings view never
// names one.

import { request, requestResponse } from "./request";

/** The fixed GET paths the settings sections cache. */
export const SETTINGS_PATHS = {
  org: "/api/v1/org",
  orgSettings: "/api/v1/org/settings",
  users: "/api/v1/admin/users",
  teams: "/api/v1/admin/teams",
  mcpServers: "/api/v1/mcp/servers",
  guildMcpServer: "/api/v1/mcp/server",
  usageSummary: "/api/v1/usage/summary",
  apiKeys: "/api/v1/api-keys",
  models: "/api/v1/models",
  myUsage: "/api/v1/me/usage",
} as const;

export interface ApiKeyInfo {
  id: string;
  org_id?: string;
  name: string;
  /** Key prefix (`gk_...`) — the only non-secret fragment stored. */
  prefix: string;
  created_at: string;
  revoked_at?: string | null;
}

export interface AvailableModelRoute {
  model: string;
  alias: string;
  context_window: number;
  monthly_spend_limit_usd?: number | null;
}

export interface AvailableModelsResponse {
  models: string[];
  aliases: Record<string, string>;
  routes?: AvailableModelRoute[];
}

export interface PersonalUsageSummary {
  today_tokens: number;
  today_requests: number;
  today_cost_usd: number | null;
  month_tokens: number;
  month_requests: number;
  month_cost_usd: number | null;
}

export function createMyApiKey(name: string): Promise<{ key: ApiKeyInfo; plaintext: string }> {
  return request<{ key: ApiKeyInfo; plaintext: string }>("POST", SETTINGS_PATHS.apiKeys, { name });
}

export function revokeMyApiKey(id: string): Promise<void> {
  return request<void>("DELETE", `${SETTINGS_PATHS.apiKeys}/${encodeURIComponent(id)}`);
}

export const teamMembersPath = (teamId: string) => `/api/v1/admin/teams/${teamId}/members`;

export const usageBreakdownPath = (group: string, from: string, to: string) =>
  `/api/v1/usage?group_by=${group}&from=${encodeURIComponent(from)}&to=${encodeURIComponent(to)}`;
export const usageSeriesPath = (group: string, bucket: string, from: string, to: string) =>
  `/api/v1/usage/series?group_by=${group}&bucket=${bucket}&from=${encodeURIComponent(from)}&to=${encodeURIComponent(to)}`;
export const userUsageSeriesPath = (from: string, to: string) => usageSeriesPath("user", "day", from, to);

// ---- org ----

export interface OrgSettings {
  workspace_name: string;
  logo_url: string | null;
  workspace_logo_key?: string | null;
  telemetry_enabled: boolean;
  remote_images: "auto" | "click" | "never";
}

export function getOrgSettings(): Promise<OrgSettings> {
  return request<OrgSettings>("GET", SETTINGS_PATHS.orgSettings);
}

export function putOrgSettings(patch: {
  name?: string;
  workspace_name?: string;
  remote_images?: "auto" | "click" | "never";
}): Promise<OrgSettings & { ok: boolean }> {
  return request<OrgSettings & { ok: boolean }>("PUT", SETTINGS_PATHS.orgSettings, patch);
}

export function putOrgName(name: string): Promise<void> {
  return request<void>("PUT", SETTINGS_PATHS.org, { name });
}

/** Web Push: this device's notification subscription. */
export interface PushSubscriptionInfo {
  device_id: string;
  platform: string;
  created_at: string;
  last_seen_at: string;
  last_error: string | null;
}

export function getPushConfig(): Promise<{ public_key: string }> {
  return request<{ public_key: string }>("GET", "/api/v1/push/config");
}

export function getPushSubscriptions(): Promise<{ subscriptions: PushSubscriptionInfo[] }> {
  return request<{ subscriptions: PushSubscriptionInfo[] }>("GET", "/api/v1/push/subscriptions");
}

export function postPushSubscribe(body: {
  device_id: string;
  endpoint: string;
  keys: { p256dh: string; auth: string };
  platform: string;
}): Promise<{ ok: boolean; id: string }> {
  return request<{ ok: boolean; id: string }>("POST", "/api/v1/push/subscribe", body);
}

export function postPushUnsubscribe(endpoint: string): Promise<{ ok: boolean; removed: boolean }> {
  return request<{ ok: boolean; removed: boolean }>("POST", "/api/v1/push/unsubscribe", { endpoint });
}

export function postPushTest(): Promise<{ ok: boolean; sent?: number; delivered?: number }> {
  return request<{ ok: boolean; sent?: number; delivered?: number }>("POST", "/api/v1/push/test", {});
}

export async function uploadOrgLogo(file: File): Promise<{ logo_url: string }> {
  const res = await requestResponse("PUT", `${SETTINGS_PATHS.org}/logo?content_type=${encodeURIComponent(file.type)}`, {
    body: file,
    headers: { "content-type": "application/octet-stream" },
  });
  return (await res.json()) as { logo_url: string };
}

export function deleteOrgLogo(): Promise<void> {
  return request<void>("DELETE", `${SETTINGS_PATHS.org}/logo`);
}

// ---- MCP servers ----

export interface GuildOAuthAuthorizeRequest {
  response_type: string;
  client_id: string;
  redirect_uri: string;
  code_challenge: string;
  code_challenge_method: string;
  scope: string;
  state: string;
  /** RFC 8707 resource indicator; absent when the client did not send one. */
  resource?: string;
}

export interface GuildOAuthConsentContext {
  client_name: string;
  scope: string;
  redirect_uri: string;
}

function guildOAuthAuthorizeQuery(params: GuildOAuthAuthorizeRequest): string {
  const query = new URLSearchParams();
  for (const key of Object.keys(params) as (keyof GuildOAuthAuthorizeRequest)[]) {
    const value = params[key];
    if (value !== undefined) query.set(key, value);
  }
  return query.toString();
}

export function getGuildOAuthAuthorizeContext(params: GuildOAuthAuthorizeRequest): Promise<GuildOAuthConsentContext> {
  return request<GuildOAuthConsentContext>(
    "GET",
    `/api/v1/oauth/authorize/context?${guildOAuthAuthorizeQuery(params)}`,
  );
}

export function decideGuildOAuthAuthorize(
  params: GuildOAuthAuthorizeRequest,
  approve: boolean,
): Promise<{ redirect_url: string }> {
  return request<{ redirect_url: string }>("POST", "/api/v1/oauth/authorize/decision", {
    ...params,
    approve,
  });
}

export interface GuildMcpClient {
  id: string;
  client_name: string;
  created_at: string;
  last_used_at: string;
}

export interface GuildMcpServerInfo {
  endpoint_url: string;
  oauth_issuer: string;
  scope: string;
  clients: GuildMcpClient[];
}

export function getGuildMcpServer(): Promise<GuildMcpServerInfo> {
  return request<GuildMcpServerInfo>("GET", SETTINGS_PATHS.guildMcpServer);
}

export function revokeGuildMcpClient(clientId: string): Promise<void> {
  return request<void>("DELETE", `${SETTINGS_PATHS.guildMcpServer}/clients/${encodeURIComponent(clientId)}`);
}

export function completeMcpOAuth<T>(completion: string): Promise<T> {
  return request<T>("POST", "/api/v1/mcp/oauth/complete", { completion });
}

export function startMcpOAuth(body: { url: string }): Promise<{ authorizationUrl: string | null }> {
  return request("POST", "/api/v1/mcp/oauth/start", body);
}

export function createMcpServer<T>(body: unknown): Promise<T> {
  return request<T>("POST", SETTINGS_PATHS.mcpServers, body);
}

export const mcpServerToolsPath = (id: string) => `${SETTINGS_PATHS.mcpServers}/${encodeURIComponent(id)}/tools`;

export function updateMcpServer(id: string, body: unknown): Promise<void> {
  return request<void>("PATCH", `${SETTINGS_PATHS.mcpServers}/${id}`, body);
}

export function deleteMcpServer(id: string): Promise<void> {
  return request<void>("DELETE", `${SETTINGS_PATHS.mcpServers}/${id}`);
}
