// Settings wire calls: org identity, SSO, users, teams, gateway, MCP,
// integrations, registry and usage. Views render; this module owns every
// endpoint path so a settings view never names one.

import { request, requestResponse } from "./request";

/** The fixed GET paths the settings sections cache. */
export const SETTINGS_PATHS = {
  org: "/api/v1/org",
  orgSettings: "/api/v1/org/settings",
  users: "/api/v1/admin/users",
  teams: "/api/v1/admin/teams",
  integrations: "/api/v1/admin/integrations",
  mcpServers: "/api/v1/mcp/servers",
  registryMcp: "/api/v1/registry/mcp",
  registryIntegration: "/api/v1/registry/integration",
  usageSummary: "/api/v1/usage/summary",
} as const;

export const registryItemsPath = (kind: string) => `/api/v1/registry/${kind}`;
export const registryItemPath = (kind: string, slug: string) => `/api/v1/registry/${kind}/${encodeURIComponent(slug)}`;
export const registryReviewPath = (kind: string, slug: string) => `${registryItemPath(kind, slug)}/review`;
export const teamMembersPath = (teamId: string) => `/api/v1/admin/teams/${teamId}/members`;
export const integrationSecretsPath = (id: string) => `/api/v1/admin/integrations/${id}/secrets`;
export const integrationToolsPath = (id: string) => `/api/v1/admin/integrations/${id}/tools`;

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
  thread_kagent_agent: string | null;
  routine_kagent_agent: string | null;
}

export function getOrgSettings(): Promise<OrgSettings> {
  return request<OrgSettings>("GET", SETTINGS_PATHS.orgSettings);
}

export function putOrgSettings(patch: {
  name?: string;
  workspace_name?: string;
  remote_images?: "auto" | "click" | "never";
  thread_kagent_agent?: string;
  routine_kagent_agent?: string;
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

export function postPushTest(): Promise<{ ok: boolean; delivered: number }> {
  return request<{ ok: boolean; delivered: number }>("POST", "/api/v1/push/test", {});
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

// ---- users ----

export function createUser<T>(body: unknown): Promise<T> {
  return request<T>("POST", SETTINGS_PATHS.users, body);
}

export function updateUser(id: string, body: unknown): Promise<void> {
  return request<void>("PUT", `${SETTINGS_PATHS.users}/${id}`, body);
}

export function deleteUser(id: string): Promise<void> {
  return request<void>("DELETE", `${SETTINGS_PATHS.users}/${id}`);
}

// ---- teams ----

export function createTeam<T>(body: unknown): Promise<T> {
  return request<T>("POST", SETTINGS_PATHS.teams, body);
}

export function updateTeam(id: string, body: unknown): Promise<void> {
  return request<void>("PUT", `${SETTINGS_PATHS.teams}/${id}`, body);
}

export function deleteTeam(id: string): Promise<void> {
  return request<void>("DELETE", `${SETTINGS_PATHS.teams}/${id}`);
}

export function addTeamMember(teamId: string, body: unknown): Promise<void> {
  return request<void>("POST", teamMembersPath(teamId), body);
}

export function removeTeamMember(teamId: string, userId: string): Promise<void> {
  return request<void>("DELETE", `${teamMembersPath(teamId)}/${userId}`);
}

// ---- MCP servers ----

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

// ---- integrations ----

export function createIntegration<T>(body: unknown): Promise<T> {
  return request<T>("POST", SETTINGS_PATHS.integrations, body);
}

export function updateIntegration(id: string, body: unknown): Promise<{ ok: boolean; name: string; label: string }> {
  return request<{ ok: boolean; name: string; label: string }>("PUT", `${SETTINGS_PATHS.integrations}/${id}`, body);
}

export function deleteIntegration(id: string): Promise<void> {
  return request<void>("DELETE", `${SETTINGS_PATHS.integrations}/${id}`);
}

export function probeOrgMcp<T>(body: unknown): Promise<T> {
  return request<T>("POST", `${SETTINGS_PATHS.integrations}/mcp/probe`, body);
}

export function createOrgMcp<T>(body: unknown): Promise<T> {
  return request<T>("POST", `${SETTINGS_PATHS.integrations}/mcp`, body);
}

// ---- plugin catalogs, installs, trait bindings ----

export const pluginCatalogsPath = `${SETTINGS_PATHS.integrations}/catalogs`;
export const traitBindingsPath = `${SETTINGS_PATHS.integrations}/traits`;

export function listPluginCatalogs<T>(refresh: boolean): Promise<T> {
  return request<T>("GET", `${pluginCatalogsPath}${refresh ? "?refresh=1" : ""}`);
}

export function addPluginCatalog<T>(body: unknown): Promise<T> {
  return request<T>("POST", pluginCatalogsPath, body);
}

export function removePluginCatalog(id: string): Promise<void> {
  return request<void>("DELETE", `${pluginCatalogsPath}/${encodeURIComponent(id)}`);
}

export function installCatalogPlugin<T>(catalogId: string, slug: string, version: string | null): Promise<T> {
  return request<T>("POST", `${pluginCatalogsPath}/${encodeURIComponent(catalogId)}/install`, {
    slug,
    ...(version !== null ? { version } : {}),
  });
}

export async function uploadPluginBundle<T>(file: File): Promise<T> {
  const res = await requestResponse("POST", `${SETTINGS_PATHS.integrations}/plugins/upload`, {
    body: file,
    headers: { "content-type": "application/gzip" },
  });
  return (await res.json()) as T;
}

export function installPluginUrl<T>(url: string, sha256: string): Promise<T> {
  return request<T>("POST", `${SETTINGS_PATHS.integrations}/plugins/url`, {
    url,
    ...(sha256 !== "" ? { sha256 } : {}),
  });
}

export function setTraitBinding(trait: string, provider: string | null): Promise<void> {
  return request<void>("PUT", `${traitBindingsPath}/${encodeURIComponent(trait)}`, { provider });
}

export function putIntegrationTool(id: string, toolName: string, body: unknown): Promise<void> {
  return request<void>("PUT", `${integrationToolsPath(id)}/${encodeURIComponent(toolName)}`, body);
}

// ---- registry ----

export function reviewRegistryItem(kind: string, slug: string, body: unknown): Promise<void> {
  return request<void>("POST", registryReviewPath(kind, slug), body);
}

type ManagedAssistant =
  | { enabled: false }
  | {
      enabled: true;
      prompt: string;
      harness: string;
      harnesses: string[];
      propagation?: { updated: number; failed: string[] };
      rollout?: { state: "ready"; revision: string } | { state: "pending" } | { state: "rejected"; message: string };
    };
const MANAGED_ASSISTANT_PATH = "/api/v1/org/managed-assistant";
export function getManagedAssistant() {
  return request<ManagedAssistant>("GET", MANAGED_ASSISTANT_PATH);
}
export function saveManagedAssistant(prompt: string, harness?: string) {
  return request<ManagedAssistant>("PUT", MANAGED_ASSISTANT_PATH, { prompt, harness });
}

const ASSISTANT_REGISTRY = "/api/v1/org/assistant-registry";
export interface RegisteredAssistant {
  target: string;
  displayName: string | null;
  uid: string;
  harness: string;
  guildProvisioned: boolean;
  available: boolean;
  override: boolean | null;
  ready: boolean;
}
export function getAssistantRegistry() {
  return request<{
    agents: RegisteredAssistant[];
    harnesses: string[];
    modelConfigs: string[];
    defaultModelConfig: string | null;
  }>("GET", ASSISTANT_REGISTRY);
}
export function setAssistantAvailability(uid: string, available: boolean | null) {
  return request<RegisteredAssistant>("PUT", ASSISTANT_REGISTRY, { uid, available });
}
export function setAssistantDisplayName(uid: string, displayName: string | null) {
  return request<RegisteredAssistant>("PUT", `${ASSISTANT_REGISTRY}/${encodeURIComponent(uid)}`, { displayName });
}
export function provisionAssistant(name: string, harness: string, modelConfig?: string, displayName?: string) {
  return request<{ target: string }>("POST", ASSISTANT_REGISTRY, { name, harness, modelConfig, displayName });
}

type AssistantDetails = RegisteredAssistant & {
  templateName: string | null;
  guildToolServers: string[];
  guildTools: string[];
  hooks: { firstPrompt: boolean; successfulTurn: boolean } | null;
  modelConfig: { name?: string } | null;
  systemPrompt: string | null;
  turnTemplate: { memberHeader: string; delegatedAuthorization: boolean; parts: string } | null;
  tools: {
    mcp?: { server?: { name?: string }; tools?: string[]; requireApproval?: boolean };
    subAgent?: { name?: string };
  }[];
  egressPolicies: string[];
  revision: string | null;
  desiredRevision: string | null;
  conditions: { type: string; status: string; reason: string; message?: string }[];
};

export function inspectAssistant(uid: string) {
  return request<AssistantDetails>("GET", `${ASSISTANT_REGISTRY}/${encodeURIComponent(uid)}`);
}

export function getAssistantToolCatalog() {
  return request<{
    servers: {
      name: string;
      source: string;
      tools: { name: string; description?: string; requireApproval?: boolean }[] | null;
    }[];
  }>("GET", `${ASSISTANT_REGISTRY}/tool-catalog`);
}

export function setAssistantTools(uid: string, server: string, tools: string[]) {
  return request<AssistantDetails>("PUT", `${ASSISTANT_REGISTRY}/${encodeURIComponent(uid)}/tools`, { server, tools });
}

export function setAssistantHooks(uid: string, hooks: NonNullable<AssistantDetails["hooks"]>) {
  return request<AssistantDetails>("PUT", `${ASSISTANT_REGISTRY}/${encodeURIComponent(uid)}/hooks`, hooks);
}
