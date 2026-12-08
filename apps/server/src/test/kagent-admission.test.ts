import { randomBytes } from "node:crypto";
import { createServer, type IncomingMessage } from "node:http";
import type { AddressInfo } from "node:net";
import { afterAll, describe, expect, it, vi } from "vitest";
import { oidcProviderKey } from "../config.js";
import { Kagent } from "../harness/kagent.js";
import { encryptSecret } from "../platform/crypto.js";
import { IdpRecheck } from "../platform/idp-recheck.js";
import type { UserRow } from "../platform/store/identity.js";
import type { OidcIdentityRow } from "../platform/store/oidc.js";

function makeJwt(claims: Record<string, unknown>): string {
  const header = Buffer.from(JSON.stringify({ alg: "RS256", typ: "JWT" })).toString("base64url");
  const body = Buffer.from(JSON.stringify(claims)).toString("base64url");
  return `${header}.${body}.sig`;
}

describe("Gateway admission identity", () => {
  const masterKey = randomBytes(32);
  const provider = {
    issuer: "https://idp.example.test/realms/main",
    clientId: "guild-client",
    clientSecret: "secret",
  };
  const user: UserRow = {
    id: "00000000-0000-4000-8000-000000000010",
    org_id: "00000000-0000-4000-8000-000000000001",
    email: "alice@example.test",
    role: "member",
    identity_type: "oidc",
    display_name: "Alice",
    avatar_url: null,
    onboarded_at: null,
  };

  let fetchSpy: ReturnType<typeof vi.spyOn> | undefined;

  afterAll(() => {
    fetchSpy?.mockRestore();
  });

  it("caches valid ID tokens, refreshes expiring ones, and revokes on invalid_grant", async () => {
    const now = Math.floor(Date.now() / 1000);
    const cachedToken = makeJwt({ iss: provider.issuer, sub: "alice-sub", aud: provider.clientId, exp: now + 600 });
    const refreshedToken = makeJwt({ iss: provider.issuer, sub: "alice-sub", aud: provider.clientId, exp: now + 900 });
    let stored: OidcIdentityRow = {
      user_id: user.id,
      token_endpoint: "https://idp.example.test/token",
      encrypted_refresh_token: encryptSecret(masterKey, "refresh-1"),
      provider_key: oidcProviderKey(provider),
      encrypted_id_token: encryptSecret(masterKey, cachedToken),
      id_token_expires_at: new Date((now + 600) * 1000),
    };
    const revoke = vi.fn(async () => true);
    const saveIdToken = vi.fn(async (_c: unknown, _u: string, enc: string, exp: Date) => {
      stored = { ...stored, encrypted_id_token: enc, id_token_expires_at: exp };
    });
    const rotateRefreshToken = vi.fn(async (_c: unknown, _l: OidcIdentityRow, enc: string) => {
      stored = { ...stored, encrypted_refresh_token: enc };
    });
    const recheck = new IdpRecheck({
      config: { idpRecheckSeconds: 60, oidc: provider },
      masterKey: () => masterKey,
      identity: {
        findByOidcSubject: async (_org: string, iss: string, sub: string) =>
          iss === provider.issuer && sub === "alice-sub" ? user : null,
        revokeCredentialsForOidcLink: revoke,
      } as never,
      oidc: {
        withRefreshLock: async <T,>(_u: string, fn: (client: unknown) => Promise<T>) => fn({}),
        identity: async () => stored,
        saveIdToken,
        rotateRefreshToken,
      } as never,
    });

    fetchSpy = vi.spyOn(globalThis, "fetch");
    const first = await recheck.admissionIdToken(user);
    expect(first).toEqual({ token: cachedToken, principal: `human|${provider.issuer}|alice-sub` });
    expect(fetchSpy).not.toHaveBeenCalled();

    // Expire cached token -> triggers refresh_token grant and persists new ID token.
    stored = { ...stored, id_token_expires_at: new Date(Date.now() + 5_000) };
    fetchSpy.mockResolvedValueOnce(Response.json({
      access_token: "access-2",
      refresh_token: "refresh-2",
      id_token: refreshedToken,
    }));
    const second = await recheck.admissionIdToken(user);
    expect(second).toEqual({ token: refreshedToken, principal: `human|${provider.issuer}|alice-sub` });
    expect(rotateRefreshToken).toHaveBeenCalledTimes(1);
    expect(saveIdToken).toHaveBeenCalledTimes(1);

    // Refused refresh grant -> revokes credentials and throws 401.
    stored = { ...stored, id_token_expires_at: new Date(Date.now() - 1_000) };
    fetchSpy.mockResolvedValueOnce(new Response(JSON.stringify({ error: "invalid_grant" }), { status: 400 }));
    await expect(recheck.admissionIdToken(user)).rejects.toMatchObject({ status: 401 });
    expect(revoke).toHaveBeenCalledTimes(1);

    // Non-OIDC users are rejected.
    await expect(recheck.admissionIdToken({ ...user, identity_type: "managed" })).rejects.toMatchObject({ status: 401 });
    fetchSpy.mockRestore();
  });

  it("sends Bearer admission credentials without X-User-Id", async () => {
    let seenHeaders: IncomingMessage["headers"] = {};
    const server = createServer((req, res) => {
      seenHeaders = req.headers;
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({
        jsonrpc: "2.0",
        id: "1",
        result: { id: "task-1", contextId: "sess-1", status: { state: "TASK_STATE_COMPLETED" } },
      }));
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    const { port } = server.address() as AddressInfo;
    try {
      const client = new Kagent(`http://127.0.0.1:${port}`, "kagent", "shared-assistant", async () => "signed-id-token");
      const task = await client.task("task-1", AbortSignal.timeout(5_000));
      expect(task.id).toBe("task-1");
      expect(seenHeaders["authorization"]).toBe("Bearer signed-id-token");
      expect(seenHeaders["x-user-id"]).toBeUndefined();
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });
});
