// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { consumeSignedOut, markSignedOut } from "../lib/oidc-login";
import { readSsoError, WebLogin } from "./web-login";

describe("readSsoError", () => {
  it("reads error_description from query or hash parameters", () => {
    expect(readSsoError("?error=missing_refresh_token&error_description=Refresh+token+missing", "")).toBe(
      "Refresh token missing",
    );
    expect(readSsoError("", "#oidc_error=ID+token+invalid")).toBe("ID token invalid");
  });

  it("maps known SSO error codes to actionable guidance", () => {
    expect(readSsoError("?error=missing_refresh_token", "")).toContain("offline_access");
    expect(readSsoError("", "#error=invalid_id_token")).toContain("ID token");
    expect(readSsoError("?error=account_deactivated", "")).toBe(
      "Your account has been deactivated by your organization.",
    );
    expect(readSsoError("", "")).toBeNull();
  });
});

describe("WebLogin", () => {
  beforeEach(() => {
    window.history.replaceState(null, "", "/");
    sessionStorage.clear();
  });

  afterEach(() => {
    cleanup();
    sessionStorage.clear();
    vi.unstubAllGlobals();
  });

  it("auto-redirects immediately when a single provider is configured without showing the login card", async () => {
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        Response.json({
          org_id: "org-1",
          providers: [
            {
              id: "p1",
              slug: "okta",
              name: "Okta",
              protocol: "oidc",
              is_default: true,
              auto_redirect: true,
              login_url: "/api/v1/auth/oidc/login?provider=okta",
            },
          ],
        }),
      ),
    );
    render(<WebLogin navigate={navigate} />);
    expect(screen.getByText("Checking sign-in…")).toBeTruthy();
    expect(screen.queryByRole("button")).toBeNull();

    await waitFor(() => expect(navigate).toHaveBeenCalledTimes(1));
    const url = new URL(navigate.mock.calls[0][0], "https://guild.test");
    expect(url.pathname).toBe("/api/v1/auth/oidc/login");
    expect(url.searchParams.get("provider")).toBe("okta");
    expect(url.searchParams.get("org_id")).toBe("org-1");
    expect(url.searchParams.get("nonce")).toMatch(/^[0-9a-f]{64}$/);
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("auto-redirects to the provider with auto_redirect=true when multiple providers exist", async () => {
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        Response.json({
          org_id: "org-1",
          providers: [
            {
              id: "p-saml",
              slug: "entra-saml",
              name: "Microsoft Entra ID",
              protocol: "saml",
              is_default: false,
              auto_redirect: false,
            },
            {
              id: "p-oidc",
              slug: "keycloak",
              name: "Keycloak",
              protocol: "oidc",
              is_default: true,
              auto_redirect: true,
            },
          ],
        }),
      ),
    );
    render(<WebLogin navigate={navigate} />);
    await waitFor(() => expect(navigate).toHaveBeenCalledTimes(1));
    const url = new URL(navigate.mock.calls[0][0], "https://guild.test");
    expect(url.pathname).toBe("/api/v1/auth/oidc/login");
    expect(url.searchParams.get("provider")).toBe("keycloak");
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("renders primary default provider and secondary OIDC/SAML buttons without auto-redirecting when none has auto_redirect", async () => {
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        Response.json({
          org_id: "org-1",
          providers: [
            {
              id: "p-saml",
              slug: "entra-saml",
              name: "Microsoft Entra ID",
              protocol: "saml",
              is_default: false,
              auto_redirect: false,
            },
            {
              id: "p-oidc",
              slug: "okta",
              name: "Okta",
              protocol: "oidc",
              is_default: true,
              auto_redirect: false,
            },
          ],
        }),
      ),
    );
    render(<WebLogin navigate={navigate} />);
    await screen.findByRole("button", { name: /Continue with Okta/i });
    const buttons = screen.getAllByRole("button");
    expect(buttons).toHaveLength(2);
    // Default provider comes first
    expect(buttons[0].textContent).toContain("Continue with Okta");
    expect(buttons[0].textContent).toContain("OIDC");
    expect(buttons[1].textContent).toContain("Continue with Microsoft Entra ID");
    expect(buttons[1].textContent).toContain("SAML");
    expect(navigate).not.toHaveBeenCalled();
  });

  it("lets a signed-out member retry discovery and open the native form", async () => {
    markSignedOut();
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(Response.json({ configured: false }))
        .mockResolvedValueOnce(Response.json({ native: true, providers: [] })),
    );
    render(<WebLogin navigate={navigate} />);
    fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
    expect(await screen.findByLabelText("Email")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(navigate).not.toHaveBeenCalled();
  });

  it("shows the native form without a status message after sign-out", async () => {
    markSignedOut();
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ native: true, providers: [] })));
    render(<WebLogin navigate={vi.fn()} />);
    expect(await screen.findByLabelText("Email")).toBeTruthy();
    expect(screen.getByLabelText("Password")).toBeTruthy();
    expect(screen.queryByText("You signed out.")).toBeNull();
  });

  it("prevents auto-redirect after explicit sign-out and shows the Sign in again button", async () => {
    markSignedOut();
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        Response.json({
          org_id: "org-1",
          providers: [
            {
              id: "p1",
              slug: "keycloak",
              name: "Keycloak",
              protocol: "oidc",
              is_default: true,
              auto_redirect: true,
            },
          ],
        }),
      ),
    );
    render(<WebLogin navigate={navigate} />);
    expect(screen.queryByText("You signed out.")).toBeNull();
    const signInAgain = await screen.findByRole("button", { name: "Sign in again" });
    expect(navigate).not.toHaveBeenCalled();

    fireEvent.click(signInAgain);
    expect(navigate).toHaveBeenCalledTimes(1);
    expect(consumeSignedOut()).toBe(false);
    const url = new URL(navigate.mock.calls[0][0], "https://guild.test");
    expect(url.pathname).toBe("/api/v1/auth/oidc/login");
    expect(url.searchParams.get("provider")).toBe("keycloak");
    expect(url.searchParams.get("prompt")).toBe("select_account");
  });

  it("handles ?signed_out=1 by suppressing auto-redirect, persisting marker, scrubbing URL, and passing prompt=select_account on re-sign-in", async () => {
    window.history.replaceState(null, "", "/?signed_out=1");
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        Response.json({
          org_id: "org-1",
          providers: [
            {
              id: "p1",
              slug: "keycloak",
              name: "Keycloak",
              protocol: "oidc",
              is_default: true,
              auto_redirect: true,
            },
          ],
        }),
      ),
    );
    render(<WebLogin navigate={navigate} />);
    expect(screen.queryByText("You signed out.")).toBeNull();
    const signInAgain = await screen.findByRole("button", { name: "Sign in again" });
    expect(navigate).not.toHaveBeenCalled();
    expect(consumeSignedOut()).toBe(true);
    expect(window.location.search).toBe("");
    expect(window.location.pathname).toBe("/");

    fireEvent.click(signInAgain);
    expect(navigate).toHaveBeenCalledTimes(1);
    expect(consumeSignedOut()).toBe(false);
    const url = new URL(navigate.mock.calls[0][0], "https://guild.test");
    expect(url.pathname).toBe("/api/v1/auth/oidc/login");
    expect(url.searchParams.get("provider")).toBe("keycloak");
    expect(url.searchParams.get("prompt")).toBe("select_account");
  });

  it("prevents auto-redirect on SSO callback error (?error=account_deactivated) and surfaces the error alert", async () => {
    window.history.replaceState(null, "", "/?error=account_deactivated");
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        Response.json({
          org_id: "org-1",
          providers: [
            {
              id: "p1",
              slug: "okta",
              name: "Okta",
              protocol: "oidc",
              is_default: true,
              auto_redirect: true,
            },
          ],
        }),
      ),
    );
    render(<WebLogin navigate={navigate} />);
    expect(await screen.findByRole("button", { name: "Continue with Okta" })).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toBe("Your account has been deactivated by your organization.");
    expect(navigate).not.toHaveBeenCalled();
  });

  it("renders SSO-only sign-in without password fields and surfaces callback error_description", async () => {
    window.history.replaceState(null, "", "/?error_description=Identity+provider+did+not+issue+a+refresh+token");
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(Response.json({ configured: true, org_id: "00000000-0000-4000-8000-000000000001" })),
    );
    render(<WebLogin navigate={navigate} />);
    expect(await screen.findByRole("button", { name: "Continue with SSO" })).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toContain("Identity provider did not issue a refresh token");
    expect(screen.queryByPlaceholderText("Password")).toBeNull();
    expect(screen.queryByPlaceholderText("Email")).toBeNull();
    expect(screen.queryByText(/keycloak/i)).toBeNull();
    expect(navigate).not.toHaveBeenCalled();
  });

  it("falls back to /api/v1/auth/oidc/status when /api/v1/auth/providers returns 404 and auto-redirects", async () => {
    const navigate = vi.fn();
    const fetchMock = vi.fn().mockImplementation(async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes("/api/v1/auth/providers")) {
        return new Response("not found", { status: 404 });
      }
      if (url.includes("/api/v1/auth/oidc/status")) {
        return Response.json({ configured: true, org_id: "org-legacy" });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<WebLogin navigate={navigate} />);
    await waitFor(() => expect(navigate).toHaveBeenCalledTimes(1));
    const url = new URL(navigate.mock.calls[0][0], "https://guild.test");
    expect(url.pathname).toBe("/api/v1/auth/oidc/login");
    expect(url.searchParams.get("org_id")).toBe("org-legacy");
  });
});
