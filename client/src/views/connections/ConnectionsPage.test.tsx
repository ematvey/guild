// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { MemberConnection } from "@guild/wire/rest";

vi.mock("../../lib/session", () => ({
  HAS_SHELL: false,
  HAS_ENGINE: false,
  apiUrl: (path: string) => path,
  serverUrl: () => "http://localhost:18080",
  serverBase: () => "",
  getToken: () => null,
  guildSurfaceHeaders: () => ({}),
  refreshSession: async () => false,
}));

const openExternalMock = vi.hoisted(() => vi.fn());
vi.mock("../../lib/open-external", () => ({
  openExternal: openExternalMock,
}));

import { ConnectionsPage } from "./ConnectionsPage";
import { OnboardingConnectionsDialog } from "./OnboardingConnectionsDialog";
import { applyMemberConnections, resetMemberConnections } from "./connections-store";

let fetchMock: ReturnType<typeof vi.fn>;
let localStore: Map<string, string>;

beforeEach(() => {
  fetchMock = vi.fn();
  localStore = new Map<string, string>();
  vi.stubGlobal("fetch", fetchMock);
  vi.stubGlobal("localStorage", {
    getItem: (k: string) => localStore.get(k) ?? null,
    setItem: (k: string, v: string) => {
      localStore.set(k, v);
    },
    removeItem: (k: string) => {
      localStore.delete(k);
    },
    clear: () => {
      localStore.clear();
    },
  });
  openExternalMock.mockReset();
  resetMemberConnections();
  window.sessionStorage.clear();
});

afterEach(() => {
  cleanup();
  resetMemberConnections();
  vi.unstubAllGlobals();
});

const SERVER_ID = "00000000-0000-4000-8000-000000000901";

describe("ConnectionsPage & OnboardingConnectionsDialog", () => {
  it("never shows org-only integrations (allow_member_auth: false) as personal-connectable or required", async () => {
    const orgOnly = {
      integration: "corp-jira",
      kind: "mcp",
      label: "Corp Jira",
      mode: "per_user_oauth",
      auth_method: "oauth_dcr",
      allow_member_auth: false,
      required: true,
      required_teams: ["engineering"],
      status: "not_connected",
      ceiling: "read",
      tool_count: 5,
      oauth_configured: true,
    } as MemberConnection & { allow_member_auth: boolean };

    fetchMock.mockImplementation(async (url: string) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 1, connections: [orgOnly] });
      }
      if (url === "/api/v1/mcp/servers") {
        return Response.json({ servers: [] });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    });

    render(<ConnectionsPage />);

    expect(await screen.findByText("Corp Jira")).toBeTruthy();
    expect(screen.getByText("Shared by your organization")).toBeTruthy();
    expect(screen.queryByText("Required for your teams")).toBeNull();
    await waitFor(() => expect(screen.queryByText("Custom integrations")).toBeNull());
    expect(screen.queryByRole("button", { name: "Connect" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Token" })).toBeNull();
    expect(screen.queryByText(/required team/i)).toBeNull();

    // Onboarding dialog must also stay closed for allow_member_auth === false.
    applyMemberConnections(1, [orgOnly]);
    const { container } = render(<OnboardingConnectionsDialog onOpenConnections={() => {}} />);
    expect(container.textContent).toBe("");
  });

  it("lists custom personal integrations and supports toggle, probe, and delete", async () => {
    const server = {
      id: SERVER_ID,
      name: "my-linear",
      url: "https://mcp.linear.app/mcp",
      enabled: true,
      oauth: false,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
      headers: [{ name: "Authorization", masked: "Bearer ••••••••" }],
    };

    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 0, connections: [] });
      }
      if (url === "/api/v1/mcp/servers" && (!init?.method || init.method === "GET")) {
        return Response.json({ servers: [server] });
      }
      if (url === `/api/v1/mcp/servers/${SERVER_ID}/probe` && init?.method === "POST") {
        return Response.json({
          ok: true,
          name: "my-linear",
          tools: [
            { name: "list_issues", call_name: "my-linear__list_issues", description: "List issues" },
            { name: "create_issue", call_name: "my-linear__create_issue", description: "Create issue" },
          ],
        });
      }
      if (url === `/api/v1/mcp/servers/${SERVER_ID}` && init?.method === "PATCH") {
        return Response.json({ server: { ...server, enabled: false } });
      }
      if (url === `/api/v1/mcp/servers/${SERVER_ID}` && init?.method === "DELETE") {
        return Response.json({ ok: true });
      }
      throw new Error(`Unexpected fetch: ${init?.method ?? "GET"} ${url}`);
    });

    render(<ConnectionsPage />);

    expect(await screen.findByText("my-linear")).toBeTruthy();
    expect(screen.getByText("https://mcp.linear.app/mcp")).toBeTruthy();

    // Probe server and display discovered tool count
    fireEvent.click(screen.getByRole("button", { name: "Test" }));
    expect(await screen.findByText(/2 tools/)).toBeTruthy();

    // Toggle enabled off
    fireEvent.click(screen.getByRole("switch", { name: "Enable my-linear" }));
    expect(await screen.findByText("Disabled")).toBeTruthy();

    // Delete server
    fireEvent.click(screen.getByRole("button", { name: "Delete my-linear" }));
    fireEvent.click(await screen.findByRole("button", { name: "Delete" }));
    await waitFor(() => expect(screen.queryByText("my-linear")).toBeNull());
  });

  it("shows custom integrations above organization integrations only when custom servers exist", async () => {
    const server = {
      id: SERVER_ID,
      name: "my-linear",
      url: "https://mcp.linear.app/mcp",
      enabled: true,
      oauth: false,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
      headers: [],
    };
    const orgShared = {
      integration: "corp-jira",
      kind: "mcp",
      label: "Corp Jira",
      mode: "per_user_oauth",
      auth_method: "oauth_dcr",
      allow_member_auth: false,
      required: false,
      required_teams: [],
      status: "not_connected",
      ceiling: "read",
      tool_count: 5,
      oauth_configured: true,
    } as MemberConnection & { allow_member_auth: boolean };

    fetchMock.mockImplementation(async (url: string) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 0, connections: [orgShared] });
      }
      if (url === "/api/v1/mcp/servers") {
        return Response.json({ servers: [server] });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    });

    render(<ConnectionsPage />);

    expect(await screen.findByText("my-linear")).toBeTruthy();
    expect(await screen.findByText("Corp Jira")).toBeTruthy();
    const headings = screen.getAllByRole("heading").map((heading) => heading.textContent);
    expect(headings.indexOf("Custom integrations")).toBeGreaterThanOrEqual(0);
    expect(headings.indexOf("Custom integrations")).toBeLessThan(headings.indexOf("Shared by your organization"));
  });

  it("auto-detects OAuth and falls back to token input on 401 when adding a custom integration", async () => {
    const createdBearer = {
      id: "00000000-0000-4000-8000-000000000902",
      name: "personal-mcp",
      url: "https://mcp.example.com/mcp",
      enabled: true,
      oauth: false,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
      headers: [{ name: "Authorization", masked: "Bearer ••••••••" }],
    };
    const createdOAuth = {
      id: "00000000-0000-4000-8000-000000000903",
      name: "oauth-mcp",
      url: "https://oauth.example.com/mcp",
      enabled: true,
      oauth: true,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
      headers: [],
    };

    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 0, connections: [] });
      }
      if (url === "/api/v1/mcp/servers" && (!init?.method || init.method === "GET")) {
        return Response.json({ servers: [] });
      }
      if (url === "/api/v1/mcp/oauth/start" && init?.method === "POST") {
        const body = JSON.parse(String(init.body));
        if (body.url === "https://oauth.example.com/mcp") {
          return Response.json({ authorizationUrl: "https://auth.example.com/authorize?state=abc" });
        }
        return Response.json({ authorizationUrl: null });
      }
      if (url === "/api/v1/mcp/probe" && init?.method === "POST") {
        return Response.json({ ok: false, error: "HTTP 401 Unauthorized" });
      }
      if (url === "/api/v1/mcp/servers" && init?.method === "POST") {
        const body = JSON.parse(String(init.body));
        expect(body).toEqual({
          name: "personal-mcp",
          url: "https://mcp.example.com/mcp",
          headers: { Authorization: "Bearer secret-token-123" },
        });
        return Response.json({
          server: createdBearer,
          probe: { ok: true, name: "personal-mcp", tools: [{ name: "ping", call_name: "ping", description: "" }] },
        });
      }
      if (url === "/api/v1/mcp/oauth/complete" && init?.method === "POST") {
        const body = JSON.parse(String(init.body));
        expect(body).toEqual({ completion: "one-time-code-xyz123456" });
        return Response.json({
          server: createdOAuth,
          probe: { ok: true, name: "oauth-mcp", tools: [{ name: "search", call_name: "search", description: "" }] },
        });
      }
      throw new Error(`Unexpected fetch: ${init?.method ?? "GET"} ${url}`);
    });

    render(<ConnectionsPage />);
    await screen.findByText("No connections yet");

    // 1. Auto-detect 401 -> reveals token input automatically without making user choose auth mode upfront
    fireEvent.click(screen.getByRole("button", { name: "Add custom integration" }));
    fireEvent.change(screen.getByLabelText(/Integration URL/i), { target: { value: "https://mcp.example.com/mcp" } });
    fireEvent.click(screen.getByRole("button", { name: "Connect" }));

    expect(await screen.findByText(/requires credentials/i)).toBeTruthy();
    fireEvent.change(screen.getByLabelText(/API key or token/i), { target: { value: "secret-token-123" } });
    fireEvent.change(screen.getByLabelText(/^Name/i), { target: { value: "personal-mcp" } });
    fireEvent.click(screen.getByRole("button", { name: "Connect" }));

    expect(await screen.findByText("personal-mcp")).toBeTruthy();
    expect(screen.getByText(/1 tool/)).toBeTruthy();

    // 2. Auto-detect OAuth in 1 click from URL alone
    fireEvent.click(screen.getByRole("button", { name: "Add custom integration" }));
    fireEvent.change(screen.getByLabelText(/Integration URL/i), { target: { value: "https://oauth.example.com/mcp" } });
    fireEvent.click(screen.getByRole("button", { name: "Connect" }));

    expect(await screen.findByText("Finish signing in")).toBeTruthy();
    expect(openExternalMock).toHaveBeenCalledWith("https://auth.example.com/authorize?state=abc", { link: true });
    fireEvent.change(screen.getByLabelText(/One-time code/i), { target: { value: "one-time-code-xyz123456" } });
    fireEvent.click(screen.getByRole("button", { name: "Finish connecting" }));

    expect(await screen.findByText("oauth-mcp")).toBeTruthy();
  });

  it("marks the list container data-scrollable and never offers Token on OAuth-only integrations", async () => {
    const googlePending: MemberConnection = {
      integration: "google",
      kind: "google-workspace",
      label: "Google Workspace",
      mode: "per_user_oauth",
      auth_method: "oauth_static",
      required: true,
      required_teams: ["leadership"],
      status: "not_connected",
      ceiling: "write",
      tool_count: 10,
      oauth_configured: false,
    };
    const stripeOAuth: MemberConnection = {
      integration: "stripe",
      kind: "stripe",
      label: "Stripe",
      mode: "per_user_oauth",
      auth_method: "oauth_dcr",
      required: true,
      required_teams: ["leadership"],
      status: "not_connected",
      ceiling: "write",
      tool_count: 8,
      oauth_configured: true,
    };
    const gitlabToken: MemberConnection = {
      integration: "gitlab",
      kind: "gitlab",
      label: "GitLab",
      mode: "per_user_oauth",
      auth_method: "personal_token",
      required: false,
      status: "not_connected",
      ceiling: "write",
      tool_count: 12,
      oauth_configured: false,
    };

    fetchMock.mockImplementation(async (url: string) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 2, connections: [googlePending, stripeOAuth, gitlabToken] });
      }
      if (url === "/api/v1/mcp/servers") {
        return Response.json({ servers: [] });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    });

    const { container } = render(<ConnectionsPage />);
    expect(await screen.findByText("Google Workspace")).toBeTruthy();
    expect(screen.getByText("Waiting for admin setup")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Connect" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Add token" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Token" })).toBeNull();
    expect(screen.queryByRole("searchbox")).toBeNull();
    expect(screen.queryByText(/Connect your accounts so assistants/i)).toBeNull();
    expect(screen.queryByText(/MCP/i)).toBeNull();
    expect(container.querySelector("[data-scrollable]")).toBeTruthy();
  });

  it("opens member connection OAuth in the browser without a handoff code", async () => {
    const stripe = {
      integration: "stripe",
      kind: "stripe",
      label: "Stripe",
      mode: "per_user_oauth",
      auth_method: "oauth_dcr",
      required: false,
      status: "not_connected",
      ceiling: "write",
      tool_count: 8,
      oauth_configured: true,
    } as MemberConnection;
    const authorizeUrl = "https://auth.example.com/authorize?state=abc";
    const browserStartUrl = "https://guild.example.com/oauth/mcp/start?token=handoff";
    const userCode = "ABCD-EFGH";

    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 0, connections: [stripe] });
      }
      if (url === "/api/v1/mcp/servers") {
        return Response.json({ servers: [] });
      }
      if (url === "/api/v1/connections/stripe/oauth/start" && init?.method === "POST") {
        return Response.json({ authorize_url: authorizeUrl, browser_start_url: browserStartUrl, user_code: userCode });
      }
      throw new Error(`Unexpected fetch: ${init?.method ?? "GET"} ${url}`);
    });

    render(<ConnectionsPage />);

    const button = await screen.findByRole("button", { name: "Connect" });
    fireEvent.click(button);

    await waitFor(() => expect(openExternalMock).toHaveBeenCalledWith(authorizeUrl, { link: true }));
    expect(screen.queryByText(userCode)).toBeNull();
    expect((button as HTMLButtonElement).disabled).toBe(false);
  });

  it("falls back to authorize_url when an older server has no browser handoff", async () => {
    const stripe = {
      integration: "stripe",
      kind: "stripe",
      label: "Stripe",
      mode: "per_user_oauth",
      auth_method: "oauth_dcr",
      required: false,
      status: "not_connected",
      ceiling: "write",
      tool_count: 8,
      oauth_configured: true,
    } as MemberConnection;
    const authorizeUrl = "https://auth.example.com/authorize?state=legacy";

    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 0, connections: [stripe] });
      }
      if (url === "/api/v1/mcp/servers") {
        return Response.json({ servers: [] });
      }
      if (url === "/api/v1/connections/stripe/oauth/start" && init?.method === "POST") {
        return Response.json({ authorize_url: authorizeUrl });
      }
      throw new Error(`Unexpected fetch: ${init?.method ?? "GET"} ${url}`);
    });

    render(<ConnectionsPage />);

    fireEvent.click(await screen.findByRole("button", { name: "Connect" }));

    await waitFor(() => expect(openExternalMock).toHaveBeenCalledWith(authorizeUrl, { link: true }));
    expect(screen.queryByText("Finish connecting Stripe")).toBeNull();
  });

  it("shows OnboardingConnectionsDialog only once and only after onboarding suppression clears", () => {
    const requiredStripe: MemberConnection = {
      integration: "stripe",
      kind: "stripe",
      label: "Stripe",
      mode: "per_user_oauth",
      auth_method: "oauth_dcr",
      required: true,
      required_teams: ["engineering"],
      status: "not_connected",
      ceiling: "write",
      tool_count: 8,
      oauth_configured: true,
    };
    applyMemberConnections(1, [requiredStripe]);

    const onOpenConnections = vi.fn();

    // 1. While onboarding (or another overlay) is active, suppress=true keeps dialog hidden
    //    and MUST NOT consume the one-time localStorage flag.
    const { rerender, unmount } = render(
      <OnboardingConnectionsDialog
        accountKey="alice@example.com"
        onOpenConnections={onOpenConnections}
        suppress={true}
      />,
    );
    expect(screen.queryByText("Connect your team integrations")).toBeNull();
    expect(localStorage.getItem("guild.onboarding.connections.dismissed:alice@example.com")).toBeNull();

    // 2. Once onboarding closes (suppress flips to false), the dialog appears once.
    rerender(
      <OnboardingConnectionsDialog
        accountKey="alice@example.com"
        onOpenConnections={onOpenConnections}
        suppress={false}
      />,
    );
    expect(screen.getByText("Connect your team integrations")).toBeTruthy();
    expect(screen.getByText("Stripe")).toBeTruthy();
    expect(localStorage.getItem("guild.onboarding.connections.dismissed:alice@example.com")).toBe("1");

    // 3. Dismissing closes the dialog and remounting (new reload/session) never shows it again.
    fireEvent.click(screen.getByRole("button", { name: "Remind me later" }));
    expect(screen.queryByText("Connect your team integrations")).toBeNull();
    unmount();

    render(
      <OnboardingConnectionsDialog
        accountKey="alice@example.com"
        onOpenConnections={onOpenConnections}
        suppress={false}
      />,
    );
    expect(screen.queryByText("Connect your team integrations")).toBeNull();
  });

  it("hides Reconnect for connected OAuth integrations, opens URL-backed details dialog, and syncs live store pushes", async () => {
    const gmailConnected: MemberConnection = {
      integration: "gmail",
      kind: "gmail",
      label: "Gmail",
      mode: "per_user_oauth",
      auth_method: "oauth_static",
      description: "Read and send email",
      required: false,
      status: "connected",
      account_label: "alice@example.com",
      ceiling: "write",
      tool_count: 2,
      oauth_configured: true,
    };
    let detailVersion = 1;

    fetchMock.mockImplementation(async (url: string) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 0, connections: [gmailConnected] });
      }
      if (url === "/api/v1/connections/gmail") {
        const tools =
          detailVersion === 1
            ? [
                { name: "list_messages", description: "List messages in inbox", class: "read" },
                { name: "send_message", description: "Send an email", class: "write", always_ask: true },
              ]
            : [{ name: "list_messages", description: "List messages in inbox", class: "read" }];
        return Response.json({
          ...gmailConnected,
          tool_count: tools.length,
          connection_source: "personal",
          tools,
        });
      }
      if (url === "/api/v1/mcp/servers") {
        return Response.json({ servers: [] });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    });

    const onSelectDetail = vi.fn();
    const { rerender } = render(<ConnectionsPage selectedDetail={null} onSelectDetail={onSelectDetail} />);
    expect(await screen.findByText("Gmail")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Reconnect" })).toBeNull();
    expect(screen.getByRole("button", { name: /Disconnect/i })).toBeTruthy();

    const toolsButton = screen.getByRole("button", { name: "2 tools" });
    expect(toolsButton.className).toContain("hover:underline");
    fireEvent.click(toolsButton);
    expect(onSelectDetail).toHaveBeenCalledWith({ kind: "integration", id: "gmail" });

    rerender(<ConnectionsPage selectedDetail={{ kind: "integration", id: "gmail" }} onSelectDetail={onSelectDetail} />);
    expect(await screen.findByText("list_messages")).toBeTruthy();
    const desc = screen.getByText("List messages in inbox");
    expect(desc.className).toContain("[overflow-wrap:anywhere]");
    expect(desc.closest("[data-scrollable]")?.className).toContain("overflow-x-hidden");
    expect(screen.getByText("send_message")).toBeTruthy();
    expect(screen.getByText("Approval required")).toBeTruthy();

    // Live server push updates both status and re-fetches updated tool curation.
    detailVersion = 2;
    applyMemberConnections(0, [{ ...gmailConnected, status: "not_connected", tool_count: 1 }]);
    await waitFor(() => expect(screen.queryByText("send_message")).toBeNull());
    expect(screen.getByText("list_messages")).toBeTruthy();
  });

  it("hides the ceiling label when a connection has an empty ceiling", async () => {
    const noCeilingConn = {
      integration: "noceil",
      kind: "custom",
      label: "No Ceiling Integration",
      mode: "shared" as const,
      auth_method: "shared" as const,
      required: false,
      status: "org_managed" as const,
      ceiling: "" as const,
      tool_count: 1,
      connection_name: "default",
      connection_label: "Default",
      connection_source: "shared:default",
      oauth_configured: true,
    };

    fetchMock.mockImplementation(async (url: string) => {
      if (url === "/api/v1/connections") {
        return Response.json({ required_missing_count: 0, connections: [noCeilingConn] });
      }
      if (url === "/api/v1/connections/noceil?scope=shared%3Adefault") {
        return Response.json({
          ...noCeilingConn,
          tools: [{ name: "list_items", description: "List items", class: "read" }],
        });
      }
      if (url === "/api/v1/mcp/servers") {
        return Response.json({ servers: [] });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    });

    const onSelectDetail = vi.fn();
    const { rerender } = render(<ConnectionsPage selectedDetail={null} onSelectDetail={onSelectDetail} />);
    expect(await screen.findByText("No Ceiling Integration")).toBeTruthy();
    expect(screen.queryByText(/No ceiling/)).toBeNull();

    rerender(
      <ConnectionsPage
        selectedDetail={{ kind: "integration", id: "noceil", scope: "shared:default" }}
        onSelectDetail={onSelectDetail}
      />,
    );
    expect(await screen.findByText("list_items")).toBeTruthy();
    expect(screen.queryByText("Access level")).toBeNull();
    expect(screen.queryByText(/No ceiling/)).toBeNull();
  });

  it("renders personal and multiple shared connections of the same integration in separate sections with isolated detail scopes", async () => {
    const personalHubspot = {
      integration: "hubspot",
      kind: "hubspot",
      label: "HubSpot",
      mode: "per_user_oauth" as const,
      auth_method: "oauth_static" as const,
      required: false,
      status: "expired" as const,
      last_error: "MCP endpoint returned HTTP 401",
      ceiling: "write",
      tool_count: 0,
      connection_source: "personal",
      oauth_configured: true,
    };
    const sharedDefault = {
      integration: "hubspot",
      kind: "hubspot",
      label: "HubSpot",
      mode: "shared" as const,
      auth_method: "shared" as const,
      required: false,
      status: "org_managed" as const,
      ceiling: "read",
      tool_count: 3,
      connection_name: "default",
      connection_label: "Leadership fallback",
      connection_source: "shared:default",
      oauth_configured: true,
    };
    const sharedExtended = {
      integration: "hubspot",
      kind: "hubspot",
      label: "HubSpot",
      mode: "shared" as const,
      auth_method: "shared" as const,
      required: false,
      status: "org_managed" as const,
      ceiling: "write",
      tool_count: 5,
      connection_name: "extended",
      connection_label: "Extended",
      connection_source: "shared:extended",
      oauth_configured: true,
    };

    fetchMock.mockImplementation(async (url: string) => {
      if (url === "/api/v1/connections") {
        return Response.json({
          required_missing_count: 0,
          connections: [personalHubspot, sharedExtended, sharedDefault],
        });
      }
      if (url === "/api/v1/connections/hubspot?scope=shared%3Adefault") {
        return Response.json({
          ...sharedDefault,
          tools: [{ name: "default_tool", description: "Default shared tool", class: "read" }],
        });
      }
      if (url === "/api/v1/connections/hubspot?scope=shared%3Aextended") {
        return Response.json({
          ...sharedExtended,
          tools: [{ name: "extended_tool", description: "Extended shared tool", class: "write" }],
        });
      }
      if (url === "/api/v1/mcp/servers") {
        return Response.json({ servers: [] });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    });

    const onSelectDetail = vi.fn();
    const { rerender } = render(<ConnectionsPage selectedDetail={null} onSelectDetail={onSelectDetail} />);
    expect(await screen.findByText("MCP endpoint returned HTTP 401")).toBeTruthy();
    expect(screen.getByText("Leadership fallback")).toBeTruthy();
    expect(screen.getByText("Extended")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "3 tools" }));
    expect(onSelectDetail).toHaveBeenCalledWith({
      kind: "integration",
      id: "hubspot",
      scope: "shared:default",
    });

    fireEvent.click(screen.getByRole("button", { name: "5 tools" }));
    expect(onSelectDetail).toHaveBeenCalledWith({
      kind: "integration",
      id: "hubspot",
      scope: "shared:extended",
    });

    rerender(
      <ConnectionsPage
        selectedDetail={{ kind: "integration", id: "hubspot", scope: "shared:extended" }}
        onSelectDetail={onSelectDetail}
      />,
    );
    expect(await screen.findByText("extended_tool")).toBeTruthy();
    expect(screen.queryByText("Personal OAuth")).toBeNull();
  });
});
