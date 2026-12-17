import type { MemberConnection, MemberConnectionDetail } from "@guild/wire/rest";
import { request } from "../../lib/api/request";

export interface MemberConnectionsSummary {
  required_missing_count: number;
  connections: MemberConnection[];
}

export interface PersonalMcpHeaderPreview {
  name: string;
  masked: string;
}

export interface PersonalMcpServer {
  id: string;
  name: string;
  url: string;
  enabled: boolean;
  oauth: boolean;
  created_at: string;
  updated_at: string;
  headers: PersonalMcpHeaderPreview[];
}

export interface PersonalMcpProbeTool {
  name: string;
  call_name: string;
  description: string;
}

export interface PersonalMcpProbeResult {
  ok: boolean;
  name?: string;
  tools?: PersonalMcpProbeTool[];
  error?: string;
}

export const getMemberConnections = () => request<MemberConnectionsSummary>("GET", "/api/v1/connections");

export const getMemberConnectionDetail = (slug: string, scope?: string) => {
  const qs = scope ? `?scope=${encodeURIComponent(scope)}` : "";
  return request<MemberConnectionDetail>("GET", `/api/v1/connections/${encodeURIComponent(slug)}${qs}`);
};

export const startConnectionOAuth = (slug: string, returnTo = "/connections") =>
  request<{ authorize_url: string; browser_start_url?: string; user_code?: string }>(
    "POST",
    `/api/v1/connections/${encodeURIComponent(slug)}/oauth/start`,
    {
      return_to: returnTo,
    },
  );

export const saveConnectionToken = (slug: string, token: string, accountLabel?: string) =>
  request<{ ok: boolean }>("POST", `/api/v1/connections/${encodeURIComponent(slug)}/token`, {
    token,
    account_label: accountLabel,
  });

export const disconnectConnection = (slug: string) =>
  request<{ ok: boolean }>("DELETE", `/api/v1/connections/${encodeURIComponent(slug)}`);

// ---- Custom personal MCP servers (/api/v1/mcp/*) ----

export const listPersonalMcpServers = () => request<{ servers: PersonalMcpServer[] }>("GET", "/api/v1/mcp/servers");

export const createPersonalMcpServer = (body: {
  name?: string;
  url: string;
  headers?: Record<string, string>;
  enabled?: boolean;
}) => request<{ server: PersonalMcpServer; probe?: PersonalMcpProbeResult }>("POST", "/api/v1/mcp/servers", body);

export const updatePersonalMcpServer = (
  id: string,
  body: {
    name?: string;
    url?: string;
    headers?: Record<string, string> | null;
    enabled?: boolean;
  },
) => request<{ server: PersonalMcpServer }>("PATCH", `/api/v1/mcp/servers/${encodeURIComponent(id)}`, body);

export const deletePersonalMcpServer = (id: string) =>
  request<{ ok: boolean }>("DELETE", `/api/v1/mcp/servers/${encodeURIComponent(id)}`);

export const probePersonalMcpDraft = (body: { name?: string; url: string; headers?: Record<string, string> }) =>
  request<PersonalMcpProbeResult>("POST", "/api/v1/mcp/probe", body);

export const probePersonalMcpServer = (id: string) =>
  request<PersonalMcpProbeResult>("POST", `/api/v1/mcp/servers/${encodeURIComponent(id)}/probe`);

export const startPersonalMcpOAuth = (body: { name?: string; url: string }) =>
  request<{ authorizationUrl: string | null }>("POST", "/api/v1/mcp/oauth/start", body);

export const completePersonalMcpOAuth = (completion: string) =>
  request<{ server: PersonalMcpServer; probe: PersonalMcpProbeResult }>("POST", "/api/v1/mcp/oauth/complete", {
    completion,
  });
