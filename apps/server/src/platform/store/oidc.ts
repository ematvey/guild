import type { PlatformPool, PoolClient } from "../db.js";

/** The user's link to the IdP: the refresh token the login flow stored and
 *  the endpoint that replays it. */
export interface OidcIdentityRow {
  user_id: string;
  token_endpoint: string;
  encrypted_refresh_token: string;
  provider_key: string | null;
}

export class OidcStore {
  constructor(readonly pool: PlatformPool) {}

  /** Stores (or rewrites) the user's IdP link and stamps the check as
   *  fresh: the login that just succeeded IS the check. */
  async saveIdentity(userId: string, tokenEndpoint: string, encryptedRefreshToken: string, providerKey: string): Promise<void> {
    await this.pool.query(
      `INSERT INTO oidc_identities (user_id, token_endpoint, encrypted_refresh_token, provider_key, checked_at)
       VALUES ($1, $2, $3, $4, now())
       ON CONFLICT (user_id) DO UPDATE
       SET token_endpoint = EXCLUDED.token_endpoint,
           encrypted_refresh_token = EXCLUDED.encrypted_refresh_token,
           provider_key = EXCLUDED.provider_key,
           checked_at = now()`,
      [userId, tokenEndpoint, encryptedRefreshToken, providerKey],
    );
  }

  /** One process may redeem a Member's refresh token at a time. */
  async withRefreshLock<T>(userId: string, refresh: (client: PoolClient) => Promise<T>): Promise<T | undefined> {
    const client = await this.pool.connect();
    const key = `guild-oidc-refresh:${userId}`;
    let acquired = false;
    let discard = false;
    try {
      const result = await client.query<{ acquired: boolean }>(
        "SELECT pg_try_advisory_lock(hashtextextended($1, 0)) AS acquired", [key],
      );
      acquired = result.rows[0]?.acquired === true;
      if (acquired) return await refresh(client);
    } catch (error) {
      if (!acquired) discard = true;
      throw error;
    } finally {
      if (acquired) {
        await client.query("SELECT pg_advisory_unlock(hashtextextended($1, 0))", [key]).catch(() => { discard = true; });
      }
      client.release(discard);
    }
  }

  async identity(userId: string, client: Pick<PlatformPool, "query"> = this.pool): Promise<OidcIdentityRow | null> {
    const res = await client.query<OidcIdentityRow>(
      "SELECT user_id, token_endpoint, encrypted_refresh_token, provider_key FROM oidc_identities WHERE user_id = $1",
      [userId],
    );
    return res.rows[0] ?? null;
  }

  /** Claims the user's next recheck: true for exactly one caller per
   *  interval, across processes. The claim moves `checked_at` forward, so a
   *  failed recheck waits out the interval instead of hammering the IdP. */
  async claimRecheck(client: PoolClient, link: OidcIdentityRow, intervalSeconds: number): Promise<boolean> {
    const res = await client.query(
      "UPDATE oidc_identities SET checked_at = now() " +
        "WHERE user_id = $1 AND encrypted_refresh_token = $2 " +
        "AND checked_at < now() - make_interval(secs => $3::double precision)",
      [link.user_id, link.encrypted_refresh_token, intervalSeconds],
    );
    return (res.rowCount ?? 0) > 0;
  }

  async rotateRefreshToken(client: PoolClient, link: OidcIdentityRow, encryptedRefreshToken: string): Promise<void> {
    await client.query(
      "UPDATE oidc_identities SET encrypted_refresh_token = $3 WHERE user_id = $1 AND encrypted_refresh_token = $2",
      [link.user_id, link.encrypted_refresh_token, encryptedRefreshToken],
    );
  }

  /** Guild is effectively single-org (bootstrap creates one); the public
   *  status endpoint and login flow use it to resolve the login target. */
  async firstOrgId(): Promise<string | null> {
    const res = await this.pool.query<{ id: string }>("SELECT id FROM orgs ORDER BY created_at LIMIT 1");
    return res.rows[0]?.id ?? null;
  }
}
