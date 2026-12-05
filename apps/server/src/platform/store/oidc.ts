import type { PlatformPool } from "../db.js";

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

  async identity(userId: string): Promise<OidcIdentityRow | null> {
    const res = await this.pool.query<OidcIdentityRow>(
      "SELECT user_id, token_endpoint, encrypted_refresh_token, provider_key FROM oidc_identities WHERE user_id = $1",
      [userId],
    );
    return res.rows[0] ?? null;
  }

  /** Claims the user's next recheck: true for exactly one caller per
   *  interval, across processes. The claim moves `checked_at` forward, so a
   *  failed recheck waits out the interval instead of hammering the IdP. */
  async claimRecheck(link: OidcIdentityRow, intervalSeconds: number): Promise<boolean> {
    const res = await this.pool.query(
      "UPDATE oidc_identities SET checked_at = now() " +
        "WHERE user_id = $1 AND encrypted_refresh_token = $2 " +
        "AND checked_at < now() - make_interval(secs => $3::double precision)",
      [link.user_id, link.encrypted_refresh_token, intervalSeconds],
    );
    return (res.rowCount ?? 0) > 0;
  }

  async rotateRefreshToken(link: OidcIdentityRow, encryptedRefreshToken: string): Promise<void> {
    await this.pool.query(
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
