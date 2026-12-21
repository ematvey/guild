// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { AdminIntegrationRow } from "@guild/wire/rest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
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

describe("Control Center Integrations live WebSocket push", () => {
  afterEach(() => {
    resetAdminIntegrations();
    vi.restoreAllMocks();
  });

  it("parses and routes admin_integrations frames and updates shared-connection and probe state live without HTTP reloads", () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes("/api/v1/gateway/catalog")) {
        return new Response(JSON.stringify({ entries: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.includes("/api/v1/org/teams")) {
        return new Response(JSON.stringify({ teams: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected HTTP fetch on mount: ${url}`);
    });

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
    expect(fetchedUrls.some((u) => u.includes("/api/v1/gateway/integrations"))).toBe(false);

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
    expect(fetchedAfter.some((u) => u.includes("/api/v1/gateway/integrations"))).toBe(false);
  });
});

describe("Control Center optional tool ceilings", () => {
  afterEach(() => {
    resetAdminIntegrations();
    vi.restoreAllMocks();
  });

  const mockReferenceData = () =>
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.includes("/api/v1/gateway/catalog")) {
        return new Response(JSON.stringify({ entries: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.includes("/api/v1/org/teams")) {
        return new Response(JSON.stringify({ teams: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (method === "PUT" && url.includes("/api/v1/gateway/integrations/")) {
        return new Response(JSON.stringify({ integration: sampleAdminIntegration() }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected HTTP fetch: ${method} ${url}`);
    });

  it("displays No ceiling in the integration overview when ceilings are empty", async () => {
    mockReferenceData();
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
    const fetchSpy = mockReferenceData();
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

  it("shows No ceiling on a shared connection and saves an empty ceiling", async () => {
    const fetchSpy = mockReferenceData();
    render(<IntegrationsSection detail="docs/connections" onDetailChange={() => {}} />);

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

    expect(screen.getAllByText("No ceiling").length).toBeGreaterThan(0);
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
});
