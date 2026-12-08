import { oidcProviderKey } from "../config.js";
// Activity-driven IdP revalidation and signed ID token acquisition for shared
// Gateway admission. A login proves the account exists at the IdP; nothing
// after it does. So an OIDC user's stored refresh token is replayed against
// the org's token endpoint — on activity intervals and whenever a fresh signed
// ID token is needed for Gateway admission. A refused replay (invalid_grant)
// revokes every credential of that user so they must sign in again.

import { decryptSecret, encryptSecret } from "./crypto.js";
import { ApiError } from "./errors.js";
import type { Config, OidcProviderConfig } from "../config.js";
import type { IdentityStore, UserRow } from "./store/identity.js";
import type { OidcStore } from "./store/oidc.js";

/** A refresh call that hangs must not hold a worker; the interval retries. */
const RECHECK_TIMEOUT_MS = 10_000;
/** Refresh cached ID tokens before they expire so Gateway admission sees a live token. */
const ID_TOKEN_SKEW_MS = 60_000;

export interface AdmissionIdentity {
  readonly token: string;
  readonly principal: string;
}

export interface IdpRecheckDeps {
  readonly oidc: OidcStore;
  readonly identity: IdentityStore;
  readonly config: Pick<Config, "idpRecheckSeconds" | "oidc">;
  masterKey(): Buffer;
  log?(message: string): void;
}

/** True when the token endpoint refused the grant itself (as opposed to a
 *  transport or server failure): the IdP is saying the account is gone. */
function grantRefused(body: string): boolean {
  try {
    const parsed = JSON.parse(body) as { error?: unknown };
    if (typeof parsed.error === "string") return parsed.error === "invalid_grant";
  } catch {
    // Not JSON — some IdPs answer form-encoded. Fall through.
  }
  return body.includes("invalid_grant");
}

function parseIdTokenClaims(
  provider: OidcProviderConfig,
  token: string,
  minExpSeconds: number,
): { sub: string; expiresAt: Date } | null {
  if (token.length > 8192) return null;
  try {
    const parts = token.split(".");
    if (parts.length !== 3 || parts.some((part) => !part)) return null;
    const claims = JSON.parse(Buffer.from(parts[1]!, "base64url").toString("utf8")) as Record<string, unknown>;
    const subject = claims.sub;
    const audience = claims.aud;
    const azp = claims.azp;
    const exp = claims.exp;
    if (
      claims.iss !== provider.issuer ||
      typeof subject !== "string" || !subject ||
      !(audience === provider.clientId || (Array.isArray(audience) && audience.length === 1 && audience[0] === provider.clientId)) ||
      (azp !== undefined && azp !== provider.clientId) ||
      typeof exp !== "number" || exp <= minExpSeconds
    ) {
      return null;
    }
    return { sub: subject, expiresAt: new Date(exp * 1000) };
  } catch {
    return null;
  }
}

export class IdpRecheck {
  /** Per-user next-attempt time, so a request burst costs one memory read
   *  and the store's claim is touched at most once per interval. */
  private readonly nextAttempt = new Map<string, number>();

  constructor(private readonly deps: IdpRecheckDeps) {}

  /** Notes that the user is active. Cheap and non-blocking: it only
   *  schedules a recheck when the interval has passed. */
  noteActivity(user: UserRow): void {
    const interval = this.deps.config.idpRecheckSeconds;
    if (interval <= 0 || user.identity_type !== "oidc") return;
    const now = Date.now();
    const due = this.nextAttempt.get(user.id);
    if (due !== undefined && due > now) return;
    this.nextAttempt.set(user.id, now + interval * 1000);
    void this.check(user).catch((error: unknown) => {
      this.deps.log?.(`idp recheck failed: ${error instanceof Error ? error.message : String(error)}`);
    });
  }

  /** Activity revalidation and token exchange redeem the same login credential. */
  async check(user: UserRow): Promise<void> {
    const interval = this.deps.config.idpRecheckSeconds;
    if (interval > 0) await this.refresh(user, interval);
  }

  /** Returns a fresh signed OIDC ID token and canonical human principal for
   *  shared Gateway admission. Never falls back to an unverified header. */
  async admissionIdToken(user: UserRow): Promise<AdmissionIdentity> {
    const provider = this.deps.config.oidc;
    if (!provider || user.identity_type !== "oidc") {
      throw ApiError.unauthorized("OIDC authentication is required for hosted agent admission");
    }
    const minExpSeconds = (Date.now() + ID_TOKEN_SKEW_MS) / 1000;
    const outcome = await this.deps.oidc.withRefreshLock(user.id, async (client) => {
      const link = await this.deps.oidc.identity(user.id, client);
      if (!link || link.provider_key !== oidcProviderKey(provider)) {
        return { kind: "reauth" as const };
      }
      const key = this.deps.masterKey();
      if (link.encrypted_id_token && link.id_token_expires_at && link.id_token_expires_at.getTime() > Date.now() + ID_TOKEN_SKEW_MS) {
        try {
          const cached = decryptSecret(key, link.encrypted_id_token);
          const verified = await this.verifyBoundIdToken(provider, user, cached, minExpSeconds);
          if (verified) return { kind: "ok" as const, identity: verified };
        } catch {
          // Fall through to refresh if the cached ciphertext cannot be read.
        }
      }
      const response = await this.requestToken(provider, link.token_endpoint, {
        grant_type: "refresh_token",
        refresh_token: decryptSecret(key, link.encrypted_refresh_token),
      });
      if (!response) return { kind: "unavailable" as const };
      if (!response.ok) {
        if (grantRefused(await response.text().catch(() => ""))) {
          return { kind: "refused" as const, refused: link };
        }
        this.deps.log?.(`OIDC refresh failed: ${response.status}`);
        return { kind: "unavailable" as const };
      }
      const payload = await response.json().catch(() => null) as {
        refresh_token?: unknown;
        id_token?: unknown;
      } | null;
      if (typeof payload?.refresh_token === "string" && payload.refresh_token.length > 0) {
        await this.deps.oidc.rotateRefreshToken(client, link, encryptSecret(key, payload.refresh_token));
      }
      if (typeof payload?.id_token !== "string" || payload.id_token.length === 0) {
        return { kind: "reauth" as const };
      }
      const verified = await this.verifyBoundIdToken(provider, user, payload.id_token, Date.now() / 1000);
      if (!verified) return { kind: "reauth" as const };
      await this.deps.oidc.saveIdToken(client, user.id, encryptSecret(key, payload.id_token), verified.expiresAt);
      return { kind: "ok" as const, identity: verified };
    }, true);

    if (outcome?.kind === "ok") {
      return { token: outcome.identity.token, principal: outcome.identity.principal };
    }
    if (outcome?.kind === "refused") {
      if (await this.deps.identity.revokeCredentialsForOidcLink(user.id, outcome.refused.encrypted_refresh_token)) {
        this.nextAttempt.delete(user.id);
        this.deps.log?.(`idp admission: the identity provider no longer accepts ${user.email}; credentials revoked`);
      }
      throw ApiError.unauthorized("Session authentication expired; please sign in again");
    }
    if (outcome?.kind === "unavailable") {
      throw new ApiError(503, "idp_unavailable", "Identity provider unavailable");
    }
    throw ApiError.unauthorized("Session authentication expired; please sign in again");
  }

  async exchangeMcpToken(user: UserRow): Promise<string | undefined> {
    const provider = this.deps.config.oidc;
    const exchange = provider?.mcpExchange;
    if (!provider || !exchange) return;
    const source = await this.refresh(user);
    if (!source) return;
    const response = await this.requestToken(provider, source.endpoint, {
      grant_type: "urn:ietf:params:oauth:grant-type:token-exchange",
      subject_token: source.accessToken,
      subject_token_type: "urn:ietf:params:oauth:token-type:access_token",
      audience: exchange.audience,
      ...(exchange.scope ? { scope: exchange.scope } : {}),
    });
    if (!response?.ok) return;
    const result = await response.json().catch(() => null) as { access_token?: unknown; token_type?: unknown } | null;
    const token = result?.access_token;
    if (typeof token !== "string" || token.length > 8192 ||
        typeof result?.token_type !== "string" || result.token_type.toLowerCase() !== "bearer") return;
    // This token arrived directly from the configured issuer's TLS endpoint.
    // Agent Gateway independently verifies its signature before using it.
    try {
      const parts = token.split(".");
      if (parts.length !== 3 || parts.some((part) => !part)) return;
      const claims = JSON.parse(Buffer.from(parts[1]!, "base64url").toString("utf8"));
      const now = Date.now() / 1000;
      const audience = Array.isArray(claims?.aud) ? claims.aud : [claims?.aud];
      if (claims?.iss !== provider.issuer || typeof claims.sub !== "string" || !claims.sub ||
          audience.length !== 1 || audience[0] !== exchange.audience ||
          typeof claims.exp !== "number" || claims.exp <= now || claims.exp > now + 300) return;
      const bound = await this.deps.identity.findByOidcSubject(user.org_id, provider.issuer, claims.sub);
      if (bound?.id === user.id) return token;
    } catch {
      return;
    }
  }

  private async verifyBoundIdToken(
    provider: OidcProviderConfig,
    user: UserRow,
    token: string,
    minExpSeconds: number,
  ): Promise<(AdmissionIdentity & { expiresAt: Date }) | null> {
    const parsed = parseIdTokenClaims(provider, token, minExpSeconds);
    if (!parsed) return null;
    const bound = await this.deps.identity.findByOidcSubject(user.org_id, provider.issuer, parsed.sub);
    if (bound?.id !== user.id) return null;
    return {
      token,
      principal: `human|${provider.issuer}|${parsed.sub}`,
      expiresAt: parsed.expiresAt,
    };
  }

  private async requestToken(provider: OidcProviderConfig, endpoint: string, form: Record<string, string>) {
    try {
      return await fetch(endpoint, {
        method: "POST",
        redirect: "error",
        headers: { "content-type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({ ...form, client_id: provider.clientId, client_secret: provider.clientSecret }),
        signal: AbortSignal.timeout(RECHECK_TIMEOUT_MS),
      });
    } catch {
      this.deps.log?.("OIDC token endpoint unreachable");
    }
  }

  private async refresh(user: UserRow, interval?: number) {
    const provider = this.deps.config.oidc;
    if (!provider || user.identity_type !== "oidc") return;
    const result = await this.deps.oidc.withRefreshLock(user.id, async (client) => {
      const link = await this.deps.oidc.identity(user.id, client);
      if (!link || link.provider_key !== oidcProviderKey(provider)) return;
      if (interval !== undefined && !await this.deps.oidc.claimRecheck(client, link, interval)) return;
      const key = this.deps.masterKey();
      const response = await this.requestToken(provider, link.token_endpoint, {
        grant_type: "refresh_token",
        refresh_token: decryptSecret(key, link.encrypted_refresh_token),
      });
      if (!response) return;
      if (!response.ok) {
        if (grantRefused(await response.text().catch(() => ""))) return { refused: link };
        this.deps.log?.(`OIDC refresh failed: ${response.status}`);
        return;
      }
      const payload = await response.json().catch(() => null) as {
        refresh_token?: unknown;
        access_token?: unknown;
        id_token?: unknown;
      } | null;
      if (typeof payload?.refresh_token === "string" && payload.refresh_token.length > 0) {
        await this.deps.oidc.rotateRefreshToken(client, link, encryptSecret(key, payload.refresh_token));
      }
      if (typeof payload?.id_token === "string" && payload.id_token.length > 0) {
        const verified = await this.verifyBoundIdToken(provider, user, payload.id_token, Date.now() / 1000);
        if (verified) {
          await this.deps.oidc.saveIdToken(client, user.id, encryptSecret(key, payload.id_token), verified.expiresAt);
        }
      }
      if (typeof payload?.access_token === "string" && payload.access_token.length > 0) {
        return { endpoint: link.token_endpoint, accessToken: payload.access_token };
      }
    });
    if (result?.accessToken) return result;
    if (result?.refused &&
        await this.deps.identity.revokeCredentialsForOidcLink(user.id, result.refused.encrypted_refresh_token)) {
      this.nextAttempt.delete(user.id);
      this.deps.log?.(`idp recheck: the identity provider no longer accepts ${user.email}; credentials revoked`);
    }
  }
}
