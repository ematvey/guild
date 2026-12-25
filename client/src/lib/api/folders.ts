// Remote machine directory browsing and desktop machine pairing tokens.

import { request } from "./request";

/** One row of a directory listing. */
export interface DirEntry {
  name: string;
  is_dir: boolean;
}

/** A filesystem op on a REMOTE machine's executor socket, relayed by the
 * server (owner-scoped). `fs_list` → DirEntry[], `fs_home` → home path. */
async function machineFsRequest(
  machineId: string,
  op: "fs_list" | "fs_home",
  payload: Record<string, unknown> = {},
): Promise<unknown> {
  const v = await request<{ result: unknown }>("POST", `/api/v1/machines/${encodeURIComponent(machineId)}/fs`, {
    op,
    payload,
  });
  return v.result;
}

/** Directory listing on a remote machine (dirs first, dotfiles included). */
export async function listRemoteDir(machineId: string, path: string): Promise<DirEntry[]> {
  const v = (await machineFsRequest(machineId, "fs_list", { path })) as { entries: DirEntry[] };
  return v.entries;
}

/** The remote machine's $HOME (LINUX path); null when unknown. */
export async function remoteHome(machineId: string): Promise<string | null> {
  const v = (await machineFsRequest(machineId, "fs_home")) as { home?: string };
  return v.home || null;
}

export interface PairingToken {
  id: string;
  secret: string;
  expires_at: string;
}

/// Issues a one-time pairing code for desktop enrollment. The full code is
/// composed client-side (`g1|<server_url>|<secret>`): the server URL is
/// routing info, the secret is the credential.
export async function createPairingToken(ttlMinutes = 30): Promise<PairingToken> {
  const v = await request<PairingToken>("POST", "/api/v1/auth/pairing-tokens", { ttl_minutes: ttlMinutes });
  return { id: v.id, secret: v.secret, expires_at: v.expires_at };
}

export function pairingCode(serverUrl: string, secret: string): string {
  return `g1|${serverUrl.replace(/\/$/, "")}|${secret}`;
}
