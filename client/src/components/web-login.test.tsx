// @vitest-environment happy-dom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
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
    expect(readSsoError("", "")).toBeNull();
  });
});

describe("WebLogin", () => {
  beforeEach(() => {
    window.history.replaceState(null, "", "/");
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("renders SSO-only sign-in without password fields and surfaces callback errors", async () => {
    window.history.replaceState(null, "", "/?error_description=Identity+provider+did+not+issue+a+refresh+token");
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(Response.json({ configured: true, org_id: "00000000-0000-4000-8000-000000000001" })),
    );
    render(<WebLogin />);
    expect(await screen.findByRole("button", { name: "Continue with SSO" })).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toContain("Identity provider did not issue a refresh token");
    expect(screen.queryByPlaceholderText("Password")).toBeNull();
    expect(screen.queryByPlaceholderText("Email")).toBeNull();
    expect(screen.queryByText(/keycloak/i)).toBeNull();
  });
});
