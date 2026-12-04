// User-owned MCP servers: CRUD rows per (org, user) and the AES-256-GCM
// encrypted header object. Header values never leave the store in
// plaintext except through resolveHeaders; listings carry masked previews
// (e.g. "Bearer ••••") and header names only — the same discipline the
// integration secret store applies.

import { createHash, randomUUID } from "node:crypto";
import { decryptSecret, encryptSecret, maskSecretLen } from "../crypto.js";
import { pgTimestampToRfc3339, utcText } from "../time.js";
import { mcpConnect, type McpPeer } from "../../integrations/mcp.js";
import { validateUrl } from "../../integrations/mcp-url.js";
import { oauthPost } from "../../integrations/mcp-oauth.js";
import { ApiError } from "../errors.js";
import { withTransaction, type PlatformPool, type PoolClient } from "../db.js";

export interface UserMcpRow {
  id: string;
  org_id: string;
  user_id: string;
  name: string;
  url: string;
  headers_enc: Buffer | null;
  oauth_enc: Buffer | null;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

/** The listing/detail shape the API returns: header names with masked
 *  previews, never values. */
export interface UserMcpHeaderPreview {
  name: string;
  masked: string;
}

/** Masked preview of one header value: a scheme-like first word stays
 *  visible ("Bearer ••••"), everything else is bullets only. */
export function maskHeaderValue(value: string): string {
  const space = value.indexOf(" ");
  if (space > 0 && space <= 16) {
    return `${value.slice(0, space)} ${maskSecretLen([...value].length - space - 1)}`;
  }
  return maskSecretLen([...value].length);
}

export class UserMcpStore {
  constructor(readonly pool: PlatformPool) {}

  async list(orgId: string, userId: string): Promise<UserMcpRow[]> {
    const res = await this.pool.query(
      "SELECT id, org_id, user_id, name, url, headers_enc, oauth_enc, enabled, " +
        utcText("created_at") +
        " AS created_at, " +
        utcText("updated_at") +
        " AS updated_at " +
        "FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 ORDER BY created_at",
      [orgId, userId],
    );
    return res.rows.map((r: Record<string, unknown>) => rowOf(r));
  }

  /** Enabled rows only, in name order — the runtime's per-turn input. */
  async listEnabled(orgId: string, userId: string): Promise<UserMcpRow[]> {
    const res = await this.pool.query(
      "SELECT id, org_id, user_id, name, url, headers_enc, oauth_enc, enabled, " +
        utcText("created_at") +
        " AS created_at, " +
        utcText("updated_at") +
        " AS updated_at " +
        "FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 AND enabled ORDER BY name",
      [orgId, userId],
    );
    return res.rows.map((r: Record<string, unknown>) => rowOf(r));
  }

  async get(orgId: string, userId: string, id: string): Promise<UserMcpRow | null> {
    const res = await this.pool.query(
      "SELECT id, org_id, user_id, name, url, headers_enc, oauth_enc, enabled, " +
        utcText("created_at") +
        " AS created_at, " +
        utcText("updated_at") +
        " AS updated_at " +
        "FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 AND id = $3",
      [orgId, userId, id],
    );
    return res.rows[0] === undefined ? null : rowOf(res.rows[0]);
  }

  async create(
    orgId: string,
    userId: string,
    name: string,
    url: string,
    headers: Record<string, string> | undefined,
    enabled: boolean,
    masterKey: Buffer,
    oauth?: UserMcpOAuth,
    db: PlatformPool | PoolClient = this.pool,
  ): Promise<UserMcpRow> {
    const res = await db.query(
      "INSERT INTO user_mcp_servers (id, org_id, user_id, name, url, headers_enc, enabled, oauth_enc) " +
        "VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id, org_id, user_id, name, url, headers_enc, oauth_enc, enabled, " +
        utcText("created_at") +
        " AS created_at, " +
        utcText("updated_at") +
        " AS updated_at",
      [
        randomUUID(),
        orgId,
        userId,
        name,
        url,
        encodeHeaders(headers, masterKey),
        enabled,
        oauth ? seal(oauth, masterKey) : null,
      ],
    );
    return rowOf(res.rows[0]!);
  }

  /** Updates any subset of name/url/headers/enabled; absent fields stay. */
  async update(
    orgId: string,
    userId: string,
    id: string,
    patch: {
      name?: string;
      url?: string;
      headers?: Record<string, string>;
      enabled?: boolean;
    },
    masterKey: Buffer,
  ): Promise<UserMcpRow | null> {
    const existing = await this.get(orgId, userId, id);
    if (existing === null) return null;
    if (
      existing.oauth_enc !== null &&
      ((patch.url !== undefined && patch.url !== existing.url) || patch.headers !== undefined)
    ) {
      throw ApiError.badRequest("Remove the OAuth connection before changing its URL or headers");
    }
    const name = patch.name ?? existing.name;
    const url = patch.url ?? existing.url;
    const headersEnc = patch.headers !== undefined ? encodeHeaders(patch.headers, masterKey) : existing.headers_enc;
    const enabled = patch.enabled ?? existing.enabled;
    await this.pool.query(
      "UPDATE user_mcp_servers SET name = $4, url = $5, headers_enc = $6, enabled = $7, updated_at = now() " +
        "WHERE org_id = $1 AND user_id = $2 AND id = $3",
      [orgId, userId, id, name, url, headersEnc, enabled],
    );
    return this.get(orgId, userId, id);
  }

  async delete(orgId: string, userId: string, id: string): Promise<boolean> {
    const res = await this.pool.query("DELETE FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 AND id = $3", [
      orgId,
      userId,
      id,
    ]);
    return (res.rowCount ?? 0) > 0;
  }

  async beginOAuth(orgId: string, userId: string, state: string, draft: UserMcpOAuthDraft, key: Buffer) {
    await this.pool.query("DELETE FROM user_mcp_oauth_attempts WHERE expires_at <= now()");
    await this.pool.query(
      "INSERT INTO user_mcp_oauth_attempts (state_hash, org_id, user_id, draft_enc, expires_at) " +
        "VALUES ($1, $2, $3, $4, now() + interval '10 minutes')",
      [hashState(state), orgId, userId, seal(draft, key)],
    );
  }

  async consumeOAuth(state: string, key: Buffer) {
    const result = await this.pool.query(
      "DELETE FROM user_mcp_oauth_attempts WHERE state_hash = $1 AND expires_at > now() RETURNING org_id, user_id, draft_enc",
      [hashState(state)],
    );
    const row = result.rows[0];
    if (!row) return null;
    return {
      orgId: row.org_id as string,
      userId: row.user_id as string,
      draft: unseal<UserMcpOAuthDraft>(row.draft_enc, key),
    };
  }

  async exchangeOAuthCompletion(completion: string, orgId: string, userId: string, key: Buffer) {
    return withTransaction(this.pool, async (db) => {
      await db.query("SET LOCAL lock_timeout = '12s'");
      const hash = hashState(completion);
      const result = await db.query(
        "SELECT draft_enc FROM user_mcp_oauth_attempts WHERE state_hash = $1 AND org_id = $2 AND user_id = $3 " +
          "AND expires_at > now() FOR UPDATE",
        [hash, orgId, userId],
      );
      const encrypted = result.rows[0]?.draft_enc;
      if (!encrypted) return null;
      const draft = unseal<UserMcpOAuthDraft>(encrypted, key);
      if (draft.client.accessToken) return draft;
      if (!draft.code) return null;
      const tokens = await oauthPost(
        draft.client.tokenEndpoint,
        new URLSearchParams({
          grant_type: "authorization_code",
          code: draft.code,
          client_id: draft.client.clientId,
          redirect_uri: draft.redirectUri,
          code_verifier: draft.verifier,
          resource: draft.client.resource,
        }),
        AbortSignal.timeout(10_000),
      );
      const exchanged = { ...draft, code: undefined, client: applyMcpTokens(draft.client, tokens) };
      await db.query("UPDATE user_mcp_oauth_attempts SET draft_enc = $2 WHERE state_hash = $1", [
        hash,
        seal(exchanged, key),
      ]);
      return exchanged;
    });
  }

  async saveOAuthCompletion(completion: string, orgId: string, userId: string, name: string, key: Buffer) {
    return withTransaction(this.pool, async (db) => {
      const result = await db.query(
        "DELETE FROM user_mcp_oauth_attempts WHERE state_hash = $1 AND org_id = $2 AND user_id = $3 " +
          "AND expires_at > now() RETURNING draft_enc",
        [hashState(completion), orgId, userId],
      );
      const encrypted = result.rows[0]?.draft_enc;
      if (!encrypted) return null;
      const draft = unseal<UserMcpOAuthDraft>(encrypted, key);
      if (!draft.client.accessToken) throw new Error("MCP authorization has not been exchanged");
      return this.create(orgId, userId, name, draft.url, undefined, true, key, draft.client, db);
    });
  }

  async connect(row: UserMcpRow, masterKey: Buffer, signal?: AbortSignal) {
    await validateUrl(row.url);
    if (row.oauth_enc === null) return mcpConnect(row.url, this.resolveHeaders(row.headers_enc, masterKey), signal);
    const initialHeaders = await this.connectionHeaders(row, masterKey, signal);
    const connectWith = async (headers: Record<string, string>) => ({
      headers,
      peer: await mcpConnect(row.url, headers, signal, "error"),
    });
    const reconnect = async (rejected: Record<string, string>) =>
      connectWith(await this.connectionHeaders(row, masterKey, signal, rejected["Authorization"]));
    const retryUnauthorized = async <T>(run: () => Promise<T>, retry: () => Promise<T>) => {
      try {
        return await run();
      } catch (error) {
        if (!(error instanceof Error) || error.cause !== 401) throw error;
        return retry();
      }
    };
    let connection = await retryUnauthorized(
      () => connectWith(initialHeaders),
      () => reconnect(initialHeaders),
    );
    const call = <T>(run: (target: McpPeer) => Promise<T>) => {
      const attempted = connection;
      return retryUnauthorized(
        () => run(attempted.peer),
        async () => {
          if (connection === attempted) connection = await reconnect(attempted.headers);
          return run(connection.peer);
        },
      );
    };
    // Read from the live peer: a 401 retry replaces it.
    return {
      get serverName() {
        return connection.peer.serverName;
      },
      get description() {
        return connection.peer.description;
      },
      get instructions() {
        return connection.peer.instructions;
      },
      listTools: () => call((target) => target.listTools()),
      callTool: (...args: Parameters<McpPeer["callTool"]>) => call((target) => target.callTool(...args)),
    };
  }

  async connectionHeaders(
    row: UserMcpRow,
    masterKey: Buffer,
    signal?: AbortSignal,
    rejected?: string,
  ): Promise<Record<string, string>> {
    signal?.throwIfAborted();
    if (row.oauth_enc === null) return this.resolveHeaders(row.headers_enc, masterKey);
    const cached = unseal<UserMcpOAuth>(row.oauth_enc, masterKey);
    if (rejected === undefined && !shouldRefresh(cached)) return { Authorization: `Bearer ${cached.accessToken}` };
    return withTransaction(this.pool, async (client) => {
      await client.query("SET LOCAL lock_timeout = '12s'");
      const result = await client.query(
        "SELECT oauth_enc FROM user_mcp_servers WHERE id = $1 AND org_id = $2 AND user_id = $3 FOR UPDATE",
        [row.id, row.org_id, row.user_id],
      );
      signal?.throwIfAborted();
      const encrypted = result.rows[0]?.oauth_enc;
      if (!encrypted) throw new Error("MCP OAuth connection was removed");
      let oauth = unseal<UserMcpOAuth>(encrypted, masterKey);
      if (shouldRefresh(oauth) || rejected === `Bearer ${oauth.accessToken}`) {
        if (!oauth.refreshToken) throw new Error("MCP authorization expired. Reconnect the server.");
        const params = new URLSearchParams({
          grant_type: "refresh_token",
          refresh_token: oauth.refreshToken,
          client_id: oauth.clientId,
          resource: oauth.resource,
        });
        const timeout = AbortSignal.timeout(10_000);
        const tokens = await oauthPost(
          oauth.tokenEndpoint,
          params,
          signal ? AbortSignal.any([signal, timeout]) : timeout,
        );
        oauth = applyMcpTokens(oauth, tokens);
        await client.query("UPDATE user_mcp_servers SET oauth_enc = $2 WHERE id = $1", [
          row.id,
          seal(oauth, masterKey),
        ]);
      }
      return { Authorization: `Bearer ${oauth.accessToken}` };
    });
  }

  /** Decrypts the stored header object (the probe path and the runtime's
   *  call-time re-resolution are the only readers). */
  resolveHeaders(enc: Buffer | null, masterKey: Buffer): Record<string, string> {
    if (enc === null) return {};
    let parsed: unknown;
    try {
      parsed = JSON.parse(decryptSecret(masterKey, enc.toString("utf8")));
    } catch {
      return {};
    }
    if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) return {};
    const out: Record<string, string> = {};
    for (const [name, value] of Object.entries(parsed as Record<string, unknown>)) {
      if (typeof value === "string") out[name] = value;
    }
    return out;
  }

  /** Masked previews of the stored headers (listings; values never leave). */
  previews(enc: Buffer | null, masterKey: Buffer): UserMcpHeaderPreview[] {
    if (enc === null) return [];
    return Object.entries(this.resolveHeaders(enc, masterKey)).map(([name, value]) => ({
      name,
      masked: maskHeaderValue(value),
    }));
  }
}

function encodeHeaders(headers: Record<string, string> | undefined, masterKey: Buffer): Buffer | null {
  if (headers === undefined || Object.keys(headers).length === 0) return null;
  return Buffer.from(encryptSecret(masterKey, JSON.stringify(headers)), "utf8");
}

function rowOf(r: Record<string, unknown>): UserMcpRow {
  return {
    id: r.id as string,
    org_id: r.org_id as string,
    user_id: r.user_id as string,
    name: r.name as string,
    url: r.url as string,
    headers_enc: r.headers_enc === null || r.headers_enc === undefined ? null : (r.headers_enc as Buffer),
    oauth_enc: (r.oauth_enc as Buffer | undefined) ?? null,
    enabled: r.enabled === true,
    created_at: pgTimestampToRfc3339(r.created_at as string),
    updated_at: pgTimestampToRfc3339(r.updated_at as string),
  };
}

export interface UserMcpOAuth {
  clientId: string;
  tokenEndpoint: string;
  resource: string;
  accessToken: string;
  refreshToken?: string;
  expiresAt: number | null;
}

export interface UserMcpOAuthDraft {
  name?: string;
  url: string;
  redirectUri: string;
  verifier: string;
  issuer: string;
  code?: string;
  client: UserMcpOAuth;
}

export function applyMcpTokens(oauth: UserMcpOAuth, tokens: Record<string, unknown>): UserMcpOAuth {
  const accessToken = tokens["access_token"];
  const tokenType = tokens["token_type"];
  const expires = tokens["expires_in"];
  if (
    typeof accessToken !== "string" ||
    !accessToken ||
    typeof tokenType !== "string" ||
    tokenType.toLowerCase() !== "bearer"
  )
    throw new Error("MCP OAuth server did not return a bearer token");
  return {
    ...oauth,
    accessToken,
    refreshToken: typeof tokens["refresh_token"] === "string" ? tokens["refresh_token"] : oauth.refreshToken,
    expiresAt: typeof expires === "number" && Number.isFinite(expires) ? Date.now() + expires * 1000 : null,
  };
}

function seal(value: unknown, key: Buffer): Buffer {
  return Buffer.from(encryptSecret(key, JSON.stringify(value)), "utf8");
}

function unseal<T>(encrypted: Buffer, key: Buffer): T {
  return JSON.parse(decryptSecret(key, encrypted.toString("utf8"))) as T;
}

function hashState(state: string): string {
  return createHash("sha256").update(state).digest("hex");
}

function shouldRefresh(oauth: UserMcpOAuth): boolean {
  return oauth.expiresAt !== null && oauth.expiresAt <= Date.now() + 30_000;
}
