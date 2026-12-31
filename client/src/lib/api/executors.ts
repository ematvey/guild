// Admin REST client for non-personal Team Executors (`/api/v1/org/executors`).

import { request } from "./request";

export interface ExecutorRoot {
  id: string;
  label: string;
  folder: string;
  isolation_mode?: "shared" | "worktree" | string;
  created_at: string;
}

export interface HarnessHealthInfo {
  harness: string;
  display_name?: string;
  installed?: boolean;
  binary_path?: string;
  status: string;
  signed_in: boolean;
  models?: string[];
  remaining_pct?: number;
  reset_at?: string;
  account_label?: string;
  error?: string;
}

export interface TeamExecutor {
  machine_id: string;
  org_id: string;
  owner_kind: "org" | "member" | string;
  label: string | null;
  device_name: string | null;
  os: string | null;
  os_version: string | null;
  app_version: string | null;
  last_ip: string | null;
  pool: string;
  allowed_teams: string[];
  allow_channels: boolean;
  max_concurrent_runs: number;
  exec_policy_name: string;
  first_connected_at: string;
  last_connected_at: string;
  last_seen_at: string;
  online: boolean;
  roots: ExecutorRoot[];
  harnesses?: HarnessHealthInfo[];
  harness_status?: HarnessHealthInfo[];
  telemetry_updated_at?: string | null;
}

export interface CreateEnrollmentTokenInput {
  pool?: string;
  allowed_teams?: string[];
  allow_channels?: boolean;
  ttl_minutes?: number;
}

export interface TeamEnrollmentToken {
  token: string;
  expires_at: string;
}

export interface UpdateTeamExecutorPatch {
  label?: string;
  pool?: string;
  allowed_teams?: string[];
  allow_channels?: boolean;
  max_concurrent_runs?: number;
  exec_policy_name?: string;
}

function normalizeExecutor(ex: TeamExecutor): TeamExecutor {
  return {
    ...ex,
    harnesses: ex.harnesses ?? ex.harness_status ?? [],
  };
}

/** Lists all org-owned Team Executors with live online status and configured roots. */
export async function listTeamExecutors(): Promise<TeamExecutor[]> {
  const res = await request<{ executors: TeamExecutor[] }>("GET", "/api/v1/org/executors");
  return (res.executors ?? []).map(normalizeExecutor);
}

/** Issues a one-time org enrollment token for a headless `guild-runner`. */
export async function createTeamEnrollmentToken(
  input: CreateEnrollmentTokenInput = {},
): Promise<TeamEnrollmentToken> {
  return request<TeamEnrollmentToken>("POST", "/api/v1/org/executors/enrollment-tokens", input);
}

/** Updates configuration on an org-owned Team Executor. */
export async function updateTeamExecutor(
  machineId: string,
  patch: UpdateTeamExecutorPatch,
): Promise<TeamExecutor> {
  const ex = await request<TeamExecutor>("PATCH", `/api/v1/org/executors/${encodeURIComponent(machineId)}`, patch);
  return normalizeExecutor(ex);
}

/** Deletes an org-owned Team Executor and disconnects its live socket. */
export async function deleteTeamExecutor(machineId: string): Promise<void> {
  await request<unknown>("DELETE", `/api/v1/org/executors/${encodeURIComponent(machineId)}`);
}
