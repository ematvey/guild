// The Apps REST surface the page calls: one App as the viewer may call its
// safe read-only functions, the signed page link, a data-function call,
// owner team access simulation, sharing and delete.
// The list itself is socket state (apps-store.ts).

import { request } from "../../lib/api/request";
import type { App, AppParam, TeamAppSimulation } from "@guild/wire/rest";

/** One safe data function as the viewer sees it. */
export interface ViewerFunction {
  name: string;
  description: string;
  integration: string;
  /** Human-readable Integration label when the gateway knows it. */
  integration_label?: string;
  tool: string;
  params: { [name: string]: AppParam };
  /** The tool's class; null when the viewer cannot reach it. */
  class: string | null;
  available: boolean;
  /** True when the viewer's Team has access but they must connect their own OAuth account. */
  needs_connection?: boolean;
  /** Apps are safe-tools-only and never prompt for confirmation. */
  confirm: boolean;
  granted: boolean;
  /** The function's fixed arguments, with `{"$param"}` holes. */
  args: { [key: string]: unknown };
  reason: string | null;
}

export interface AppDetail {
  app: App;
  functions: ViewerFunction[];
  access_status?: "ready" | "needs_connection" | "unavailable";
  missing_connections?: string[];
  missing_tools?: string[];
  team_access?: TeamAppSimulation[];
}

export type CallResult = { ok: true; content: string; meta: unknown } | { ok: false; error: string };

const base = (id: string) => `/api/v1/apps/${encodeURIComponent(id)}`;

export const getAppDetail = (id: string) => request<AppDetail>("GET", base(id));

export const getAppTeamAccess = (id: string) =>
  request<{ teams: TeamAppSimulation[] }>("GET", `${base(id)}/team-access`);

export const getAppPageLink = (id: string) =>
  request<{ path: string; version: number }>("GET", `${base(id)}/page_link`);

export const callAppFunction = (id: string, name: string, params: unknown) =>
  request<CallResult>("POST", `${base(id)}/functions/${encodeURIComponent(name)}`, { params });

export const deleteApp = (id: string) => request<{ deleted: boolean }>("DELETE", base(id));
