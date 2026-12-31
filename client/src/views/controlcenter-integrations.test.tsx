// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { AdminIntegrationRow } from "@guild/wire/rest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { IntegrationsSection } from "./org/integrations/IntegrationsSection";
import {
  applyAdminCompliance,
  applyAdminIntegrations,
  resetAdminCompliance,
  resetAdminIntegrations,
} from "./org/integrations/integrations-store";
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
    if (url.includes("/audit")) {
      return jsonResponse({ events: [] });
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
    resetAdminCompliance();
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
    resetAdminCompliance();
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

    // Save connection stays disabled while clean and Revert is hidden
    const saveBtn = screen.getByRole("button", { name: "Save connection" }) as HTMLButtonElement;
    expect(saveBtn.disabled).toBe(true);
    expect(screen.queryByRole("button", { name: "Revert" })).toBeNull();

    // Editing a field marks the row dirty and shows Revert
    const labelInput = screen.getByDisplayValue("Primary Tier") as HTMLInputElement;
    fireEvent.change(labelInput, { target: { value: "Primary Tier Edited" } });
    expect(saveBtn.disabled).toBe(false);
    const revertBtn = screen.getByRole("button", { name: "Revert" });
    fireEvent.click(revertBtn);
    expect(labelInput.value).toBe("Primary Tier");
    expect(saveBtn.disabled).toBe(true);
    expect(screen.queryByRole("button", { name: "Revert" })).toBeNull();

    // Re-edit and save
    fireEvent.change(labelInput, { target: { value: "Primary Tier Updated" } });
    expect(saveBtn.disabled).toBe(false);
    fireEvent.click(saveBtn);

    await waitFor(() => {
      const putCall = fetchSpy.mock.calls.find(
        ([url, init]) =>
          String(url).includes("/api/v1/gateway/integrations/docs/connections/primary") && init?.method === "PUT",
      );
      expect(putCall).toBeTruthy();
      const body = JSON.parse(String(putCall?.[1]?.body));
      expect(body.ceiling).toBe("");
      expect(body.label).toBe("Primary Tier Updated");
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

  it("renders Adoption compliance live from admin_compliance WS frames, updates without HTTP polling, and copies the canonical /connections/<slug> URL", async () => {
    const fetchSpy = mockGatewayFetch();
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
    });

    const initialCompliancePayload = {
      active_days: 14,
      total_required_active: 14,
      connected_required_active: 12,
      total_required_all: 16,
      connected_required_all: 13,
      active_members_needing: 2,
      all_members_needing: 3,
      integrations: [
        {
          slug: "hubspot-personal",
          label: "HubSpot · Personal",
          kind: "hubspot",
          required_teams: ["Sales"],
          required_active_total: 14,
          required_active_connected: 12,
          required_active_expired: 1,
          required_active_missing: 1,
          required_all_total: 16,
          required_all_connected: 13,
          required_all_expired: 1,
          required_all_missing: 2,
        },
      ],
      members: [],
      adoptions: {
        "hubspot-personal": {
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
        },
      },
    };

    render(<IntegrationsSection detail="hubspot-personal/adoption" onDetailChange={() => {}} />);

    const frame = parseServerFrame(
      JSON.stringify({
        type: "admin_compliance",
        compliance: initialCompliancePayload,
      }),
    );
    expect(frame).not.toBeNull();
    if (!frame) throw new Error("expected admin_compliance frame");
    expect(frame.type).toBe("admin_compliance");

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
      routeMessage(frame, {
        onAdminCompliance: applyAdminCompliance,
        onThreadList: () => {},
        onChatStatus: () => {},
        onFrame: () => {},
        onSync: () => {},
      });
    });

    await waitFor(() => {
      expect(screen.getByText("Required · Active users")).toBeTruthy();
      expect(screen.getByText("86%")).toBeTruthy();
      expect(screen.getByText("Marcus Cole")).toBeTruthy();
      expect(screen.getByText(/Not connected or expired/)).toBeTruthy();
    });

    // Must not issue HTTP GET to /compliance or /adoption
    const fetchedUrls = fetchSpy.mock.calls.map(([arg]) =>
      typeof arg === "string" ? arg : arg instanceof URL ? arg.toString() : arg.url,
    );
    expect(fetchedUrls.some((u) => u.includes("/compliance") || u.includes("/adoption"))).toBe(false);

    // Clicking "Copy connect link" copies the canonical /connections/<slug> route
    fireEvent.click(screen.getByRole("button", { name: /Copy connect link/i }));
    await waitFor(() => {
      expect(writeText).toHaveBeenCalledTimes(1);
      expect(String(writeText.mock.calls[0]?.[0])).toMatch(/\/connections\/hubspot-personal$/);
    });

    // Push a live WS update when Marcus connects — UI updates without HTTP refetch
    act(() => {
      applyAdminCompliance({
        ...initialCompliancePayload,
        connected_required_active: 13,
        adoptions: {
          "hubspot-personal": {
            ...initialCompliancePayload.adoptions["hubspot-personal"],
            required_active_connected: 13,
            required_active_missing: 0,
            members: [
              {
                ...initialCompliancePayload.adoptions["hubspot-personal"].members[0],
                status: "connected",
              },
            ],
          },
        },
      });
    });

    await waitFor(() => {
      expect(screen.getByText("93%")).toBeTruthy();
      expect(screen.queryByRole("button", { name: /Copy connect link/i })).toBeNull();
      expect(screen.getAllByText("Healthy").length).toBeGreaterThanOrEqual(2);
    });
  });

  it("keeps the Raw audit log sub-view in URL state under <slug>/audit", async () => {
    mockGatewayFetch((url) => {
      if (url.includes("/integrations/docs/audit")) {
        return jsonResponse({
          events: [
            {
              id: "ev-1",
              created_at: "2026-01-01T12:00:00Z",
              user_email: "alice@example.com",
              integration_name: "docs",
              connection_name: "primary",
              tool_name: "list_items",
              via: "actor_mcp",
              outcome: "ok",
              latency_ms: 42,
              error_text: "",
            },
          ],
        });
      }
      return null;
    });

    const onDetailChange = vi.fn();
    const { rerender } = render(<IntegrationsSection detail="docs/usage" onDetailChange={onDetailChange} />);

    act(() => {
      applyAdminIntegrations([sampleAdminIntegration({ name: "docs" })]);
    });

    fireEvent.click(screen.getByRole("button", { name: /Raw audit log/i }));
    expect(onDetailChange).toHaveBeenCalledWith("docs/audit");

    // Deep link or reload directly at docs/audit renders the raw audit table and keeps Usage tab selected.
    rerender(<IntegrationsSection detail="docs/audit" onDetailChange={onDetailChange} />);
    await waitFor(() => {
      expect(screen.getByText("list_items")).toBeTruthy();
      expect(screen.getByText("alice@example.com")).toBeTruthy();
    });
    expect(screen.getByRole("tab", { name: "Usage" }).getAttribute("aria-selected")).toBe("true");

    fireEvent.click(screen.getByRole("button", { name: "Analytics" }));
    expect(onDetailChange).toHaveBeenCalledWith("docs/usage");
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

  it("preserves collision-safe unique slugs when switching installation tracks and rejects duplicate slugs on submit", async () => {
    const fetchSpy = mockGatewayFetch((url) => {
      if (url.includes("/api/v1/gateway/catalog")) {
        return jsonResponse({
          entries: [
            {
              key: "hubspot",
              name: "HubSpot",
              short_description: "CRM",
              category: "CRM",
              runtime: "remote",
              default_mode: "per_user_oauth",
              allow_member_auth: true,
              fixed_url: "https://mcp.hubspot.com",
              source: "catalog",
            },
          ],
        });
      }
      return null;
    });

    render(<IntegrationsSection detail="new/hubspot:shared" onDetailChange={() => {}} />);

    act(() => {
      applyAdminIntegrations([
        sampleAdminIntegration({ name: "hubspot-shared", kind: "hubspot", label: "HubSpot · Shared" }),
      ]);
    });

    await waitFor(() => {
      expect((screen.getByLabelText("Slug") as HTMLInputElement).value).toBe("hubspot-shared-2");
    });

    // Clicking the already-selected Shared model button must keep a collision-safe slug, never reverting to hubspot-shared.
    fireEvent.click(screen.getByRole("button", { name: /Shared integration/i }));
    expect((screen.getByLabelText("Slug") as HTMLInputElement).value).toBe("hubspot-shared-2");

    // Switching to Personal and back to Shared still picks a collision-safe slug.
    fireEvent.click(screen.getByRole("button", { name: /Personal integration/i }));
    expect((screen.getByLabelText("Slug") as HTMLInputElement).value).toBe("hubspot-personal");
    fireEvent.click(screen.getByRole("button", { name: /Shared integration/i }));
    expect((screen.getByLabelText("Slug") as HTMLInputElement).value).toBe("hubspot-shared-2");

    // Manually entering an existing slug must block submission rather than overwriting the existing integration.
    fireEvent.change(screen.getByLabelText("Slug"), { target: { value: "hubspot-shared" } });
    fireEvent.click(screen.getByRole("button", { name: "Install & save" }));

    await new Promise((r) => setTimeout(r, 30));
    const putCalls = fetchSpy.mock.calls.filter(([, init]) => init?.method === "PUT");
    expect(putCalls.length).toBe(0);
  });

  it("refreshes the audit table when Refresh is clicked in audit view and ignores stale period analytics responses", async () => {
    let auditFetchCount = 0;
    let resolve7d: ((res: Response) => void) | null = null;
    let resolve90d: ((res: Response) => void) | null = null;

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes("/api/v1/gateway/catalog")) return jsonResponse({ entries: [] });
      if (url.includes("/api/v1/admin/teams") || url.includes("/api/v1/org/teams")) return jsonResponse({ teams: [] });
      if (url.includes("/probe")) return jsonResponse({ ok: true, fresh: true, tools: [] });
      if (url.includes("/integrations/docs/audit")) {
        auditFetchCount += 1;
        return jsonResponse({
          events: [
            {
              id: `ev-${auditFetchCount}`,
              created_at: "2026-01-01T12:00:00Z",
              user_email: "alice@example.com",
              integration_name: "docs",
              connection_name: "primary",
              tool_name: auditFetchCount === 1 ? "first_tool" : "refreshed_tool",
              via: "actor_mcp",
              outcome: "ok",
              latency_ms: 12,
              error_text: "",
            },
          ],
        });
      }
      if (url.includes("/integrations/docs/usage?days=7")) {
        return await new Promise<Response>((resolve) => {
          resolve7d = resolve;
        });
      }
      if (url.includes("/integrations/docs/usage?days=90")) {
        return await new Promise<Response>((resolve) => {
          resolve90d = resolve;
        });
      }
      if (url.includes("/integrations/docs/usage")) {
        return jsonResponse(emptyUsageResponse("docs"));
      }
      throw new Error(`unexpected fetch: ${url}`);
    });

    const { rerender } = render(<IntegrationsSection detail="docs/audit" onDetailChange={() => {}} />);
    act(() => {
      applyAdminIntegrations([sampleAdminIntegration({ name: "docs" })]);
    });

    await waitFor(() => {
      expect(screen.getByText("first_tool")).toBeTruthy();
    });

    // Clicking Refresh while in Raw audit log view must re-fetch audit events.
    fireEvent.click(screen.getByRole("button", { name: /Refresh/i }));
    await waitFor(() => {
      expect(screen.getByText("refreshed_tool")).toBeTruthy();
      expect(auditFetchCount).toBe(2);
    });

    // Switch to Analytics view, select 7 days then 90 days, resolve 90d first and 7d last — 90d must win!
    rerender(<IntegrationsSection detail="docs/usage" onDetailChange={() => {}} />);
    fireEvent.click(screen.getByRole("button", { name: "7 days" }));
    fireEvent.click(screen.getByRole("button", { name: "90 days" }));

    await waitFor(() => {
      expect(resolve7d).not.toBeNull();
      expect(resolve90d).not.toBeNull();
    });

    act(() => {
      resolve90d?.(
        jsonResponse({
          integration: "docs",
          days: 90,
          totals: { calls: 900, errors: 0, p50_ms: 50, p95_ms: 100, people: 3 },
          by_day: [],
          by_tool: [{ tool: "ninety_day_tool", calls: 900, errors: 0, p95_ms: 100 }],
          by_person: [],
          recent_failures: [],
        }),
      );
    });
    await waitFor(() => {
      expect(screen.getByText("ninety_day_tool")).toBeTruthy();
    });

    // Stale 7d response arrives late — must NOT overwrite 90d data.
    act(() => {
      resolve7d?.(
        jsonResponse({
          integration: "docs",
          days: 7,
          totals: { calls: 7, errors: 0, p50_ms: 10, p95_ms: 20, people: 1 },
          by_day: [],
          by_tool: [{ tool: "stale_seven_day_tool", calls: 7, errors: 0, p95_ms: 20 }],
          by_person: [],
          recent_failures: [],
        }),
      );
    });
    await new Promise((r) => setTimeout(r, 30));
    expect(screen.getByText("ninety_day_tool")).toBeTruthy();
    expect(screen.queryByText("stale_seven_day_tool")).toBeNull();
  });
});
