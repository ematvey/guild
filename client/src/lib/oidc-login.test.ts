import { describe, it, expect } from "vitest";
import {
  beginOidcLogin,
  beginProviderLogin,
  clearSignedOut,
  consumeOidcLogin,
  consumeSignedOut,
  markSignedOut,
  readSignedOutParam,
} from "./oidc-login";

const storage = () => {
  const values = new Map<string, string>();
  return {
    getItem: (k: string) => values.get(k) ?? null,
    setItem: (k: string, v: string) => {
      values.set(k, v);
    },
    removeItem: (k: string) => {
      values.delete(k);
    },
  };
};

describe("browser-bound OIDC", () => {
  it("accepts its tab's callback once", () => {
    const s = storage();
    const nonce = new URL(beginOidcLogin("org", s), "https://guild.test").searchParams.get("nonce");
    const fragment = `#oidc_token=legit&nonce=${nonce}`;
    expect(consumeOidcLogin(fragment, s)).toBe("legit");
    expect(consumeOidcLogin(fragment, s)).toBeNull();
  });

  it("rejects unsolicited, foreign-tab, and legacy token URLs", () => {
    const s = storage();
    const nonce = new URL(beginOidcLogin("org", s), "https://guild.test").searchParams.get("nonce");
    expect(consumeOidcLogin(`#oidc_token=attacker&nonce=${nonce}`, storage())).toBeNull();
    expect(consumeOidcLogin("#oidc_token=attacker&nonce=wrong", s)).toBeNull();
    beginOidcLogin("org", s);
    expect(consumeOidcLogin("#oidc_token=attacker", s)).toBeNull();
  });
});

describe("beginProviderLogin", () => {
  it("builds OIDC login URL with org_id, provider slug, and browser-bound nonce", () => {
    const s = storage();
    const url = new URL(beginProviderLogin({ slug: "okta", protocol: "oidc" }, "org-123", s), "https://guild.test");
    expect(url.pathname).toBe("/api/v1/auth/oidc/login");
    expect(url.searchParams.get("org_id")).toBe("org-123");
    expect(url.searchParams.get("provider")).toBe("okta");
    const nonce = url.searchParams.get("nonce");
    expect(nonce).toMatch(/^[0-9a-f]{64}$/);
    expect(consumeOidcLogin(`#oidc_token=tok&nonce=${nonce}`, s)).toBe("tok");
  });

  it("builds SAML 2.0 login URL with provider slug and browser-bound nonce", () => {
    const s = storage();
    const url = new URL(
      beginProviderLogin({ slug: "entra-saml", protocol: "saml" }, "org-456", s),
      "https://guild.test",
    );
    expect(url.pathname).toBe("/api/v1/auth/saml/login");
    expect(url.searchParams.get("org_id")).toBe("org-456");
    expect(url.searchParams.get("provider")).toBe("entra-saml");
    const nonce = url.searchParams.get("nonce");
    expect(nonce).toMatch(/^[0-9a-f]{64}$/);
    expect(consumeOidcLogin(`#oidc_token=saml-tok&nonce=${nonce}`, s)).toBe("saml-tok");
  });

  it("omits org_id when not supplied", () => {
    const s = storage();
    const url = new URL(beginProviderLogin({ slug: "google-saml", protocol: "saml" }, null, s), "https://guild.test");
    expect(url.pathname).toBe("/api/v1/auth/saml/login");
    expect(url.searchParams.get("org_id")).toBeNull();
    expect(url.searchParams.get("provider")).toBe("google-saml");
  });

  it("includes prompt on OIDC logins when specified and omits it for SAML", () => {
    const s = storage();
    const oidcUrl = new URL(
      beginProviderLogin({ slug: "keycloak", protocol: "oidc" }, "org-1", s, { prompt: "select_account" }),
      "https://guild.test",
    );
    expect(oidcUrl.searchParams.get("prompt")).toBe("select_account");

    const legacyUrl = new URL(beginOidcLogin("org-1", s, { prompt: "login" }), "https://guild.test");
    expect(legacyUrl.searchParams.get("prompt")).toBe("login");

    const samlUrl = new URL(
      beginProviderLogin({ slug: "entra-saml", protocol: "saml" }, "org-1", s, { prompt: "select_account" }),
      "https://guild.test",
    );
    expect(samlUrl.searchParams.get("prompt")).toBeNull();
  });
});

describe("signed-out marker", () => {
  it("detects ?signed_out=1 query parameter", () => {
    expect(readSignedOutParam("?signed_out=1")).toBe(true);
    expect(readSignedOutParam("?foo=bar&signed_out=1")).toBe(true);
    expect(readSignedOutParam("signed_out=1")).toBe(true);
    expect(readSignedOutParam("?signed_out=0")).toBe(false);
    expect(readSignedOutParam("")).toBe(false);
  });

  it("tracks explicit sign-out and clears when sign-in begins", () => {
    const s = storage();
    expect(consumeSignedOut(s)).toBe(false);

    markSignedOut(s);
    expect(consumeSignedOut(s)).toBe(true);

    clearSignedOut(s);
    expect(consumeSignedOut(s)).toBe(false);

    markSignedOut(s);
    beginOidcLogin("org-1", s);
    expect(consumeSignedOut(s)).toBe(false);

    markSignedOut(s);
    beginProviderLogin({ slug: "keycloak", protocol: "oidc" }, "org-1", s);
    expect(consumeSignedOut(s)).toBe(false);
  });
});
