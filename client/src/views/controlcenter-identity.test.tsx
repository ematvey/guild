// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { AdminAuthProviderRow, AdminSCIMTokenRow } from "@guild/wire/rest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import IdentitySection from "../../../controlcenter/src/settings/IdentitySection";
import { applyAdminIdentity, resetAdminIdentity } from "../../../controlcenter/src/settings/identity-store";
import TeamsSection from "../../../controlcenter/src/settings/TeamsSection";
import UsersSection from "../../../controlcenter/src/settings/UsersSection";
import type { AuthProvider, SCIMToken } from "../../../controlcenter/src/settings/identity-api";
import { routeMessage } from "../lib/socket-client";
import { clearSettingsCaches } from "./settings/use-cached-api";

const envOidcProvider: AuthProvider = {
  id: "env-default",
  org_id: "org-1",
  slug: "default",
  name: "OIDC SSO",
  protocol: "oidc",
  enabled: true,
  is_default: false,
  source: "env",
  has_secret: true,
  config: {
    issuer: "https://env-idp.example.com/realms/guild",
    client_id: "guild-env",
    scopes: "openid email profile offline_access",
  },
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
};

const dbOidcProvider: AuthProvider = {
  id: "01900000-0000-7000-8000-000000000001",
  org_id: "org-1",
  slug: "okta",
  name: "Okta",
  protocol: "oidc",
  enabled: true,
  is_default: true,
  source: "db",
  has_secret: true,
  config: {
    issuer: "https://acme.okta.com/oauth2/default",
    client_id: "okta-client-1",
    scopes: "openid email profile offline_access groups",
    groups_claim: "groups",
    roles_claim: "groups",
    admin_role: "guild-admin",
  },
  created_at: "2026-02-01T00:00:00Z",
  updated_at: "2026-02-01T00:00:00Z",
};

const dbSamlProvider: AuthProvider = {
  id: "01900000-0000-7000-8000-000000000002",
  org_id: "org-1",
  slug: "entra-saml",
  name: "Microsoft Entra ID",
  protocol: "saml",
  enabled: false,
  is_default: false,
  source: "db",
  has_secret: false,
  config: {
    idp_entity_id: "https://sts.windows.net/tenant-123/",
    idp_sso_url: "https://login.microsoftonline.com/tenant-123/saml2",
    idp_certificate_pem: "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----",
  },
  created_at: "2026-02-02T00:00:00Z",
  updated_at: "2026-02-02T00:00:00Z",
};

const activeToken: SCIMToken = {
  id: "01900000-0000-7000-8000-000000000101",
  org_id: "org-1",
  name: "Okta Prod SCIM",
  token_prefix: "gscim_abcd1234…",
  last_used_at: null,
  expires_at: null,
  revoked_at: null,
  created_at: "2026-03-01T00:00:00Z",
};

const revokedToken: SCIMToken = {
  id: "01900000-0000-7000-8000-000000000102",
  org_id: "org-1",
  name: "Old Entra SCIM",
  token_prefix: "gscim_old99999…",
  last_used_at: "2026-02-15T12:00:00Z",
  expires_at: null,
  revoked_at: "2026-02-20T00:00:00Z",
  created_at: "2026-01-15T00:00:00Z",
};

const expiredToken: SCIMToken = {
  id: "01900000-0000-7000-8000-000000000103",
  org_id: "org-1",
  name: "Temp Migration",
  token_prefix: "gscim_exp00001…",
  last_used_at: null,
  expires_at: "2020-01-01T00:00:00Z",
  revoked_at: null,
  created_at: "2019-12-01T00:00:00Z",
};

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

describe("Control Center IdentitySection", () => {
  beforeEach(() => {
    clearSettingsCaches();
    resetAdminIdentity();
  });

  afterEach(() => {
    cleanup();
    clearSettingsCaches();
    resetAdminIdentity();
    vi.restoreAllMocks();
  });

  it("renders providers with protocol/status/env badges, endpoints, and env read-only protection", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.endsWith("/api/v1/admin/auth/providers") && method === "GET") {
        return jsonResponse({ providers: [dbOidcProvider, dbSamlProvider, envOidcProvider] });
      }
      if (url.endsWith("/api/v1/admin/scim/tokens") && method === "GET") {
        return jsonResponse({ tokens: [], scim_base_url: "https://guild.example.com/scim/v2" });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });

    render(<IdentitySection />);

    expect(await screen.findByText("Okta")).toBeTruthy();
    expect(screen.getByText("Microsoft Entra ID")).toBeTruthy();
    expect(screen.getByText("OIDC SSO")).toBeTruthy();

    // Protocol & status badges
    expect(screen.getAllByText("OIDC").length).toBeGreaterThanOrEqual(2);
    expect(screen.getByText("SAML 2.0")).toBeTruthy();
    expect(screen.getByText("Default")).toBeTruthy();
    expect(screen.getByText("Disabled")).toBeTruthy();
    expect(screen.getByText("Environment")).toBeTruthy();

    // Copyable endpoints
    expect(screen.getAllByText(/\/api\/v1\/auth\/oidc\/callback/).length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText(/\/api\/v1\/auth\/saml\/acs/)).toBeTruthy();
    expect(screen.getByText(/\/api\/v1\/auth\/saml\/metadata\?provider=entra-saml/)).toBeTruthy();

    // Env provider has no Edit or Delete buttons, while DB providers do
    expect(screen.queryByRole("button", { name: "Edit OIDC SSO" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Delete OIDC SSO" })).toBeNull();
    expect(screen.getByRole("button", { name: "Edit Okta" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Delete Okta" })).toBeTruthy();
  });

  it("creates OIDC and SAML providers using presets and submits expected payloads", async () => {
    const providers: AuthProvider[] = [];
    const postPayloads: unknown[] = [];

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.endsWith("/api/v1/admin/auth/providers") && method === "GET") {
        return jsonResponse({ providers: [...providers] });
      }
      if (url.endsWith("/api/v1/admin/auth/providers") && method === "POST") {
        const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        postPayloads.push(body);
        const created: AuthProvider = {
          id: `01900000-0000-7000-8000-00000000001${providers.length + 1}`,
          org_id: "org-1",
          slug: String(body.slug),
          name: String(body.name),
          protocol: body.protocol as "oidc" | "saml",
          enabled: Boolean(body.enabled),
          is_default: Boolean(body.is_default),
          source: "db",
          has_secret: Boolean(body.client_secret),
          config: body.config as AuthProvider["config"],
          created_at: "2026-03-01T00:00:00Z",
          updated_at: "2026-03-01T00:00:00Z",
        };
        providers.push(created);
        return jsonResponse({ provider: created }, 201);
      }
      if (url.endsWith("/api/v1/admin/scim/tokens") && method === "GET") {
        return jsonResponse({ tokens: [], scim_base_url: "https://guild.example.com/scim/v2" });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });

    render(<IdentitySection />);
    await screen.findByText("No identity providers configured");

    // 1) Add OIDC provider with Okta preset
    fireEvent.click(screen.getAllByRole("button", { name: /Add provider/i })[0]);
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Okta (OIDC)" }));
    fireEvent.change(within(dialog).getByLabelText("Issuer URL"), {
      target: { value: "https://corp.okta.com/oauth2/default" },
    });
    fireEvent.change(within(dialog).getByLabelText("Client ID"), {
      target: { value: "okta-cid-123" },
    });
    fireEvent.change(within(dialog).getByLabelText("Client secret"), {
      target: { value: "super-secret" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create provider" }));

    await waitFor(() => {
      expect(postPayloads).toHaveLength(1);
    });
    expect(postPayloads[0]).toMatchObject({
      name: "Okta",
      slug: "okta",
      protocol: "oidc",
      enabled: true,
      client_secret: "super-secret",
      config: {
        issuer: "https://corp.okta.com/oauth2/default",
        client_id: "okta-cid-123",
        groups_claim: "groups",
        admin_role: "guild-admin",
      },
    });
    expect(await screen.findByText("Okta")).toBeTruthy();

    // 2) Add SAML 2.0 provider with Microsoft Entra ID (SAML 2.0) preset
    fireEvent.click(screen.getByRole("button", { name: /Add provider/i }));
    const samlDialog = await screen.findByRole("dialog");
    fireEvent.click(within(samlDialog).getByRole("button", { name: "Microsoft Entra ID (SAML 2.0)" }));
    fireEvent.change(within(samlDialog).getByLabelText("IdP Entity ID"), {
      target: { value: "https://sts.windows.net/abc/" },
    });
    fireEvent.change(within(samlDialog).getByLabelText("IdP SSO URL"), {
      target: { value: "https://login.microsoftonline.com/abc/saml2" },
    });
    fireEvent.change(within(samlDialog).getByLabelText("IdP Certificate (PEM)"), {
      target: { value: "-----BEGIN CERTIFICATE-----\nCERTDATA\n-----END CERTIFICATE-----" },
    });
    fireEvent.click(within(samlDialog).getByRole("button", { name: "Create provider" }));

    await waitFor(() => {
      expect(postPayloads).toHaveLength(2);
    });
    expect(postPayloads[1]).toMatchObject({
      name: "Microsoft Entra ID",
      slug: "entra-saml",
      protocol: "saml",
      config: {
        idp_entity_id: "https://sts.windows.net/abc/",
        idp_sso_url: "https://login.microsoftonline.com/abc/saml2",
        idp_certificate_pem: "-----BEGIN CERTIFICATE-----\nCERTDATA\n-----END CERTIFICATE-----",
        email_attr: "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress",
      },
    });
    expect(await screen.findByText("Microsoft Entra ID")).toBeTruthy();
  });

  it("tests providers inline and preserves client secret when editing with blank secret", async () => {
    const putBodies: Record<string, unknown>[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.endsWith("/api/v1/admin/auth/providers") && method === "GET") {
        return jsonResponse({ providers: [dbOidcProvider] });
      }
      if (url.endsWith(`/api/v1/admin/auth/providers/${dbOidcProvider.id}/test`) && method === "POST") {
        return jsonResponse({
          ok: true,
          protocol: "oidc",
          message: "OIDC discovery and JWKS verified",
          details: {
            issuer: "https://acme.okta.com/oauth2/default",
            jwks_key_count: 2,
          },
        });
      }
      if (url.endsWith(`/api/v1/admin/auth/providers/${dbOidcProvider.id}`) && method === "PUT") {
        const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        putBodies.push(body);
        return jsonResponse({ provider: { ...dbOidcProvider, name: String(body.name) } });
      }
      if (url.endsWith("/api/v1/admin/scim/tokens") && method === "GET") {
        return jsonResponse({ tokens: [], scim_base_url: "https://guild.example.com/scim/v2" });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });

    render(<IdentitySection />);
    await screen.findByText("Okta");

    // Click Test button and verify inline result
    fireEvent.click(screen.getByRole("button", { name: /^Test$/i }));
    expect(await screen.findByText("OIDC discovery and JWKS verified")).toBeTruthy();
    expect(screen.getByText("2")).toBeTruthy();

    // Click Edit and verify hint about existing secret
    fireEvent.click(screen.getByRole("button", { name: "Edit Okta" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/Leave blank to keep existing client secret/i)).toBeTruthy();
    fireEvent.change(within(dialog).getByLabelText("Display name"), { target: { value: "Okta Corp" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save changes" }));

    await waitFor(() => {
      expect(putBodies).toHaveLength(1);
    });
    expect(putBodies[0].name).toBe("Okta Corp");
    expect(putBodies[0].client_secret).toBeUndefined();
  });

  it("manages SCIM 2.0 base URL, create-once bearer tokens, statuses, and revocation", async () => {
    let tokens: SCIMToken[] = [activeToken, revokedToken, expiredToken];
    let createdPayload: Record<string, unknown> | null = null;
    let deletedId: string | null = null;

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.endsWith("/api/v1/admin/auth/providers") && method === "GET") {
        return jsonResponse({ providers: [] });
      }
      if (url.endsWith("/api/v1/admin/scim/tokens") && method === "GET") {
        return jsonResponse({
          tokens: [...tokens],
          scim_base_url: "https://guild.example.com/scim/v2",
        });
      }
      if (url.endsWith("/api/v1/admin/scim/tokens") && method === "POST") {
        createdPayload = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        const newTok: SCIMToken = {
          id: "01900000-0000-7000-8000-000000000199",
          org_id: "org-1",
          name: String(createdPayload.name),
          token_prefix: "gscim_new98765…",
          last_used_at: null,
          expires_at: "2027-01-01T00:00:00Z",
          revoked_at: null,
          created_at: "2026-03-10T00:00:00Z",
        };
        tokens = [newTok, ...tokens];
        return jsonResponse({
          token: { ...newTok, token: "gscim_new98765_secret_plaintext_once" },
          scim_base_url: "https://guild.example.com/scim/v2",
        });
      }
      if (url.includes("/api/v1/admin/scim/tokens/") && method === "DELETE") {
        deletedId = url.split("/").pop() ?? null;
        tokens = tokens.map((t) => (t.id === deletedId ? { ...t, revoked_at: "2026-03-11T00:00:00Z" } : t));
        return jsonResponse({ ok: true });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });

    render(<IdentitySection />);
    fireEvent.click(screen.getByRole("tab", { name: "SCIM 2.0 Provisioning" }));

    expect(await screen.findByText("https://guild.example.com/scim/v2")).toBeTruthy();
    expect(screen.getByText("Okta Prod SCIM")).toBeTruthy();
    expect(screen.getByText("gscim_abcd1234…")).toBeTruthy();
    expect(screen.queryByText(/……/)).toBeNull();
    expect(screen.getAllByText(/Last used: Never used/).length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText("Active")).toBeTruthy();
    expect(screen.getByText("Revoked")).toBeTruthy();
    expect(screen.getByText("Expired")).toBeTruthy();

    // Create a new SCIM token and verify create-once banner
    fireEvent.change(screen.getByLabelText("Token name"), { target: { value: "Entra Prod SCIM" } });
    fireEvent.change(screen.getByLabelText("Expires in days (optional)"), { target: { value: "90" } });
    fireEvent.click(screen.getByRole("button", { name: /Create token/i }));

    expect(await screen.findByText("gscim_new98765_secret_plaintext_once")).toBeTruthy();
    expect(screen.getByText(/will not be shown again/i)).toBeTruthy();
    expect(createdPayload).toEqual({ name: "Entra Prod SCIM", expires_in_days: 90 });

    // Dismiss one-time banner
    fireEvent.click(screen.getByRole("button", { name: "Dismiss created token" }));
    expect(screen.queryByText("gscim_new98765_secret_plaintext_once")).toBeNull();

    // Revoke token
    fireEvent.click(screen.getByRole("button", { name: "Revoke Okta Prod SCIM" }));
    const alertDialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(alertDialog).getByRole("button", { name: "Revoke" }));

    await waitFor(() => {
      expect(deletedId).toBe(activeToken.id);
    });
  });

  it("preserves advanced OIDC and SAML config fields on edit and avoids double ellipsis on SCIM token prefix", async () => {
    const oidcWithAdvanced: AuthProvider = {
      ...dbOidcProvider,
      config: {
        ...dbOidcProvider.config,
        jwks_url: "https://acme.okta.com/oauth2/default/v1/keys",
        auto_redirect: true,
      },
    };
    const samlWithAdvanced: AuthProvider = {
      ...dbSamlProvider,
      config: {
        ...dbSamlProvider.config,
        name_id_format: "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress",
        want_assertions_signed: false,
      },
    };

    const putPayloads: { id: string; body: Record<string, unknown> }[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.endsWith("/api/v1/admin/auth/providers") && method === "GET") {
        return jsonResponse({ providers: [oidcWithAdvanced, samlWithAdvanced] });
      }
      if (url.includes("/api/v1/admin/auth/providers/") && method === "PUT") {
        const id = url.split("/").pop() ?? "";
        const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        putPayloads.push({ id, body });
        return jsonResponse({ provider: id === oidcWithAdvanced.id ? oidcWithAdvanced : samlWithAdvanced });
      }
      if (url.endsWith("/api/v1/admin/scim/tokens") && method === "GET") {
        return jsonResponse({
          tokens: [activeToken],
          scim_base_url: "https://guild.example.com/scim/v2",
        });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });

    render(<IdentitySection />);
    await screen.findByText("Okta");

    // 1) Edit OIDC provider without touching advanced fields: verify jwks_url and auto_redirect are loaded & preserved
    fireEvent.click(screen.getByRole("button", { name: "Edit Okta" }));
    const oidcDialog = await screen.findByRole("dialog");
    expect((within(oidcDialog).getByLabelText("JWKS URL (optional)") as HTMLInputElement).value).toBe(
      "https://acme.okta.com/oauth2/default/v1/keys",
    );
    expect(
      within(oidcDialog).getByRole("switch", { name: "Auto-redirect to provider" }).getAttribute("aria-checked"),
    ).toBe("true");
    fireEvent.click(within(oidcDialog).getByRole("button", { name: "Save changes" }));

    await waitFor(() => {
      expect(putPayloads).toHaveLength(1);
    });
    expect(putPayloads[0].id).toBe(oidcWithAdvanced.id);
    expect(putPayloads[0].body.config).toMatchObject({
      jwks_url: "https://acme.okta.com/oauth2/default/v1/keys",
      auto_redirect: true,
    });

    // 2) Edit SAML provider without touching advanced fields: verify name_id_format and want_assertions_signed=false are loaded & preserved
    fireEvent.click(screen.getByRole("button", { name: "Edit Microsoft Entra ID" }));
    const samlDialog = await screen.findByRole("dialog");
    expect((within(samlDialog).getByLabelText("NameID format (optional)") as HTMLInputElement).value).toBe(
      "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress",
    );
    expect(
      within(samlDialog).getByRole("switch", { name: "Require signed SAML assertions" }).getAttribute("aria-checked"),
    ).toBe("false");
    fireEvent.click(within(samlDialog).getByRole("button", { name: "Save changes" }));

    await waitFor(() => {
      expect(putPayloads).toHaveLength(2);
    });
    expect(putPayloads[1].id).toBe(samlWithAdvanced.id);
    expect(putPayloads[1].body.config).toMatchObject({
      name_id_format: "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress",
      want_assertions_signed: false,
    });

    // 3) Verify SCIM token_prefix renders with a single trailing ellipsis (no double ellipsis)
    fireEvent.click(screen.getByRole("tab", { name: "SCIM 2.0 Provisioning" }));
    expect(await screen.findByText("gscim_abcd1234…")).toBeTruthy();
    expect(screen.queryByText("gscim_abcd1234……")).toBeNull();
  });

  it("derives active tab from URL detail and notifies onDetailChange when switching tabs", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.endsWith("/api/v1/admin/auth/providers")) {
        return jsonResponse({ providers: [dbOidcProvider] });
      }
      if (url.endsWith("/api/v1/admin/scim/tokens")) {
        return jsonResponse({ tokens: [activeToken], scim_base_url: "https://guild.example.com/scim/v2" });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const onDetailChange = vi.fn();
    const { rerender } = render(<IdentitySection detail="scim" onDetailChange={onDetailChange} />);

    // URL detail="scim" opens the SCIM 2.0 tab immediately.
    expect(screen.getByRole("tab", { name: "SCIM 2.0 Provisioning" }).getAttribute("aria-selected")).toBe("true");
    expect(screen.getByRole("tab", { name: "Authentication Providers" }).getAttribute("aria-selected")).toBe("false");
    expect(await screen.findByText("Okta Prod SCIM")).toBeTruthy();

    // Clicking Authentication Providers updates URL detail to null.
    fireEvent.click(screen.getByRole("tab", { name: "Authentication Providers" }));
    expect(onDetailChange).toHaveBeenCalledWith(null);

    // Rerendering with detail=null shows Providers tab and clicking SCIM updates URL detail to "scim".
    rerender(<IdentitySection detail={null} onDetailChange={onDetailChange} />);
    expect(screen.getByRole("tab", { name: "Authentication Providers" }).getAttribute("aria-selected")).toBe("true");
    expect(await screen.findByText("Okta")).toBeTruthy();

    fireEvent.click(screen.getByRole("tab", { name: "SCIM 2.0 Provisioning" }));
    expect(onDetailChange).toHaveBeenCalledWith("scim");
  });

  it("applies live admin_identity WebSocket pushes without HTTP reloads", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      throw new Error(`unexpected HTTP fetch: ${init?.method ?? "GET"} ${url}`);
    });

    const initialProvider = dbOidcProvider as unknown as AdminAuthProviderRow;
    const initialToken = activeToken as unknown as AdminSCIMTokenRow;
    const frame = parseServerFrame(
      JSON.stringify({
        type: "admin_identity",
        providers: [initialProvider],
        scim_tokens: [initialToken],
        scim_base_url: "https://guild.example.com/scim/v2",
      }),
    );
    expect(frame).not.toBeNull();
    if (!frame) throw new Error("expected admin_identity frame");
    expect(frame.type).toBe("admin_identity");

    // Seed store via socket router before mount (mirrors Control Center live socket).
    act(() => {
      routeMessage(frame, {
        onAdminIdentity: applyAdminIdentity,
        onThreadList: () => {},
        onChatStatus: () => {},
        onFrame: () => {},
        onSync: () => {},
      });
    });

    render(<IdentitySection />);
    expect(screen.getByText("Okta")).toBeTruthy();
    expect(fetchSpy).not.toHaveBeenCalled();

    // Another admin adds a SAML provider and revokes the SCIM token over WebSocket.
    const samlRow = dbSamlProvider as unknown as AdminAuthProviderRow;
    const revokedRow = {
      ...initialToken,
      revoked_at: "2026-03-15T00:00:00Z",
    } as AdminSCIMTokenRow;
    act(() => {
      applyAdminIdentity([initialProvider, samlRow], [revokedRow], "https://guild.example.com/scim/v2");
    });

    expect(screen.getByText("Microsoft Entra ID")).toBeTruthy();

    fireEvent.click(screen.getByRole("tab", { name: "SCIM 2.0 Provisioning" }));
    expect(screen.getByText("Okta Prod SCIM")).toBeTruthy();
    expect(screen.getByText("Revoked")).toBeTruthy();
    expect(fetchSpy).not.toHaveBeenCalled();
  });
});

describe("Control Center UsersSection & TeamsSection SCIM metadata", () => {
  afterEach(() => {
    cleanup();
    clearSettingsCaches();
    vi.restoreAllMocks();
  });

  it("displays title/department subtitle and SCIM / Pending sign-in / Deactivated badges on UsersSection", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes("/api/v1/admin/users")) {
        return jsonResponse({
          users: [
            {
              id: "u-1",
              email: "alice@example.com",
              display_name: "Alice Doe",
              role: "member",
              identity_type: "scim",
              active: true,
              title: "Staff Engineer",
              department: "Platform",
              scim_managed: true,
              teams: ["Engineering"],
              created_at: "2026-03-01T00:00:00Z",
            },
            {
              id: "u-2",
              email: "bob@example.com",
              display_name: "Bob Former",
              role: "member",
              identity_type: "oidc",
              active: false,
              scim_managed: true,
              teams: [],
              created_at: "2026-02-01T00:00:00Z",
            },
          ],
        });
      }
      if (url.includes("/api/v1/admin/usage/series")) {
        return jsonResponse({ rows: [] });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    render(<UsersSection detail={null} onDetailChange={() => {}} />);

    expect(await screen.findByText("Alice Doe")).toBeTruthy();
    expect(screen.getByText("Staff Engineer · Platform")).toBeTruthy();
    expect(screen.getAllByText("SCIM").length).toBe(2);
    expect(screen.getByText("Pending sign-in")).toBeTruthy();
    expect(screen.getByText("Deactivated")).toBeTruthy();
  });

  it("displays SCIM badge on TeamsSection without hardcoded Keycloak copy", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes("/api/v1/admin/teams")) {
        return jsonResponse({
          teams: [
            { id: "t-1", name: "Engineering", member_count: 5, scim_managed: true },
            { id: "t-2", name: "Design", member_count: 2, scim_managed: false },
          ],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    render(<TeamsSection detail={null} onDetailChange={() => {}} />);

    expect(await screen.findByText("Engineering")).toBeTruthy();
    expect(screen.getByText("SCIM")).toBeTruthy();
    expect(screen.queryByText(/keycloak/i)).toBeNull();
  });
});
