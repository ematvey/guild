// OIDC SSO configuration + login flow (spec §4.1): generic OIDC against
// the org's IdP, provisioning
// identity_type='oidc' users on first login.

import { createHash, createHmac, timingSafeEqual } from "node:crypto";
import type { FastifyInstance } from "fastify";
import type { IdentityCtx } from "../route-contexts.js";
import { encryptSecret } from "../crypto.js";
import { oidcProviderKey } from "../../config.js";
import { ApiError } from "../errors.js";
import { queryParam } from "./error.js";
import { isUuid } from "../time.js";
import type { UserRow } from "../store/identity.js";

const STATE_TTL_SECONDS = 600;
const NONCE_COOKIE = "guild_oidc_nonce";

interface OidcStateClaims {
  org: string;
  /** Origin the login was started from; the callback redirects the browser
   *  back here with the session token in the URL fragment. */
  app: string;
  returnTo?: string;
  exp: number;
  nonce: string;
}

function b64url(input: Buffer | string): string {
  return Buffer.from(input).toString("base64url");
}

/** Derive a server-only PKCE verifier from the browser-bound signed state. */
function codeVerifier(ctx: IdentityCtx, state: string): string {
  return createHmac("sha256", ctx.config.jwtSecret).update("oidc-pkce:").update(state).digest("base64url");
}

/** The OIDC state token: an HS256 JWT. */
function signStateJwt(ctx: IdentityCtx, claims: OidcStateClaims): string {
  const header = b64url(JSON.stringify({ alg: "HS256", typ: "JWT" }));
  const payload = b64url(JSON.stringify(claims));
  const signingInput = `${header}.${payload}`;
  const signature = createHmac("sha256", ctx.config.jwtSecret).update(signingInput).digest();
  return `${signingInput}.${b64url(signature)}`;
}

function verifyStateJwt(ctx: IdentityCtx, token: string): OidcStateClaims {
  const parts = token.split(".");
  if (parts.length !== 3) throw ApiError.unauthorized("bad state");
  const [header, payload, signature] = parts as [string, string, string];
  let headerAlg: string;
  try {
    headerAlg = (JSON.parse(Buffer.from(header, "base64url").toString("utf8")) as { alg?: string }).alg ?? "";
  } catch {
    throw ApiError.unauthorized("bad state");
  }
  if (headerAlg !== "HS256") throw ApiError.unauthorized("bad state");
  const expected = createHmac("sha256", ctx.config.jwtSecret).update(`${header}.${payload}`).digest();
  let got: Buffer;
  try {
    got = Buffer.from(signature, "base64url");
  } catch {
    throw ApiError.unauthorized("bad state");
  }
  if (got.length !== expected.length || !timingSafeEqual(got, expected)) {
    throw ApiError.unauthorized("bad state");
  }
  let claims: OidcStateClaims;
  try {
    claims = JSON.parse(Buffer.from(payload, "base64url").toString("utf8")) as OidcStateClaims;
  } catch {
    throw ApiError.unauthorized("bad state");
  }
  // jsonwebtoken Validation::default(): exp is required, 60s leeway.
  if (typeof claims.exp !== "number" || Date.now() / 1000 > claims.exp + 60) {
    throw ApiError.unauthorized("bad state");
  }
  return claims;
}

/** The IdP redirect_uri and the post-login app redirect both come from the
 *  configured API base URL — raw Host/X-Forwarded-Proto headers are
 *  attacker-controlled on the direct-HTTP deployment and must not shape
 *  security-relevant URLs. */
function serverOrigin(ctx: IdentityCtx): string {
  return ctx.config.apiUrl.replace(/\/+$/, "");
}

interface Discovery {
  issuer: string;
  authorization_endpoint: string;
  token_endpoint: string;
  userinfo_endpoint?: string;
}

function identityEndpoint(raw: string): URL {
  const url = new URL(raw);
  const loopback = ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname);
  if ((url.protocol !== "https:" && !(url.protocol === "http:" && loopback)) || url.username || url.password) {
    throw ApiError.internal("oidc endpoint requires HTTPS");
  }
  return url;
}

async function fetchDiscovery(issuer: string): Promise<Discovery> {
  const url = `${issuer.replace(/\/+$/, "")}/.well-known/openid-configuration`;
  let res: Response;
  try {
    res = await fetch(identityEndpoint(url), { redirect: "error" });
  } catch (error) {
    throw ApiError.internal(`oidc discovery failed: ${(error as Error).message}`);
  }
  if (!res.ok) throw ApiError.internal(`oidc discovery failed: ${res.status} ${res.statusText}`);
  try {
    const body = (await res.json()) as Partial<Discovery>;
    if (body.issuer !== issuer) throw new Error("issuer mismatch");
    if (typeof body.authorization_endpoint !== "string" || typeof body.token_endpoint !== "string") {
      throw new Error("missing endpoints");
    }
    return {
      issuer: body.issuer,
      authorization_endpoint: identityEndpoint(body.authorization_endpoint).href,
      token_endpoint: identityEndpoint(body.token_endpoint).href,
      userinfo_endpoint: typeof body.userinfo_endpoint === "string" ? identityEndpoint(body.userinfo_endpoint).href : undefined,
    };
  } catch (error) {
    throw ApiError.internal(`oidc discovery parse failed: ${(error as Error).message}`);
  }
}

function validNonce(nonce: string): boolean {
  return nonce.length === 64 && /^[0-9a-fA-F]+$/.test(nonce);
}

function nonceCookie(ctx: IdentityCtx, nonce: string, maxAge: number): string {
  const secure = ctx.config.apiUrl.startsWith("https://") ? "; Secure" : "";
  return `${NONCE_COOKIE}=${nonce}; Path=/api/v1/auth/oidc; HttpOnly; SameSite=Lax; Max-Age=${maxAge}${secure}`;
}

/** Constant-time, exactly-one-cookie nonce check (every Cookie header
 *  splits on ';'). */
function verifyBrowserNonce(cookieHeaders: string[], expected: string): void {
  const found: string[] = [];
  for (const header of cookieHeaders) {
    for (const cookie of header.split(/[;,]/)) {
      const trimmed = cookie.trim();
      if (trimmed.startsWith(`${NONCE_COOKIE}=`)) {
        found.push(trimmed.slice(NONCE_COOKIE.length + 1));
      }
    }
  }
  const ok =
    validNonce(expected) &&
    found.length === 1 &&
    found[0]!.length === expected.length &&
    timingSafeEqual(Buffer.from(found[0]!), Buffer.from(expected));
  if (!ok) {
    throw ApiError.unauthorized("login did not originate in this browser");
  }
}

/** RFC 3986 unreserved characters stay bare. */
function urlencode(s: string): string {
  let out = "";
  for (const b of Buffer.from(s, "utf8")) {
    if (
      (b >= 0x41 && b <= 0x5a) ||
      (b >= 0x61 && b <= 0x7a) ||
      (b >= 0x30 && b <= 0x39) ||
      b === 0x2d ||
      b === 0x5f ||
      b === 0x2e ||
      b === 0x7e
    ) {
      out += String.fromCharCode(b);
    } else {
      out += `%${b.toString(16).toUpperCase().padStart(2, "0")}`;
    }
  }
  return out;
}

/** Resolves an OIDC login to a local user. The IdP-verified email is the
 *  only match key: unverified email claims are rejected, and a managed
 *  (password) account with the same address is never auto-matched — linking
 *  it to OIDC requires an explicit admin flow, otherwise anyone whose IdP
 *  asserts an arbitrary email could take over that account. */
export async function resolveOidcUser(
  ctx: IdentityCtx, org: string, issuer: string, subject: string, email: string,
  emailVerified: boolean, displayName: string | null, avatarUrl: string | null,
): Promise<UserRow> {
  if (!emailVerified) throw ApiError.unauthorized("idp did not verify the email claim");
  return ctx.identity.resolveOidcUser(org, issuer, subject, email, displayName, avatarUrl);
}

export function registerOidcRoutes(app: FastifyInstance, ctx: IdentityCtx): void {
  // ---------- login flow ----------

  // Public: tells the sign-in page whether SSO is available and where to
  // start it. Guild is effectively single-org, so the org is resolved here.
  app.get("/api/v1/auth/oidc/status", async (_req, reply) => {
    const org = await ctx.oidc.firstOrgId();
    if (org === null) return reply.status(200).send({ configured: false });
    const configured = ctx.config.oidc !== undefined;
    return reply.status(200).send({ configured, org_id: org });
  });

  // Starts the OIDC login: 302 to the IdP's authorization endpoint.
  app.get("/api/v1/auth/oidc/login", async (req, reply) => {
    const nonce = queryParam(req, "nonce");
    if (nonce === undefined || !validNonce(nonce)) {
      throw ApiError.badRequest("missing or invalid login nonce");
    }
    const orgId = queryParam(req, "org_id");
    if (orgId === undefined || !isUuid(orgId)) {
      throw ApiError.badRequest("missing org_id");
    }
    const row = ctx.config.oidc;
    if (!row || await ctx.oidc.firstOrgId() !== orgId) throw ApiError.notFound("no oidc config for org");
    const discovery = await fetchDiscovery(row.issuer);
    const appOrigin = serverOrigin(ctx);
    const redirectUri = `${appOrigin}/api/v1/auth/oidc/callback`;
    const dest = queryParam(req, "return_to");
    const returnTo = typeof dest === "string" && /^\/control(?:[/?]|$)/.test(dest) ? dest : undefined;
    const state = signStateJwt(ctx, {
      org: orgId,
      app: appOrigin,
      returnTo,
      exp: Math.floor(Date.now() / 1000) + STATE_TTL_SECONDS,
      nonce,
    });
    const authUrl = new URL(discovery.authorization_endpoint);
    for (const [k, v] of [
      ["response_type", "code"],
      ["client_id", row.clientId],
      ["redirect_uri", redirectUri],
      ["scope", "openid email profile offline_access"],
      ["state", state],
      ["code_challenge", createHash("sha256").update(codeVerifier(ctx, state)).digest("base64url")],
      ["code_challenge_method", "S256"],
      // Offline access is what makes activity revalidation possible: the
      // refresh token is the only credential Guild holds for the user at the
      // IdP (platform/idp-recheck.ts).
      ["access_type", "offline"],
    ]) {
      authUrl.searchParams.set(k, v);
    }
    return reply
      .status(302)
      .header("location", authUrl.toString())
      .header("set-cookie", nonceCookie(ctx, nonce, STATE_TTL_SECONDS))
      .send();
  });

  app.get("/api/v1/auth/oidc/callback", async (req, reply) => {
    const code = queryParam(req, "code");
    if (code === undefined) throw ApiError.badRequest("missing code");
    const stateParam = queryParam(req, "state");
    if (stateParam === undefined) throw ApiError.badRequest("missing state");
    const oidcState = verifyStateJwt(ctx, stateParam);
    const cookieHeaders = req.headers.cookie ? [req.headers.cookie] : [];
    verifyBrowserNonce(cookieHeaders, oidcState.nonce);
    const org = oidcState.org;

    const row = ctx.config.oidc;
    if (!row || await ctx.oidc.firstOrgId() !== org) throw ApiError.notFound("no oidc config for org");
    const discovery = await fetchDiscovery(row.issuer);
    const redirectUri = `${oidcState.app.replace(/\/+$/, "")}/api/v1/auth/oidc/callback`;

    let tokenResp: { access_token?: string; refresh_token?: string; id_token?: string };
    try {
      const res = await fetch(discovery.token_endpoint, {
        method: "POST",
        redirect: "error",
        headers: { "content-type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({
          grant_type: "authorization_code",
          code,
          code_verifier: codeVerifier(ctx, stateParam),
          redirect_uri: redirectUri,
          client_id: row.clientId,
          client_secret: row.clientSecret,
        }).toString(),
      });
      if (!res.ok) {
        throw ApiError.unauthorized(`oidc token exchange failed: ${res.status} ${res.statusText}`);
      }
      tokenResp = (await res.json()) as { access_token?: string; refresh_token?: string; id_token?: string };
    } catch (error) {
      if (error instanceof ApiError) throw error;
      throw ApiError.internal(`oidc token exchange failed: ${(error as Error).message}`);
    }
    if (typeof tokenResp.access_token !== "string") {
      throw ApiError.internal("oidc token parse failed: missing access_token");
    }

    const userinfoEndpoint = discovery.userinfo_endpoint;
    if (userinfoEndpoint === undefined) {
      throw ApiError.internal("idp has no userinfo endpoint");
    }
    let userinfo: Record<string, unknown>;
    try {
      const res = await fetch(userinfoEndpoint, {
        redirect: "error",
        headers: { authorization: `Bearer ${tokenResp.access_token}` },
      });
      if (!res.ok) {
        throw ApiError.unauthorized(`oidc userinfo failed: ${res.status} ${res.statusText}`);
      }
      userinfo = (await res.json()) as Record<string, unknown>;
    } catch (error) {
      if (error instanceof ApiError) throw error;
      throw ApiError.internal(`oidc userinfo parse failed: ${(error as Error).message}`);
    }

    // The ID token comes directly from the authenticated token endpoint in
    // the authorization-code flow (OIDC Core 3.1.3.7). Never take it from the browser.
    let claims: Record<string, unknown>;
    try {
      const parts = tokenResp.id_token?.split(".");
      if (parts?.length !== 3 || parts.some((part) => !part)) throw new Error("missing ID token");
      claims = JSON.parse(Buffer.from(parts[1]!, "base64url").toString("utf8"));
    } catch {
      throw ApiError.unauthorized("idp did not return a valid ID token");
    }
    const subject = claims?.sub;
    const audience = claims?.aud;
    if (claims?.iss !== discovery.issuer || typeof subject !== "string" || !subject ||
        subject !== userinfo.sub ||
        !(audience === row.clientId || (Array.isArray(audience) && audience.length === 1 && audience[0] === row.clientId)) ||
        (claims.azp !== undefined && claims.azp !== row.clientId) ||
        typeof claims.exp !== "number" || claims.exp <= Date.now() / 1000) {
      throw ApiError.unauthorized("idp returned inconsistent identity claims");
    }

    const email = userinfo["email"];
    if (typeof email !== "string") {
      throw ApiError.unauthorized("idp returned no email claim");
    }
    const emailVerified = userinfo["email_verified"] === true;
    const displayName = typeof userinfo["name"] === "string" ? userinfo["name"] : null;
    const avatarUrl = typeof userinfo["picture"] === "string" ? userinfo["picture"] : null;

    // Provision on first login with the IdP profile, refresh it when the
    // claims change, then hand out a session.
    const user = await resolveOidcUser(ctx, org, discovery.issuer, subject, email, emailVerified, displayName, avatarUrl);
    // The refresh token is the user's IdP link: stored so activity can
    // revalidate the account later. A provider that issues none leaves the
    // user without a link, and the recheck skips them.
    if (typeof tokenResp.refresh_token === "string" && tokenResp.refresh_token !== "") {
      await ctx.oidc.saveIdentity(
        user.id,
        discovery.token_endpoint,
        encryptSecret(ctx.masterKey(), tokenResp.refresh_token),
        oidcProviderKey(row),
        encryptSecret(ctx.masterKey(), tokenResp.id_token!),
        new Date((claims.exp as number) * 1000),
      );
      ctx.onOidcLogin?.(user);
    }
    const [, token] = await ctx.identity.createSession(user.id);

    // Back to the web app; the token rides in the URL fragment so it never
    // reaches the server again, and the app picks it up on load.
    const target = new URL(oidcState.returnTo ?? "/", oidcState.app);
    target.hash = `oidc_token=${urlencode(token)}&email=${urlencode(user.email)}&nonce=${oidcState.nonce}`;
    return reply
      .status(302)
      .header("location", target.toString())
      .header("set-cookie", nonceCookie(ctx, "", 0))
      .send();
  });
}
