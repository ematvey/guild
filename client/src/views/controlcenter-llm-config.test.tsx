// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { AdminLLMModelRouteRow, AdminLLMProviderRow } from "@guild/wire/rest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LLMGatewaySection } from "../../../controlcenter/src/integrations/LLMGatewaySection";
import { applyAdminLLMConfig, resetAdminLLMConfig } from "../../../controlcenter/src/integrations/llm-config-store";
import { routeMessage } from "../lib/socket-client";

const sampleProvider = (overrides: Partial<AdminLLMProviderRow> = {}): AdminLLMProviderRow => ({
  id: "018f0b7c-0000-7000-8000-000000000095",
  org_id: "018f0b7c-0000-7000-8000-000000000001",
  provider: "openai",
  protocol: "openai",
  base_url: "https://api.example.com/v1",
  has_key: true,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
  ...overrides,
});

const sampleRoute = (overrides: Partial<AdminLLMModelRouteRow> = {}): AdminLLMModelRouteRow => ({
  org_id: "018f0b7c-0000-7000-8000-000000000001",
  model: "gpt-5",
  alias: "GPT-5",
  upstream_model: "gpt-5-2026",
  provider: "openai",
  enabled: true,
  context_window: 128000,
  price_per_mtok_in_usd: 2.5,
  price_per_mtok_out_usd: 10,
  monthly_spend_limit_usd: 100,
  reasoning: false,
  modalities: [],
  max_output_tokens: 4096,
  temperature: 0.5,
  ...overrides,
});

describe("Control Center LLM Gateway live WebSocket push", () => {
  afterEach(() => {
    resetAdminLLMConfig();
    vi.restoreAllMocks();
  });

  it("applies live admin_llm_config pushes without HTTP reloads and preserves remote updates when toggling a route", async () => {
    let capturedPutBody: Record<string, unknown> | null = null;
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (url.includes("/api/v1/admin/api-keys") && method === "GET") {
        return new Response(JSON.stringify({ keys: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.includes("/api/v1/gateway/llm/routes/gpt-5") && method === "PUT") {
        capturedPutBody = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        return new Response(JSON.stringify({ route: capturedPutBody }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected HTTP fetch: ${method} ${url}`);
    });

    const initialProvider = sampleProvider();
    const initialRoute = sampleRoute();
    const frame = parseServerFrame(
      JSON.stringify({
        type: "admin_llm_config",
        providers: [initialProvider],
        routes: [initialRoute],
      }),
    );
    expect(frame).not.toBeNull();
    if (!frame) throw new Error("expected admin_llm_config frame");
    expect(frame.type).toBe("admin_llm_config");

    render(<LLMGatewaySection />);

    // Mount must NOT issue HTTP GET to /api/v1/gateway/llm/providers or /api/v1/gateway/llm/routes.
    const mountUrls = fetchSpy.mock.calls.map(([arg]) =>
      typeof arg === "string" ? arg : arg instanceof URL ? arg.toString() : arg.url,
    );
    expect(mountUrls.some((u) => u.includes("/api/v1/gateway/llm/"))).toBe(false);

    // Deliver initial admin_llm_config frame via socket router.
    act(() => {
      routeMessage(frame, {
        onAdminLLMConfig: applyAdminLLMConfig,
        onThreadList: () => {},
        onChatStatus: () => {},
        onFrame: () => {},
        onSync: () => {},
      });
    });
    expect(screen.getByText("Cap $100/mo")).toBeTruthy();

    // Another admin updates provider, max_output_tokens, and monthly_spend_limit_usd over WebSocket.
    const updatedProvider = sampleProvider({
      id: "018f0b7c-0000-7000-8000-000000000096",
      provider: "anthropic",
      protocol: "anthropic",
      base_url: "https://anthropic.example.com/v1",
    });
    const updatedRoute = sampleRoute({
      provider: "anthropic",
      upstream_model: "claude-sonnet-4",
      monthly_spend_limit_usd: 750,
      max_output_tokens: 16384,
      temperature: 0.2,
    });
    act(() => {
      applyAdminLLMConfig([initialProvider, updatedProvider], [updatedRoute]);
    });

    expect(screen.getByText("Cap $750/mo")).toBeTruthy();
    expect(screen.getByText("Max 16,384 out")).toBeTruthy();

    // Toggling the route MUST submit the updated provider/limits/spend cap (never stale initial values).
    fireEvent.click(screen.getByRole("switch", { name: "Disable route gpt-5" }));
    await waitFor(() => {
      expect(capturedPutBody).not.toBeNull();
    });
    expect(capturedPutBody).toMatchObject({
      provider: "anthropic",
      upstream_model: "claude-sonnet-4",
      enabled: false,
      monthly_spend_limit_usd: 750,
      max_output_tokens: 16384,
      temperature: 0.2,
    });

    // No HTTP GET reload of /api/v1/gateway/llm/providers or /api/v1/gateway/llm/routes occurred.
    const getLlmUrls = fetchSpy.mock.calls.filter(([arg, init]) => {
      const url = typeof arg === "string" ? arg : arg instanceof URL ? arg.toString() : arg.url;
      return (init?.method ?? "GET") === "GET" && url.includes("/api/v1/gateway/llm/");
    });
    expect(getLlmUrls).toHaveLength(0);
  });
});
