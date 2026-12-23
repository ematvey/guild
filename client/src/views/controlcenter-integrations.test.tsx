// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { AdminIntegrationRow } from "@guild/wire/rest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { IntegrationsSection } from "./org/integrations/IntegrationsSection";
import { applyAdminIntegrations, resetAdminIntegrations } from "./org/integrations/integrations-store";
import { routeMessage } from "../lib/socket-client";

const sampleAdminIntegration = (overrides: Partial<AdminIntegrationRow> = {}): AdminIntegrationRow => ({
  org_id: "018f0b7c-0000-7000-8000-000000000001",
  name: "docs",
  kind: "custom",
  label: "Docs MCP",
  mode: "shared",
  url: "https://mcp.example.com/docs",
  enabled: true,
  config: {},
  tool_curation: {},
  discovered_tools: [{ name: "list_items", description: "List docs", class: "read" }],
  shared_connections: [
    {
      name: "primary",
      label: "Primary Tier",
      priority: 200,
      enabled: true,
      ceiling: "read",
      audience_mode: "org",
      allowed_teams: [],
      allow_autonomous: true,
      tool_overrides: {},
      config: {},
      secret_keys: ["Authorization"],
      updated_at: "2026-01-01T00:00:00Z",
    },
  ],
  member_auth: {
    enabled: false,
    method: "oauth_dcr",
    ceiling: "write",
    audience_mode: "org",
    allowed_teams: [],
    oauth_config: {},
    required_teams: [],
    secret_keys: [],
  },
  allow_member_auth: false,
  last_probe_status: "ok",
  last_probed_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
  ...overrides,
});

const emptyUsageResponse = (slug: string) => ({
  integration: slug,
  days: 30,
  totals: { calls: 0, errors: 0, p50_ms: null, p95_ms: null, people: 0 },
  by_day: [],
  by_tool: [],
  by_person: [],
  recent_failures: [],
});

const jsonResponse = (body: unknown) =>
  new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });

function mockGatewayFetch(extra?: (url: string, method: string, init?: RequestInit) => Response | null) {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
    const method = init?.method ?? "GET";
    if (extra) {
      const custom = extra(url, method, init);
      if (custom) return custom;
    }
    if (url.includes("/api/v1/gateway/catalog")) {
      return jsonResponse({ entries: [] });
    }
    if (url.includes("/api/v1/admin/teams") || url.includes("/api/v1/org/teams")) {
      return jsonResponse({ teams: [] });
    }
    if (url.includes("/api/v1/gateway/usage-summary")) {
      return jsonResponse({
        days: 30,
        totals: { calls: 0, errors: 0, p50_ms: null, p95_ms: null, people: 0 },
        items: [],
      });
    }
    if (url.includes("/api/v1/gateway/compliance")) {
      return jsonResponse({
        active_days: 14,
        total_required_active: 0,
        connected_required_active: 0,
        total_required_all: 0,
        connected_required_all: 0,
        active_members_needing: 0,
        all_members_needing: 0,
        integrations: [],
        members: [],
      });
    }
    if (url.includes("/probe")) {
      return jsonResponse({ ok: true, fresh: true, tools: [] });
    }
    if (url.includes("/usage")) {
      return jsonResponse(emptyUsageResponse("docs"));
    }
    if (url.includes("/adoption")) {
      return jsonResponse({
        integration: "docs",
        label: "Docs MCP",
        active_days: 14,
        member_auth_enabled: true,
        required_active_total: 2,
        required_active_connected: 1,
        required_active_expired: 0,
        required_active_missing: 1,
        required_all_total: 3,
        required_all_connected: 1,
        required_all_expired: 0,
        required_all_missing: 2,
        optional_active_total: 0,
        optional_active_connected: 0,
        optional_all_total: 0,
        optional_all_connected: 0,
        teams: [],
        members: [],
      });
    }
    if (method === "PUT" && url.includes("/api/v1/gateway/integrations/")) {
      return jsonResponse({ integration: sampleAdminIntegration() });
    }
    throw new Error(`unexpected HTTP fetch: ${method} ${url}`);
  });
}

describe("Control Center Integrations live WebSocket push", () => {
  afterEach(() => {
    cleanup();
    resetAdminIntegrations();
    vi.restoreAllMocks();
  });

  it("parses and routes admin_integrations frames and updates shared-connection and probe state live without HTTP reloads", () => {
    const fetchSpy = mockGatewayFetch();

    const initial = sampleAdminIntegration();
    const frame = parseServerFrame(
      JSON.stringify({
        type: "admin_integrations",
        integrations: [initial],
      }),
    );
    expect(frame).not.toBeNull();
    if (!frame) throw new Error("expected admin_integrations frame");
    expect(frame.type).toBe("admin_integrations");

    render(<IntegrationsSection detail="docs/overview" onDetailChange={() => {}} />);

    // Mount must NOT issue HTTP GET to /api/v1/gateway/integrations.
    const fetchedUrls = fetchSpy.mock.calls.map(([arg]) =>
      typeof arg === "string" ? arg : arg instanceof URL ? arg.toString() : arg.url,
    );
    expect(fetchedUrls.some((u) => u.endsWith("/api/v1/gateway/integrations"))).toBe(false);

    // Deliver initial pushed WebSocket admin_integrations frame.
    act(() => {
      routeMessage(frame, {
        onAdminIntegrations: applyAdminIntegrations,
        onThreadList: () => {},
        onChatStatus: () => {},
        onFrame: () => {},
        onSync: () => {},
      });
    });
    expect(screen.getAllByText("Docs MCP").length).toBeGreaterThan(0);
    expect(screen.getByText("Shared: Primary Tier")).toBeTruthy();

    // Another admin updates shared connection priority, enabled state, and probe error.
    const updated = sampleAdminIntegration({
      shared_connections: [
        {
          name: "secondary",
          label: "Secondary Tier",
          priority: 200,
          enabled: true,
          ceiling: "write",
          audience_mode: "org",
          allowed_teams: [],
          allow_autonomous: false,
          tool_overrides: {},
          config: {},
          secret_keys: [],
          updated_at: "2026-01-01T00:01:00Z",
        },
        {
          name: "primary",
          label: "Primary Tier",
          priority: 100,
          enabled: false,
          ceiling: "read",
          audience_mode: "org",
          allowed_teams: [],
          allow_autonomous: true,
          tool_overrides: {},
          config: {},
          secret_keys: ["Authorization"],
          updated_at: "2026-01-01T00:01:00Z",
        },
      ],
      last_probe_status: "error",
      last_probe_error: "upstream 503",
    });

    act(() => {
      applyAdminIntegrations([updated]);
    });

    expect(screen.getByText("Shared: Secondary Tier")).toBeTruthy();
    expect(screen.getByText("upstream 503")).toBeTruthy();

    const fetchedAfter = fetchSpy.mock.calls.map(([arg]) =>
      typeof arg === "string" ? arg : arg instanceof URL ? arg.toString() : arg.url,
    );
    expect(fetchedAfter.some((u) => u.endsWith("/api/v1/gateway/integrations"))).toBe(false);
  });
});

describe("Control Center optional tool ceilings and locked Connection tab", () => {
  afterEach(() => {
    cleanup();
    resetAdminIntegrations();
    vi.restoreAllMocks();
  });

  it("displays No ceiling in the integration overview when ceilings are empty", async () => {
    mockGatewayFetch();
    render(<IntegrationsSection detail="docs/overview" onDetailChange={() => {}} />);

    const noCeiling = sampleAdminIntegration({
      allow_member_auth: true,
      shared_connections: [
        {
          name: "primary",
          label: "Primary Tier",
          priority: 200,
          enabled: true,
          ceiling: "",
          audience_mode: "org",
          allowed_teams: [],
          allow_autonomous: false,
          tool_overrides: {},
          config: {},
          secret_keys: [],
          updated_at: "2026-01-01T00:00:00Z",
        },
      ],
      member_auth: {
        enabled: true,
        method: "oauth_dcr",
        ceiling: "",
        audience_mode: "org",
        allowed_teams: [],
        oauth_config: {},
        required_teams: [],
        secret_keys: [],
      },
    });

    act(() => {
      applyAdminIntegrations([noCeiling]);
    });

    expect(screen.getAllByText("No ceiling").length).toBeGreaterThanOrEqual(2);
  });

  it("defaults new integrations to no ceiling and sends empty ceiling strings", async () => {
    const fetchSpy = mockGatewayFetch();
    render(<IntegrationsSection detail="new" onDetailChange={() => {}} />);

    fireEvent.change(screen.getByLabelText("Slug"), { target: { value: "custom-nocap" } });
    fireEvent.change(screen.getByLabelText("Upstream MCP URL"), {
      target: { value: "https://mcp.example.com/custom" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Install & save" }));

    await waitFor(() => {
      const putCall = fetchSpy.mock.calls.find(
        ([url, init]) => String(url).includes("/api/v1/gateway/integrations/custom-nocap") && init?.method === "PUT",
      );
      expect(putCall).toBeTruthy();
      const body = JSON.parse(String(putCall?.[1]?.body));
      expect(body.member_auth.ceiling).toBe("");
      expect(body.shared_connections[0].ceiling).toBe("");
    });
  });

  it("locks the Connection tab by default and allows saving a shared connection after Unlock to edit", async () => {
    const fetchSpy = mockGatewayFetch();
    render(<IntegrationsSection detail="docs/connection" onDetailChange={() => {}} />);

    act(() => {
      applyAdminIntegrations([
        sampleAdminIntegration({
          shared_connections: [
            {
              name: "primary",
              label: "Primary Tier",
              priority: 200,
              enabled: true,
              ceiling: "",
              audience_mode: "org",
              allowed_teams: [],
              allow_autonomous: false,
              tool_overrides: {},
              config: {},
              secret_keys: [],
              updated_at: "2026-01-01T00:00:00Z",
            },
          ],
        }),
      ]);
    });

    // Locked by default
    expect(screen.getByText("Low-level connection settings are locked")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Save connection" })).toBeNull();

    // Unlock to edit
    fireEvent.click(screen.getByRole("button", { name: /Unlock to edit/ }));
    fireEvent.click(screen.getByRole("button", { name: /Primary Tier/ }));
    fireEvent.click(screen.getByRole("button", { name: "Save connection" }));

    await waitFor(() => {
      const putCall = fetchSpy.mock.calls.find(
        ([url, init]) =>
          String(url).includes("/api/v1/gateway/integrations/docs/connections/primary") && init?.method === "PUT",
      );
      expect(putCall).toBeTruthy();
      const body = JSON.parse(String(putCall?.[1]?.body));
      expect(body.ceiling).toBe("");
    });
  });

  it("groups Personal and Shared instances under one service on the Proposal B index", async () => {
    mockGatewayFetch((url) => {
      if (url.includes("/api/v1/gateway/catalog")) {
        return jsonResponse({
          entries: [
            {
              key: "hubspot",
              name: "HubSpot",
              short_description: "CRM contacts and deals",
              category: "CRM",
              runtime: "remote",
              default_mode: "per_user_oauth",
              static_oauth_required: true,
              allow_member_auth: true,
              source: "catalog",
            },
          ],
        });
      }
      return null;
    });

    render(<IntegrationsSection detail={null} onDetailChange={() => {}} />);

    act(() => {
      applyAdminIntegrations([
        sampleAdminIntegration({
          name: "hubspot-personal",
          kind: "hubspot",
          label: "HubSpot · Personal",
          mode: "per_user_oauth",
          allow_member_auth: true,
          shared_connections: [],
          member_auth: {
            enabled: true,
            method: "oauth_static",
            ceiling: "write",
            audience_mode: "teams",
            allowed_teams: ["Sales"],
            oauth_config: {},
            required_teams: ["Sales"],
            secret_keys: [],
          },
        }),
        sampleAdminIntegration({
          name: "hubspot-shared",
          kind: "hubspot",
          label: "HubSpot · Shared",
          mode: "shared",
          allow_member_auth: true,
          shared_connections: [
            {
              name: "default",
              label: "Reporting",
              priority: 100,
              enabled: true,
              ceiling: "read",
              audience_mode: "teams",
              allowed_teams: ["Leadership"],
              allow_autonomous: true,
              tool_overrides: {},
              config: {},
              secret_keys: ["Authorization"],
              updated_at: "2026-01-01T00:00:00Z",
            },
          ],
          member_auth: {
            enabled: false,
            method: "oauth_static",
            ceiling: "",
            audience_mode: "org",
            allowed_teams: [],
            oauth_config: {},
            required_teams: [],
            secret_keys: [],
          },
        }),
      ]);
    });

    await waitFor(() => {
      expect(screen.getByText("Personal integration")).toBeTruthy();
      expect(screen.getByText("Shared integration")).toBeTruthy();
      expect(screen.getByText("HubSpot")).toBeTruthy();
      expect(screen.getByText("HubSpot · Personal")).toBeTruthy();
      expect(screen.getByText("HubSpot · Shared")).toBeTruthy();
      expect(screen.getByText(/2 integrations/)).toBeTruthy();
    });
  });

  it("renders Adoption compliance metrics surfacing active non-connecting required members", async () => {
    mockGatewayFetch((url) => {
      if (url.includes("/adoption")) {
        return jsonResponse({
          integration: "hubspot-personal",
          label: "HubSpot · Personal",
          active_days: 14,
          member_auth_enabled: true,
          required_active_total: 14,
          required_active_connected: 12,
          required_active_expired: 1,
          required_active_missing: 1,
          required_all_total: 16,
          required_all_connected: 13,
          required_all_expired: 1,
          required_all_missing: 2,
          optional_active_total: 8,
          optional_active_connected: 5,
          optional_all_total: 9,
          optional_all_connected: 5,
          teams: [
            {
              team: "Sales",
              required: true,
              active_total: 14,
              active_connected: 12,
              active_expired: 1,
              all_total: 16,
              all_connected: 13,
              all_expired: 1,
            },
          ],
          members: [
            {
              user_id: "u1",
              email: "marcus@example.com",
              display_name: "Marcus Cole",
              role: "member",
              teams: ["Sales"],
              required: true,
              required_teams: ["Sales"],
              status: "not_connected",
              last_active_at: new Date().toISOString(),
              is_active: true,
              calls_30d: 0,
              failed_calls_30d: 0,
            },
          ],
        });
      }
      return null;
    });

    render(<IntegrationsSection detail="hubspot-personal/adoption" onDetailChange={() => {}} />);

    act(() => {
      applyAdminIntegrations([
        sampleAdminIntegration({
          name: "hubspot-personal",
          kind: "hubspot",
          label: "HubSpot · Personal",
          mode: "per_user_oauth",
          allow_member_auth: true,
          shared_connections: [],
          member_auth: {
            enabled: true,
            method: "oauth_static",
            ceiling: "write",
            audience_mode: "teams",
            allowed_teams: ["Sales"],
            oauth_config: {},
            required_teams: ["Sales"],
            secret_keys: [],
          },
        }),
      ]);
    });

    await waitFor(() => {
      expect(screen.getByText("Required · Active users")).toBeTruthy();
      expect(screen.getByText("86%")).toBeTruthy();
      expect(screen.getByText("Marcus Cole")).toBeTruthy();
      expect(screen.getByText(/Not connected or expired/)).toBeTruthy();
    });
  });

  it("auto-refreshes stale tools when opening an enabled integration, skips disabled ones, and removes the Probe tools header button", async () => {
    const probeBodies: Array<{ url: string; body: unknown }> = [];
    mockGatewayFetch((url, method, init) => {
      if (method === "POST" && url.includes("/probe")) {
        probeBodies.push({
          url,
          body: init?.body ? JSON.parse(String(init.body)) : null,
        });
        return jsonResponse({ ok: true, fresh: true, tools: [] });
      }
      return null;
    });

    const { rerender } = render(<IntegrationsSection detail="docs/tools" onDetailChange={() => {}} />);

    act(() => {
      applyAdminIntegrations([
        sampleAdminIntegration({ name: "docs", enabled: true }),
        sampleAdminIntegration({ name: "disabled-mcp", label: "Disabled MCP", enabled: false }),
      ]);
    });

    await waitFor(() => {
      expect(probeBodies.length).toBe(1);
      expect(probeBodies[0]?.url).toContain("/integrations/docs/probe");
      expect(probeBodies[0]?.body).toEqual({ if_stale_seconds: 300 });
    });

    // The redundant "Probe tools" header button is gone; Tools tab keeps a quiet Refresh action.
    expect(screen.queryByRole("button", { name: /Probe tools/i })).toBeNull();
    expect(screen.getByRole("button", { name: /Refresh tool catalog now/i })).toBeTruthy();

    // Opening a disabled integration must not auto-refresh.
    rerender(<IntegrationsSection detail="disabled-mcp/tools" onDetailChange={() => {}} />);
    await new Promise((r) => setTimeout(r, 30));
    expect(probeBodies.length).toBe(1);

    // Connection tab still exposes Test connection even while locked.
    rerender(<IntegrationsSection detail="docs/connection" onDetailChange={() => {}} />);
    expect(screen.getByRole("button", { name: /Test connection/i })).toBeTruthy();
  });
});
