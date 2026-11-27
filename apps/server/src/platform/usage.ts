// Usage-event sink — ClickHouse. The
// shared usage_events table/columns; unreachable ClickHouse must never
// break model calls: failures are logged and dropped.

import { clickhouseDateTime, type ClickhouseClient } from "./clickhouse.js";
import { uuidv7 } from "./time.js";
import { ApiError } from "./errors.js";
import type { PlatformPool } from "./db.js";
import { dedupedUsageEvents } from "./store/usage.js";

export interface UsageEvent {
  ts: Date;
  org_id: string;
  user_id: string;
  team_id: string | null;
  session_id: string;
  model: string;
  provider: string;
  tokens_in: number;
  tokens_out: number;
  cost_usd: number;
  request_id: string;
}

/** Cost from org-configured per-model prices (USD per million tokens). */
export function usageCostUsd(tokensIn: number, tokensOut: number, priceIn: number, priceOut: number): number {
  return (tokensIn / 1_000_000) * priceIn + (tokensOut / 1_000_000) * priceOut;
}

/** The user's earliest-created team in the org (membership has no primary
 *  flag), or null without a pool. */
export async function primaryTeamId(pool: PlatformPool | null, userId: string, orgId: string): Promise<string | null> {
  if (pool === null) return null;
  const res = await pool.query<{ id: string }>(
    "SELECT t.id FROM teams t JOIN team_members m ON m.team_id = t.id " +
      "WHERE m.user_id = $1 AND t.org_id = $2 ORDER BY t.created_at, t.id LIMIT 1",
    [userId, orgId],
  );
  return res.rows[0]?.id ?? null;
}

export class UsageSink {
  private pool: PlatformPool | null = null;
  private ready: Promise<void> | null = null;
  /** Records started and not yet settled (they never reject). */
  private readonly writes = new Set<Promise<void>>();

  constructor(readonly client: ClickhouseClient) {}

  /** Resolves once every record started before (or while) it waits has
   *  landed or been dropped. Tests read usage rows after it instead of
   *  sleeping. */
  async idle(): Promise<void> {
    while (this.writes.size > 0) await Promise.all([...this.writes]);
  }

  attachPool(pool: PlatformPool): void {
    this.pool = pool;
  }

  /** Share initialization across accounting writes and quota reads. Retry a failed attempt. */
  private ensureOnce(): Promise<void> {
    if (this.ready === null) {
      this.ready = this.client.ensureUsageTable().catch((error: unknown) => {
        this.ready = null;
        throw error;
      });
    }
    return this.ready;
  }

  /** Records one event; team attribution fills the user's earliest team.
   *  Every failure is logged and dropped (spec: ClickHouse unavailability
   *  never breaks a model call). */
  record(event: UsageEvent): Promise<void> {
    const write = this.write(event);
    this.writes.add(write);
    void write.then(() => this.writes.delete(write));
    return write;
  }

  private async write(event: UsageEvent): Promise<void> {
    try {
      await this.ensureOnce();
      let teamId = event.team_id;
      if (teamId === null) teamId = await primaryTeamId(this.pool, event.user_id, event.org_id);
      await this.client.insert("usage_events", [
        {
          ts: clickhouseDateTime(event.ts),
          org_id: event.org_id,
          user_id: event.user_id,
          team_id: teamId,
          session_id: event.session_id,
          model: event.model,
          provider: event.provider,
          tokens_in: event.tokens_in,
          tokens_out: event.tokens_out,
          cost_usd: event.cost_usd,
          request_id: event.request_id,
        },
      ]);
    } catch (error) {
      console.warn(`usage event dropped: ${errorText(error)}`);
    }
  }

  /** Month-to-date spend for one (org, model). Quota reads fail closed. */
  async monthSpend(orgId: string, model: string): Promise<number> {
    await this.ensureOnce();
    const startOfMonth = startOfMonthUtc();
    const rows = await this.client.query(
      `SELECT coalesce(sum(cost_usd), 0) AS spent FROM ${dedupedUsageEvents("org_id = toUUID(?) AND model = ? AND ts >= toDateTime(?)")}`,
      [orgId, model, startOfMonth.getTime() / 1000],
    );
    const raw = rows[0]?.spent;
    const spent = typeof raw === "string" && raw.trim() !== "" ? Number(raw) : raw;
    if (typeof spent !== "number" || !Number.isFinite(spent)) throw new Error("invalid monthly spend");
    return spent;
  }
}

/** Route quota enforcement (spec §4.5): reject when month-to-date spend for
 *  (org, model) has reached the route's monthly cap. */
export async function enforceQuota(
  usage: UsageSink,
  orgId: string,
  model: string,
  route: { quotaMonthlyUsd: number | null },
): Promise<void> {
  if (route.quotaMonthlyUsd === null) return;
  const spent = await usage.monthSpend(orgId, model).catch((error: unknown) => {
    throw ApiError.internal(`quota check failed: ${errorText(error)}`);
  });
  if (spent >= route.quotaMonthlyUsd) {
    throw new ApiError(
      429,
      "quota_exceeded",
      `monthly quota for this model reached (${spent.toFixed(2)} >= ${route.quotaMonthlyUsd.toFixed(2)} USD)`,
    );
  }
}

export function startOfMonthUtc(now = new Date()): Date {
  return new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), 1));
}

export function startOfDayUtc(now = new Date()): Date {
  return new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate()));
}

export function newRequestId(): string {
  return uuidv7();
}

export function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
