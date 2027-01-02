// Registered machines with their live socket state and approved root folders.
// Rows arrive in the member socket's `machine_list` frame; this module declares
// the types and the registry writes (deauthorization and approved roots).

import type { HarnessHealthInfo, TeamExecutor } from "./executors";
import { request } from "./request";

export interface MachineRoot {
  id: string;
  label: string;
  folder: string;
  created_at: string;
}

export interface MachineInfo {
  machine_id: string;
  name: string;
  device_name?: string;
  os?: string;
  os_version?: string;
  app_version?: string;
  last_ip?: string;
  first_connected_at: string;
  last_connected_at: string;
  last_seen_at: string;
  /** The machine's singleton socket is live right now. */
  connected: boolean;
  /** Member-approved local folders accessible on this Machine. */
  roots?: MachineRoot[];
  /** External CLI/ACP harnesses discovered on this Machine. */
  harnesses?: HarnessHealthInfo[];
  /** Timestamp of the most recent harness/hardware telemetry report. */
  telemetry_updated_at?: string;
}

/** Projects a Member's connected personal Machine into the shared executor shape
 *  used by swarm placement and external harness/model discovery. */
export function personalMachineToExecutor(m: MachineInfo): TeamExecutor {
  return {
    machine_id: m.machine_id,
    org_id: "",
    owner_kind: "member",
    label: m.name || null,
    device_name: m.device_name ?? null,
    os: m.os ?? null,
    os_version: m.os_version ?? null,
    app_version: m.app_version ?? null,
    last_ip: m.last_ip ?? null,
    pool: "",
    allowed_teams: [],
    allow_channels: false,
    max_concurrent_runs: 0,
    exec_policy_name: "",
    harnesses: m.harnesses ?? [],
    telemetry_updated_at: m.telemetry_updated_at ?? null,
    first_connected_at: m.first_connected_at,
    last_connected_at: m.last_connected_at,
    last_seen_at: m.last_seen_at,
    online: m.connected,
    roots: m.roots ?? [],
  };
}

/** Lists paired personal Machines for the signed-in Member (initial seed when socket has not yet pushed). */
export async function listMachines(): Promise<MachineInfo[]> {
  const res = await request<{ machines?: MachineInfo[] }>("GET", "/api/v1/machines");
  return res?.machines ?? [];
}

/** Renames a paired Machine's display label. The reported device name stays intact. */
export async function renameMachine(machineId: string, label: string): Promise<MachineInfo> {
  return request<MachineInfo>("PATCH", `/api/v1/machines/${encodeURIComponent(machineId)}`, { label });
}

/** Forgets a machine: drops its registry row, revokes the session it paired
 *  with and closes its socket. Chats that ran on it fall back to the server
 *  executor. A machine with bound projects refuses (409) — the message names
 *  them. */
export async function deauthorizeMachine(machineId: string): Promise<void> {
  await request<unknown>("DELETE", `/api/v1/machines/${encodeURIComponent(machineId)}`);
}

/** Approves a local folder on an owned paired Machine for dynamic agent access. */
export async function addMachineRoot(
  machineId: string,
  folder: string,
  label?: string,
): Promise<{ root: MachineRoot; machine: MachineInfo }> {
  return request<{ root: MachineRoot; machine: MachineInfo }>(
    "POST",
    `/api/v1/machines/${encodeURIComponent(machineId)}/roots`,
    { folder, ...(label ? { label } : {}) },
  );
}

/** Revokes an approved local folder on an owned paired Machine. */
export async function removeMachineRoot(machineId: string, rootId: string): Promise<void> {
  await request<unknown>(
    "DELETE",
    `/api/v1/machines/${encodeURIComponent(machineId)}/roots/${encodeURIComponent(rootId)}`,
  );
}
