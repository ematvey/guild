// OIDC SSO storage: one config per org (the client secret is encrypted at
// rest with the master key) and one link per user — the refresh token the
// login flow stored, which activity revalidation replays.

import { encryptSecret } from "../crypto.js";
import { ApiError } from "../errors.js";
import { withTransaction, type PlatformPool, type PoolClient } from "../db.js";
import { uuidv7 } from "../time.js";

export interface OidcConfigRow {
  id: string;
  org_id: string;
  issuer: string;
  client_id: string;
  encrypted_client_secret: string;
}

/** The user's link to the IdP: the refresh token the login flow stored and
 *  the endpoint that replays it. */
export interface OidcIdentityRow {
  user_id: string;
  config_id: string | null;
  checked_at: string;
  token_endpoint: string;
  encrypted_refresh_token: string;
}

export class OidcStore {
  constructor(readonly pool: PlatformPool) {}

  /** Upserts the org's OIDC config. `clientSecret = null` keeps the stored
   *  encrypted secret (the edit form's "leave blank to keep"). */
  async upsert(
    orgId: string,
    issuer: string,
    clientId: string,
    clientSecret: string | null,
    masterKey: Buffer,
  ): Promise<void> {
    await withTransaction(this.pool, async (db) => {
      await db.query("SELECT id FROM orgs WHERE id=$1 FOR NO KEY UPDATE", [orgId]);
      const existing = await this.get(orgId, db);
      const sameProvider = existing?.issuer === issuer && existing.client_id === clientId;
      if (clientSecret === null && !sameProvider) {
        throw ApiError.badRequest("supply the client secret for this issuer and client");
      }
      const secret = clientSecret !== null ? encryptSecret(masterKey, clientSecret) : existing!.encrypted_client_secret;
      if (sameProvider) {
        await db.query("UPDATE oidc_configs SET encrypted_client_secret=$2 WHERE org_id=$1", [orgId, secret]);
        return;
      }
      await this.clearProvider(db, orgId);
      await db.query(
        "INSERT INTO oidc_configs (id, org_id, issuer, client_id, encrypted_client_secret) VALUES ($1,$2,$3,$4,$5)",
        [uuidv7(), orgId, issuer, clientId, secret],
      );
    });
  }

  async get(orgId: string, db: PlatformPool | PoolClient = this.pool): Promise<OidcConfigRow | null> {
    const res = await db.query<OidcConfigRow>(
      "SELECT id, org_id, issuer, client_id, encrypted_client_secret FROM oidc_configs WHERE org_id=$1",
      [orgId],
    );
    return res.rows[0] ?? null;
  }

  async requireProvider(db: PoolClient, orgId: string, configId: string): Promise<void> {
    const res = await db.query("SELECT id FROM oidc_configs WHERE org_id=$1 AND id=$2 FOR SHARE", [orgId, configId]);
    if (!res.rowCount) throw ApiError.unauthorized("SSO provider changed. Sign in again.");
  }

  private async clearProvider(db: PoolClient, orgId: string): Promise<void> {
    await db.query("DELETE FROM oidc_configs WHERE org_id=$1", [orgId]);
    await db.query(
      "DELETE FROM oidc_identities i USING users u WHERE u.id=i.user_id AND u.org_id=$1 AND i.config_id IS NULL",
      [orgId],
    );
  }

  async remove(orgId: string): Promise<void> {
    await withTransaction(this.pool, async (db) => {
      await db.query("SELECT id FROM orgs WHERE id=$1 FOR NO KEY UPDATE", [orgId]);
      await this.clearProvider(db, orgId);
    });
  }

  /** A successful login replaces the grant or refreshes the existing link
   *  when the same provider issues its refresh token only on first consent. */
  async saveIdentity(
    db: PoolClient,
    userId: string,
    configId: string,
    endpoint: string,
    token: string | null,
  ): Promise<void> {
    // Use the same user → grant lock order as refusal and account deletion.
    await db.query("SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE", [userId]);
    if (token === null) {
      await db.query("DELETE FROM oidc_identities WHERE user_id=$1 AND token_endpoint<>$2", [userId, endpoint]);
      await db.query(
        "UPDATE oidc_identities SET config_id=$2, checked_at=now() WHERE user_id=$1 AND token_endpoint=$3",
        [userId, configId, endpoint],
      );
      return;
    }
    await db.query(
      `INSERT INTO oidc_identities (user_id, config_id, token_endpoint, encrypted_refresh_token, checked_at)
       VALUES ($1,$2,$3,$4,now())
       ON CONFLICT (user_id) DO UPDATE SET config_id=EXCLUDED.config_id, token_endpoint=EXCLUDED.token_endpoint,
         encrypted_refresh_token=EXCLUDED.encrypted_refresh_token, checked_at=now()`,
      [userId, configId, endpoint, token],
    );
  }

  /** Atomically captures the grant and its provider credentials when a check
   *  becomes due. The exact timestamp fences responses from superseded checks. */
  async claimRecheck(userId: string, interval: number): Promise<(OidcConfigRow & OidcIdentityRow) | null> {
    const res = await this.pool.query<OidcConfigRow & OidcIdentityRow>(
      `UPDATE oidc_identities i SET checked_at=clock_timestamp() FROM users u JOIN oidc_configs c ON c.org_id=u.org_id
       WHERE i.user_id=$1 AND u.id=i.user_id AND (i.config_id=c.id OR i.config_id IS NULL)
         AND i.checked_at < now() - make_interval(secs => $2::double precision)
       RETURNING c.id, c.org_id, c.issuer, c.client_id, c.encrypted_client_secret, i.user_id, i.config_id,
         i.checked_at::text, i.token_endpoint, i.encrypted_refresh_token`,
      [userId, interval],
    );
    return res.rows[0] ?? null;
  }

  async acceptRefresh(link: OidcConfigRow & OidcIdentityRow, rotated: string | null): Promise<void> {
    await this.pool.query(
      `UPDATE oidc_identities SET config_id=$2, encrypted_refresh_token=COALESCE($4,encrypted_refresh_token)
       WHERE user_id=$1 AND encrypted_refresh_token=$3 AND token_endpoint=$5
         AND (config_id=$2 OR config_id IS NULL) AND EXISTS (SELECT FROM oidc_configs WHERE id=$2)`,
      [link.user_id, link.id, link.encrypted_refresh_token, rotated, link.token_endpoint],
    );
  }

  async forgetRefusedGrant(db: PoolClient, link: OidcConfigRow & OidcIdentityRow): Promise<boolean> {
    const res = await db.query(
      `DELETE FROM oidc_identities WHERE user_id=$1 AND encrypted_refresh_token=$2 AND checked_at=$3::timestamptz
       AND config_id IS NOT DISTINCT FROM $5::uuid AND EXISTS (SELECT FROM oidc_configs WHERE id=$4)`,
      [link.user_id, link.encrypted_refresh_token, link.checked_at, link.id, link.config_id],
    );
    return res.rowCount === 1;
  }

  /** Guild is effectively single-org (bootstrap creates one); the public
   *  status endpoint and login flow use it to resolve the login target. */
  async firstOrgId(): Promise<string | null> {
    const res = await this.pool.query<{ id: string }>("SELECT id FROM orgs ORDER BY created_at LIMIT 1");
    return res.rows[0]?.id ?? null;
  }
}
