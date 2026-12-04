// Installed Skills are synchronized with each Member's paired machines.
import type { RegistryStore } from "../platform/store/registry.js";
import type { MachineRow, MachineStore } from "../platform/store/machines.js";
import type { SkillStore } from "../platform/store/skills.js";
import type { MachineRequestResult } from "../hub/index.js";

export interface SkillRuntimeDeps {
  log: { warn(message: string): void };
  registry: Pick<RegistryStore, "itemControl" | "getVersionMeta">;
  skills: Pick<SkillStore, "listForUser">;
  machines?: Pick<MachineStore, "listForUser">;
  selfBaseUrl?: string;
  machineOnline?(machineId: string): boolean;
  machineRequest?(args: { machineId: string; orgId: string; op: string; payload: unknown }): Promise<MachineRequestResult>;
}

export function validSkillSlug(slug: string): boolean {
  return /^[a-z0-9_-]{1,64}$/.test(slug);
}

export class SkillRuntime {
  constructor(private readonly deps: SkillRuntimeDeps) {}

  async syncPayload(
    orgId: string,
    userId: string,
  ): Promise<{
    skills: Array<{
      slug: string;
      version: string;
      bundle_sha256: string;
      publisher?: string;
      published_at?: string;
      url?: string;
    }>;
  }> {
    let installs: Array<{ slug: string; pinned_version: string | null }>;
    try {
      installs = await this.deps.skills.listForUser(orgId, userId);
    } catch (error) {
      throw new Error(`install list failed: ${(error as Error).message}`);
    }
    const skills: Array<{
      slug: string;
      version: string;
      bundle_sha256: string;
      publisher?: string;
      published_at?: string;
      url?: string;
    }> = [];
    for (const install of installs) {
      try {
        const version =
          install.pinned_version ??
          (await this.deps.registry.itemControl(orgId, "skill", install.slug))?.latest_version ??
          null;
        if (version === null) {
          this.deps.log.warn(`skills sync: ${install.slug} has no published version — entry dropped`);
          continue;
        }
        const meta = await this.deps.registry.getVersionMeta(orgId, "skill", install.slug, version);
        if (meta === null) {
          this.deps.log.warn(`skills sync: ${install.slug}@${version} has no version row — entry dropped`);
          continue;
        }
        skills.push({
          slug: install.slug,
          version,
          bundle_sha256: meta.bundle_sha256 ?? "",
          ...(meta.publisher_label != null && meta.publisher_label !== "" ? { publisher: meta.publisher_label } : {}),
          ...(meta.published_at != null && meta.published_at !== "" ? { published_at: meta.published_at } : {}),
          ...(this.deps.selfBaseUrl !== undefined
            ? { url: `${this.deps.selfBaseUrl}/api/v1/registry/skill/${install.slug}/${version}/bundle` }
            : {}),
        });
      } catch (error) {
        this.deps.log.warn(`skills sync: ${install.slug} meta lookup failed: ${(error as Error).message}`);
      }
    }
    return { skills };
  }

  /** The fleet sync push (spec §4): the user's install list is the
   *  machine's desired state — the machine converges by fetching the
   *  pinned bundles and dropping locally-held slugs the list omits — an
   *  uninstall's row is gone, so absence is the removal signal and no
   *  removed tombstones are tracked. One push per machine row the hub
   *  reports live; the pushes are fire-and-forget — syncUser returns once
   *  they are dispatched, and a per-machine failure is logged without
   *  touching the other machines (the ClickHouse sink's never-throw
   *  discipline, per machine). No machine store, no machines, or a store
   *  failure → silent no-op (logged).
   *
   *  Only change triggers push (install/pin/uninstall) — the empty list
   *  is a meaningful "you should have nothing" converge frame. Connect
   *  time does NOT push: the machine pulls the same payload itself
   *  (`GET /api/v1/skills/sync-payload`), which also converges the
   *  empty-pin case without adding frames to the machine-connect stream
   *  the WS golden replay pins byte-exactly. */
  async syncUser(orgId: string, userId: string): Promise<void> {
    const machines = this.deps.machines;
    if (machines === undefined) return;
    let rows: MachineRow[];
    try {
      rows = await machines.listForUser(orgId, userId);
    } catch (error) {
      this.deps.log.warn(`skills sync skipped: machine list failed: ${(error as Error).message}`);
      return;
    }
    if (rows.length === 0) return;
    let payload: { skills: Array<{ slug: string; version: string; bundle_sha256: string; url?: string }> };
    try {
      payload = await this.syncPayload(orgId, userId);
    } catch (error) {
      this.deps.log.warn(`skills sync skipped: install list failed: ${(error as Error).message}`);
      return;
    }
    for (const row of rows) {
      if (this.deps.machineOnline?.(row.machine_id) === false) continue;
      const pending = this.deps.machineRequest?.({
        machineId: row.machine_id,
        orgId,
        op: "skills.sync_v1",
        payload,
      });
      if (pending === undefined) continue;
      void pending
        .then((result) => {
          if (!result.ok) {
            const detail = result.error.message !== undefined ? `: ${result.error.message}` : "";
            this.deps.log.warn(`skills sync push to ${row.machine_id} failed (${result.error.kind}${detail})`);
          }
        })
        .catch((error) => {
          this.deps.log.warn(`skills sync push to ${row.machine_id} failed: ${(error as Error).message}`);
        });
    }
  }
}
