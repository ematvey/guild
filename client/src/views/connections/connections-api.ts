import type { MemberConnection } from "@guild/wire/rest";
import { request } from "../../lib/api/request";

export interface MemberConnectionsSummary {
  required_missing_count: number;
  connections: MemberConnection[];
}

export const getMemberConnections = () => request<MemberConnectionsSummary>("GET", "/api/v1/connections");

export const startConnectionOAuth = (slug: string, returnTo = "/connections") =>
  request<{ authorize_url: string }>("POST", `/api/v1/connections/${encodeURIComponent(slug)}/oauth/start`, {
    return_to: returnTo,
  });

export const saveConnectionToken = (slug: string, token: string, accountLabel?: string) =>
  request<{ ok: boolean }>("POST", `/api/v1/connections/${encodeURIComponent(slug)}/token`, {
    token,
    account_label: accountLabel,
  });

export const disconnectConnection = (slug: string) =>
  request<{ ok: boolean }>("DELETE", `/api/v1/connections/${encodeURIComponent(slug)}`);
