// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { parseOAuthAuthorizeRoute } from "./thread/route";
import { OAuthAuthorizePage } from "./oauth-authorize";

const REQUEST = {
  response_type: "code",
  client_id: "client-1",
  redirect_uri: "https://client.example.test/callback",
  code_challenge: "challenge-1",
  code_challenge_method: "S256",
  scope: "guild",
  state: "state-1",
  resource: "https://guild.example.test/mcp",
};

const QUERY = new URLSearchParams(REQUEST).toString();
const CONSENT_URL = `/oauth/authorize?${QUERY}`;
const REDIRECT_URL = "https://client.example.test/callback?code=gmc_1&state=state-1";

const json = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

const contextBody = {
  client_name: "Sample MCP Client",
  scope: "guild",
  redirect_uri: REQUEST.redirect_uri,
};

function parsedRequest() {
  const request = parseOAuthAuthorizeRoute(window.location.pathname, window.location.search);
  if (request === null) throw new Error("consent route did not parse");
  return request;
}

beforeEach(() => {
  window.history.replaceState(null, "", CONSENT_URL);
  sessionStorage.clear();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  sessionStorage.clear();
});

describe("OAuthAuthorizePage", () => {
  it("parses the query string and loads the consent context", async () => {
    const fetchMock = vi.fn(async (url: string) => {
      if (url.startsWith("/api/v1/oauth/authorize/context?")) {
        return json(200, contextBody);
      }
      throw new Error(`unexpected request: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<OAuthAuthorizePage request={parsedRequest()} navigate={() => {}} />);

    expect(await screen.findByText("Sample MCP Client")).toBeTruthy();
    expect(screen.getByText(window.location.origin)).toBeTruthy();
    expect(screen.getByText(REQUEST.redirect_uri)).toBeTruthy();
    expect(screen.getByText(/Threads search, Spaces, Apps, Skills/)).toBeTruthy();
    const contextCall = new URL(String(fetchMock.mock.calls[0]?.[0]), "https://guild.test");
    expect(contextCall.pathname).toBe("/api/v1/oauth/authorize/context");
    expect(contextCall.searchParams.get("client_id")).toBe(REQUEST.client_id);
    expect(contextCall.searchParams.get("redirect_uri")).toBe(REQUEST.redirect_uri);
    expect(contextCall.searchParams.get("code_challenge")).toBe(REQUEST.code_challenge);
    expect(contextCall.searchParams.get("code_challenge_method")).toBe("S256");
    expect(contextCall.searchParams.get("scope")).toBe("guild");
    expect(contextCall.searchParams.get("state")).toBe(REQUEST.state);
    expect(contextCall.searchParams.get("resource")).toBe(REQUEST.resource);
  });

  it("omits resource when the query does not name one", () => {
    const params = new URLSearchParams(REQUEST);
    params.delete("resource");
    const request = parseOAuthAuthorizeRoute("/oauth/authorize", `?${params.toString()}`);
    expect(request).not.toBeNull();
    expect(request?.resource).toBeUndefined();
    expect("resource" in (request ?? {})).toBe(false);
  });

  it("approves the grant and navigates to the redirect URL", async () => {
    const navigate = vi.fn();
    const calls: { url: string; init?: RequestInit }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        calls.push({ url, init });
        if (url.startsWith("/api/v1/oauth/authorize/context?")) return json(200, contextBody);
        if (url === "/api/v1/oauth/authorize/decision" && init?.method === "POST") {
          return json(200, { redirect_url: REDIRECT_URL });
        }
        throw new Error(`unexpected request: ${url}`);
      }),
    );
    render(<OAuthAuthorizePage request={parsedRequest()} navigate={navigate} />);

    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    await waitFor(() => expect(navigate).toHaveBeenCalledWith(REDIRECT_URL));
    const decision = calls.find((call) => call.url === "/api/v1/oauth/authorize/decision");
    expect(decision?.init?.method).toBe("POST");
    expect(JSON.parse(String(decision?.init?.body))).toEqual({ ...REQUEST, approve: true });
  });

  it("denies the grant and navigates to the redirect URL", async () => {
    const navigate = vi.fn();
    const calls: { url: string; init?: RequestInit }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        calls.push({ url, init });
        if (url.startsWith("/api/v1/oauth/authorize/context?")) return json(200, contextBody);
        if (url === "/api/v1/oauth/authorize/decision" && init?.method === "POST") {
          return json(200, {
            redirect_url: `${REQUEST.redirect_uri}?error=access_denied&state=${REQUEST.state}`,
          });
        }
        throw new Error(`unexpected request: ${url}`);
      }),
    );
    render(<OAuthAuthorizePage request={parsedRequest()} navigate={navigate} />);

    fireEvent.click(await screen.findByRole("button", { name: "Deny" }));
    await waitFor(() =>
      expect(navigate).toHaveBeenCalledWith(`${REQUEST.redirect_uri}?error=access_denied&state=${REQUEST.state}`),
    );
    const decision = calls.find((call) => call.url === "/api/v1/oauth/authorize/decision");
    expect(decision?.init?.method).toBe("POST");
    expect(JSON.parse(String(decision?.init?.body))).toEqual({ ...REQUEST, approve: false });
  });

  it("sends an anonymous visitor to the existing login flow with the full return_to URL", async () => {
    const navigate = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url === "/api/v1/auth/providers") {
          return json(200, {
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
          });
        }
        throw new Error(`unexpected request: ${url}`);
      }),
    );
    render(
      <OAuthAuthorizePage
        request={parsedRequest()}
        signedIn={false}
        loginNavigate={navigate}
        navigate={() => {}}
      />,
    );

    await waitFor(() => expect(navigate).toHaveBeenCalledTimes(1));
    const login = new URL(navigate.mock.calls[0][0], "https://guild.test");
    expect(login.pathname).toBe("/api/v1/auth/oidc/login");
    expect(login.searchParams.get("provider")).toBe("okta");
    expect(login.searchParams.get("return_to")).toBe(CONSENT_URL);
  });

  it("renders server error text on a 400 response", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => json(400, { error: "invalid_client", error_description: "Unknown client_id" })),
    );
    render(<OAuthAuthorizePage request={parsedRequest()} navigate={() => {}} />);

    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("Unknown client_id");
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
  });
});
