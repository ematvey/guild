// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { AdminIntegrationRow } from "@guild/wire/rest";
import { act, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { IntegrationsSection } from "../../../controlcenter/src/integrations/IntegrationsSection";
import {
  applyAdminIntegrations,
  resetAdminIntegrations,
} from "../../../controlcenter/src/integrations/integrations-store";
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
      allowed_roles: [],
      effective_roles: [],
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
    allowed_roles: [],
    effective_roles: [],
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
        role_prefix: "mcp:",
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
          allowed_roles: [],
          effective_roles: [],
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
          allowed_roles: [],
          effective_roles: [],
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
      applyAdminIntegrations([updated], "mcp:");
    });

    expect(screen.getByText("Shared: Secondary Tier")).toBeTruthy();
    expect(screen.getByText("upstream 503")).toBeTruthy();

    const fetchedAfter = fetchSpy.mock.calls.map(([arg]) =>
      typeof arg === "string" ? arg : arg instanceof URL ? arg.toString() : arg.url,
    );
    expect(fetchedAfter.some((u) => u.includes("/api/v1/gateway/integrations"))).toBe(false);
  });
});
