// Orgs, users (managed + OIDC accounts), sessions over the platform
// tables. Column meanings follow apps/server/migrations/*.sql.

import { randomToken, sha256Hex, verifyPassword, hashPassword } from "../crypto.js";
import { ApiError } from "../errors.js";
import { withTransaction, type PlatformPool, type PoolClient } from "../db.js";
import { jsonbText } from "../domain/text.js";
import { pgTimestampToRfc3339, utcText, uuidv7 } from "../time.js";

/** Minimal org-event capability injected by the composition root — the
 *  store must not depend on the events store directly (DAL stays flat:
 *  store-to-store wiring is the context's job). */
export type EmitOrgEvent = (orgId: string, kind: string, payload: unknown) => Promise<unknown>;

/** UserListRow —
 *  the admin user list and team-member lists share this shape. */
export interface UserListRow {
  id: string;
  email: string;
  role: string;
  identity_type: string;
  created_at: string;
}

export interface UserRow {
  id: string;
  org_id: string;
  email: string;
  role: string;
  identity_type: string;
  display_name: string | null;
  avatar_url: string | null;
  /** Set when the user finishes (or skips) the first-run onboarding wizard;
   *  null = the wizard should show on the next web login. */
  onboarded_at: Date | null;
  /** The auth generation of the session this row was validated through
   *  (undefined for rows read any other way). Credentials minted by the
   *  request are stamped with it. */
  session_generation?: number;
}

const USER_COLUMNS = "id, org_id, email, role, identity_type, display_name, avatar_url, onboarded_at";

interface UserAuthGenDbRow extends UserRow {
  password_hash: string;
  auth_generation: number;
}

export class IdentityStore {
  constructor(
    readonly pool: PlatformPool,
    private readonly emitOrgEvent?: EmitOrgEvent,
  ) {}

  /** Creates the first org + admin user. No-op if the email already has a
   *  user (reconnect flow); refuses new emails once users exist. The
   *  setup transaction checks for users after it reserves the setup row. */
  /** How many user rows exist (across orgs). */
  async userCount(): Promise<number> {
    const res = await this.pool.query<{ count: string }>("SELECT COUNT(*) AS count FROM users");
    return Number(res.rows[0]?.count ?? 0);
  }

  async ensureBootstrapAdmin(email: string, password: string): Promise<string> {
    const hash = [...password].length < 8 ? null : await hashPassword(password);
    return withTransaction(this.pool, async (client) => {
      await client.query("INSERT INTO server_kv (key, value) VALUES ('bootstrap_admin', '') ON CONFLICT DO NOTHING");
      await client.query("SELECT key FROM server_kv WHERE key = 'bootstrap_admin' FOR UPDATE");
      const existing = await client.query<UserRow>(`SELECT ${USER_COLUMNS} FROM users WHERE email = $1`, [email]);
      if (existing.rows.length > 0) {
        return existing.rows[0]!.id;
      }
      const count = await client.query<{ count: number }>("SELECT COUNT(*) AS count FROM users");
      if (count.rows[0]!.count !== 0) {
        throw new Error("org already has users");
      }
      if (hash === null) {
        throw new Error("password must be at least 8 characters");
      }
      const orgId = uuidv7();
      const userId = uuidv7();
      await client.query("INSERT INTO orgs (id, name) VALUES ($1, $2)", [orgId, "org"]);
      await client.query(
        "INSERT INTO users (id, org_id, email, password_hash, role, identity_type) " +
          "VALUES ($1, $2, $3, $4, 'admin', 'managed')",
        [userId, orgId, email, hash],
      );
      return userId;
    });
  }

  /** Finds an existing user by email within an org (any identity type). */
  async findByEmail(orgId: string, email: string): Promise<UserRow | null> {
    const res = await this.pool.query<UserRow>(`SELECT ${USER_COLUMNS} FROM users WHERE org_id = $1 AND email = $2`, [
      orgId,
      email,
    ]);
    return res.rows[0] ?? null;
  }

  /** Email lookup across orgs (bootstrap/single-org flows). */
  async findByEmailAny(email: string): Promise<UserRow | null> {
    const res = await this.pool.query<UserRow>(`SELECT ${USER_COLUMNS} FROM users WHERE email = $1`, [email]);
    return res.rows[0] ?? null;
  }

  async getUser(id: string): Promise<UserRow> {
    const res = await this.pool.query<UserRow>(`SELECT ${USER_COLUMNS} FROM users WHERE id = $1`, [id]);
    if (res.rows.length === 0) throw ApiError.notFound("no such user");
    return res.rows[0]!;
  }

  /** The rows of the given users that exist, in one read. */
  async getUsers(ids: readonly string[]): Promise<UserRow[]> {
    if (ids.length === 0) return [];
    const res = await this.pool.query<UserRow>(`SELECT ${USER_COLUMNS} FROM users WHERE id = ANY($1::uuid[])`, [ids]);
    return res.rows;
  }

  /** The user's approval policy. "no such user" (404) is distinct from
   *  "user with NULL policy" — the latter is the normal server-default
   *  case. */
  async approval(userId: string): Promise<unknown> {
    const res = await this.pool.query<{ approval: unknown }>("SELECT approval FROM users WHERE id = $1", [userId]);
    if (res.rows.length === 0) throw ApiError.notFound("no such user");
    return res.rows[0]!.approval;
  }

  /** Stores (or with null, clears) the user's approval policy. */
  async setApproval(userId: string, approval: unknown): Promise<void> {
    await this.pool.query("UPDATE users SET approval = $2 WHERE id = $1", [
      userId,
      approval === null ? null : jsonbText(approval),
    ]);
  }

  /** Creates a managed user (admin console): email + password + role. A
   *  duplicate email is a 409; the org event "member.joined" is
   *  best-effort. */
  async createUserManaged(orgId: string, email: string, password: string, role: string): Promise<UserRow> {
    const hash = await hashPassword(password);
    try {
      const res = await this.pool.query<UserRow>(
        `INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
         VALUES ($1, $2, $3, $4, $5, 'managed')
         RETURNING ${USER_COLUMNS}`,
        [uuidv7(), orgId, email, hash, role],
      );
      const user = res.rows[0]!;
      // org event: member joined; best-effort
      try {
        await this.emitOrgEvent?.(orgId, "member.joined", { email, user_id: user.id });
      } catch {
        // best-effort
      }
      return user;
    } catch (error) {
      if ((error as { code?: string }).code === "23505") {
        throw ApiError.conflict("email_taken", "a user with this email already exists");
      }
      throw error;
    }
  }

  async oidcSubject(userId: string, orgId: string, issuer: string): Promise<string | null> {
    const result = await this.pool.query<{ oidc_subject: string }>(
      "SELECT oidc_subject FROM users WHERE id = $1 AND org_id = $2 AND oidc_issuer = $3 AND identity_type = 'oidc'",
      [userId, orgId, issuer],
    );
    return result.rows[0]?.oidc_subject ?? null;
  }

  async findByOidcSubject(orgId: string, issuer: string, subject: string): Promise<UserRow | null> {
    const res = await this.pool.query<UserRow>(
      `SELECT ${USER_COLUMNS} FROM users WHERE org_id = $1 AND oidc_issuer = $2 AND oidc_subject = $3`,
      [orgId, issuer, subject],
    );
    return res.rows[0] ?? null;
  }

  /** Bind a verified issuer and subject, including the first login of an
   * existing OIDC Member. Only the initial binding can use the verified email. */
  async resolveOidcUser(
    orgId: string, issuer: string, subject: string, email: string,
    displayName: string | null, avatarUrl: string | null,
  ): Promise<UserRow> {
    try {
      return await withTransaction(this.pool, async (client) => {
        await client.query("SELECT id FROM orgs WHERE id = $1 FOR NO KEY UPDATE", [orgId]);
        const bound = (await client.query<UserRow>(
          `SELECT ${USER_COLUMNS} FROM users WHERE org_id = $1 AND oidc_issuer = $2 AND oidc_subject = $3 FOR UPDATE`,
          [orgId, issuer, subject],
        )).rows[0];
        if (bound) {
          if (bound.display_name === displayName && bound.avatar_url === avatarUrl) return bound;
          await client.query("UPDATE users SET display_name = $2, avatar_url = $3 WHERE id = $1",
            [bound.id, displayName, avatarUrl]);
          return { ...bound, display_name: displayName, avatar_url: avatarUrl };
        }
        const existing = (await client.query<UserRow>(
          `UPDATE users SET oidc_issuer = $3, oidc_subject = $4, display_name = $5, avatar_url = $6
           WHERE org_id = $1 AND email = $2 AND identity_type = 'oidc' AND oidc_issuer IS NULL
           RETURNING ${USER_COLUMNS}`,
          [orgId, email, issuer, subject, displayName, avatarUrl],
        )).rows[0];
        if (existing) return existing;

        const hash = await hashPassword(randomToken().slice(0, 48));
        return (await client.query<UserRow>(
          `INSERT INTO users
             (id, org_id, email, password_hash, role, identity_type, display_name, avatar_url, oidc_issuer, oidc_subject)
           VALUES ($1, $2, $3, $4, 'member', 'oidc', $5, $6, $7, $8)
           RETURNING ${USER_COLUMNS}`,
          [uuidv7(), orgId, email, hash, displayName, avatarUrl, issuer, subject],
        )).rows[0]!;
      });
    } catch (error) {
      if ((error as { code?: string }).code === "23505") {
        throw ApiError.conflict("email_taken", "this email belongs to a different account");
      }
      throw error;
    }
  }

  async markOnboarded(userId: string): Promise<void> {
    await this.pool.query("UPDATE users SET onboarded_at = now() WHERE id = $1 AND onboarded_at IS NULL", [userId]);
  }

  /** Password authentication. Returns the user's auth generation, which the
   *  session issuance must stamp: a reset that commits after this validation
   *  bumps the generation, so any session created from this stale validation
   *  never validates. */
  async authenticateWithGeneration(email: string, password: string): Promise<[UserRow, number]> {
    const res = await this.pool.query<UserAuthGenDbRow>(
      `SELECT ${USER_COLUMNS}, password_hash, auth_generation FROM users WHERE email = $1`,
      [email],
    );
    const row = res.rows[0];
    if (!row || !(await verifyPassword(password, row.password_hash))) {
      throw new ApiError(401, "invalid_credentials", "invalid email or password");
    }
    const { password_hash: _ph, auth_generation: _ag, ...user } = row;
    return [user, row.auth_generation];
  }

  /** Session creation stamping the user's CURRENT auth generation. */
  async createSession(userId: string): Promise<[string, string]> {
    const token = randomToken();
    await this.pool.query(
      `INSERT INTO sessions (token_hash, user_id, expires_at, auth_generation)
       VALUES ($1, $2, $3, (SELECT auth_generation FROM users WHERE id = $2))`,
      [sha256Hex(token), userId, new Date(Date.now() + 30 * 24 * 3600 * 1000)],
    );
    return [uuidv7(), token];
  }

  /** Session issuance from a credential validated EARLIER (password
   *  verification or pairing-code redemption): the session stamps the
   *  generation captured at validation, so a password reset that committed
   *  in between leaves this session unable to validate. */
  async createSessionForCredential(userId: string, authGeneration: number): Promise<[string, string]> {
    const token = randomToken();
    await this.pool.query(
      "INSERT INTO sessions (token_hash, user_id, expires_at, auth_generation) VALUES ($1, $2, $3, $4)",
      [sha256Hex(token), userId, new Date(Date.now() + 30 * 24 * 3600 * 1000), authGeneration],
    );
    return [uuidv7(), token];
  }

  async validateSession(token: string): Promise<UserRow> {
    const res = await this.pool.query<UserRow>(
      `SELECT ${USER_COLUMNS}, s.auth_generation AS session_generation
       FROM sessions s JOIN users u ON u.id = s.user_id
       WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > now()
         AND s.auth_generation = u.auth_generation`,
      [sha256Hex(token)],
    );
    const row = res.rows[0];
    if (!row) throw ApiError.unauthorized("invalid or expired session");
    return row;
  }

  /** Refresh only a still-valid session whose auth generation matches the
   *  user's (a reset makes the session dead, not refreshable). Revocation
   *  and expiry are final. */
  async refreshSession(token: string): Promise<void> {
    const res = await this.pool.query(
      `UPDATE sessions s SET expires_at = now() + interval '30 days'
       FROM users u
       WHERE s.user_id = u.id AND s.token_hash = $1 AND s.revoked_at IS NULL
         AND s.expires_at > now() AND s.auth_generation = u.auth_generation`,
      [sha256Hex(token)],
    );
    if (res.rowCount === 0) throw ApiError.unauthorized("invalid or expired session");
  }

  async revokeSession(token: string): Promise<void> {
    await this.pool.query("UPDATE sessions SET revoked_at = now() WHERE token_hash = $1", [sha256Hex(token)]);
  }

  /** Revokes a session by its stored hash (the ws ticket's form), for callers
   *  that hold the hash and not the token — machine deauthorization. */
  async revokeSessionHash(hash: string): Promise<void> {
    await this.pool.query("UPDATE sessions SET revoked_at = now() WHERE token_hash = $1", [hash]);
  }

  /** The (session_hash, expires_at) a live bearer token maps to — the ws
   *  ticket mints this identity (session_grant). Only a still-valid
   *  session resolves. */
  async sessionGrant(token: string): Promise<[string, Date]> {
    const hash = sha256Hex(token);
    return [hash, await this.sessionExpiry(hash)];
  }

  /** The expiry of a still-valid session row by token hash; invalid/expired
   *  or generation-superseded rows are unauthorized. */
  async sessionExpiry(hash: string): Promise<Date> {
    const res = await this.pool.query<{ expires_at: Date }>(
      `SELECT s.expires_at FROM sessions s JOIN users u ON u.id = s.user_id
       WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > now()
         AND s.auth_generation = u.auth_generation`,
      [hash],
    );
    const row = res.rows[0];
    if (!row) throw ApiError.unauthorized("invalid or expired session");
    return new Date(row.expires_at);
  }

  /** Admin user list (UserListRow: id, email, role, identity_type,
   *  created_at). */
  async listUsers(orgId: string): Promise<UserListRow[]> {
    const res = await this.pool.query(
      "SELECT id, email, role, identity_type, " +
        utcText("created_at") +
        " AS created_at " +
        "FROM users WHERE org_id = $1 ORDER BY created_at",
      [orgId],
    );
    return res.rows.map((r: Record<string, unknown>) => ({
      id: r.id as string,
      email: r.email as string,
      role: r.role as string,
      identity_type: r.identity_type as string,
      created_at: pgTimestampToRfc3339(r.created_at as string),
    }));
  }

  /** Updates a managed user (role change and/or password reset); omitted
   *  fields stay unchanged. The user must belong to the org. A password
   *  reset revokes the user's sessions, pairing tokens, and api keys — the
   *  old credentials must not keep working. Demoting the org's last admin
   *  is a 409. */
  async updateUser(orgId: string, userId: string, role: string | null, password: string | null): Promise<UserListRow> {
    const hash = password === null ? null : await hashPassword(password);
    return withTransaction(this.pool, async (client) => {
      // All admin removals serialize on the same org row, including deletes.
      await client.query("SELECT id FROM orgs WHERE id = $1 FOR UPDATE", [orgId]);
      const targetRes = await client.query("SELECT role FROM users WHERE id = $1 AND org_id = $2", [userId, orgId]);
      const targetRole = (targetRes.rows[0]?.role as string | undefined) ?? null;
      if (targetRole === "admin" && role !== null && role !== "admin") {
        const othersRes = await client.query(
          "SELECT count(*) FROM users WHERE org_id = $1 AND role = 'admin' AND id <> $2",
          [orgId, userId],
        );
        if (Number(othersRes.rows[0].count) === 0) {
          throw ApiError.conflict("last_admin", "cannot demote the last admin");
        }
      }
      const res = await client.query(
        "UPDATE users SET role = COALESCE($2::text, role), " +
          "password_hash = COALESCE($3::text, password_hash) " +
          "WHERE id = $1 AND org_id = $4 " +
          "RETURNING id, email, role, identity_type, " +
          utcText("created_at") +
          " AS created_at",
        [userId, role, hash, orgId],
      );
      if (res.rows.length === 0) throw ApiError.notFound("no such user");
      if (password !== null) {
        await this.revokeCredentials(client, userId);
      }
      const r = res.rows[0] as Record<string, unknown>;
      return {
        id: r.id as string,
        email: r.email as string,
        role: r.role as string,
        identity_type: r.identity_type as string,
        created_at: pgTimestampToRfc3339(r.created_at as string),
      };
    });
  }

  /** Revokes every credential the user holds and bumps the auth generation
   *  so anything minted from an older validation stops validating: sessions,
   *  unused pairing tokens, api keys. Runs inside the caller's transaction. */
  private async revokeCredentials(client: PoolClient, userId: string): Promise<void> {
    await client.query("UPDATE users SET auth_generation = auth_generation + 1 WHERE id = $1", [userId]);
    await client.query("DELETE FROM pairing_tokens WHERE user_id = $1 AND used_at IS NULL", [userId]);
    await client.query(
      "UPDATE api_keys SET revoked_at = now() WHERE (user_id = $1 OR created_by = $1) AND revoked_at IS NULL",
      [userId],
    );
    await client.query("UPDATE sessions SET revoked_at = now() WHERE user_id = $1", [userId]);
  }

  /** Revoke only if the refused refresh token still belongs to the current login. */
  async revokeCredentialsForOidcLink(userId: string, encryptedRefreshToken: string): Promise<boolean> {
    return withTransaction(this.pool, async (client) => {
      await client.query("SELECT id FROM users WHERE id = $1 FOR UPDATE", [userId]);
      const link = await client.query(
        "SELECT 1 FROM oidc_identities WHERE user_id = $1 AND encrypted_refresh_token = $2 FOR UPDATE",
        [userId, encryptedRefreshToken],
      );
      if (link.rows.length === 0) return false;
      await this.revokeCredentials(client, userId);
      return true;
    });
  }

  /** Deletes a user inside one transaction; refuses to remove the org's
   *  last admin. The org lock serializes all removals and demotions. */
  async deleteUser(orgId: string, userId: string): Promise<void> {
    return withTransaction(this.pool, async (client) => {
      await client.query("SELECT id FROM orgs WHERE id = $1 FOR UPDATE", [orgId]);
      const targetRes = await client.query("SELECT role FROM users WHERE org_id = $1 AND id = $2 FOR UPDATE", [
        orgId,
        userId,
      ]);
      const role = targetRes.rows[0]?.role as string | undefined;
      if (role === undefined) throw ApiError.notFound("no such user");
      const deleted =
        role === "admin"
          ? ((
              await client.query(
                "DELETE FROM users WHERE id = $1 AND (role <> 'admin' OR " +
                  "(SELECT COUNT(*) FROM users WHERE org_id = $2 AND role = 'admin' AND id <> $1) > 0)",
                [userId, orgId],
              )
            ).rowCount ?? 0)
          : ((await client.query("DELETE FROM users WHERE id = $1", [userId])).rowCount ?? 0);
      if (deleted === 0) {
        throw ApiError.conflict("last_admin", "cannot delete the last admin");
      }
    });
  }
}
