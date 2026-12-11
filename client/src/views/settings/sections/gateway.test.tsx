// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("../../../lib/session", () => ({
  HAS_SHELL: false,
  HAS_ENGINE: false,
  apiUrl: (path: string) => path,
  serverUrl: () => "https://guild.example.com",
  serverBase: () => "",
  getToken: () => "sess-token",
  guildSurfaceHeaders: () => ({}),
  refreshSession: async () => false,
}));

import { clearSettingsCaches } from "../use-cached-api";
import { GatewaySection } from "./GatewaySection";

let fetchMock: ReturnType<typeof vi.fn>;
let writeTextMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  fetchMock = vi.fn();
  writeTextMock = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("fetch", fetchMock);
  Object.defineProperty(navigator, "clipboard", {
    configurable: true,
    value: { writeText: writeTextMock },
  });
});

afterEach(() => {
  cleanup();
  clearSettingsCaches();
  vi.unstubAllGlobals();
});

function mockInitialFetches({
  keys = [
    {
      id: "00000000-0000-4000-8000-000000000010",
      name: "Laptop CLI",
      prefix: "gk_abc1234",
      created_at: new Date().toISOString(),
      revoked_at: null,
    },
  ],
  models = ["org-default", "org-claude"],
  routes = [
    {
      model: "org-default",
      alias: "Org Default",
      context_window: 128000,
      monthly_spend_limit_usd: 25,
    },
    {
      model: "org-claude",
      alias: "org-claude",
      context_window: 200000,
      monthly_spend_limit_usd: null,
    },
  ],
} = {}) {
  fetchMock.mockImplementation((input: RequestInfo | URL) => {
    const url = String(input instanceof Request ? input.url : input);
    if (url.endsWith("/api/v1/api-keys")) {
      return Promise.resolve(Response.json({ keys }));
    }
    if (url.endsWith("/api/v1/models")) {
      return Promise.resolve(Response.json({ models, aliases: { "org-default": "Org Default" }, routes }));
    }
    if (url.endsWith("/api/v1/me/usage")) {
      return Promise.resolve(
        Response.json({
          today_tokens: 1000,
          today_requests: 2,
          today_cost_usd: 0.01,
          month_tokens: 24000,
          month_requests: 12,
          month_cost_usd: 0.12,
        }),
      );
    }
    return Promise.resolve(new Response("not found", { status: 404 }));
  });
}

describe("GatewaySection", () => {
  it("renders keys, endpoint URLs, available models, personal usage, and switches client snippets", async () => {
    mockInitialFetches();
    render(<GatewaySection />);

    expect(await screen.findByText("Laptop CLI")).toBeTruthy();
    expect(screen.getByText(/gk_abc1234/)).toBeTruthy();
    expect(screen.getByText("https://guild.example.com/v1")).toBeTruthy();
    expect(screen.getByText("https://guild.example.com")).toBeTruthy();
    expect(screen.getByText("org-default")).toBeTruthy();
    expect(screen.getByText("Org Default")).toBeTruthy();
    expect(screen.getByText("128k ctx")).toBeTruthy();
    expect(screen.getByText("Cap $25/mo")).toBeTruthy();
    expect(screen.getByText(/12 req · 24,000 tokens · \$0\.12/)).toBeTruthy();

    // Switch snippet tabs (OpenAI -> Claude Code -> Codex).
    fireEvent.click(screen.getByRole("tab", { name: "Claude Code" }));
    expect(screen.getByText(/ANTHROPIC_BASE_URL="https:\/\/guild\.example\.com"/)).toBeTruthy();

    fireEvent.click(screen.getByRole("tab", { name: "Codex" }));
    expect(screen.getByText(/OPENAI_BASE_URL="https:\/\/guild\.example\.com\/v1"/)).toBeTruthy();

    // Copy Base URL works.
    fireEvent.click(screen.getByRole("button", { name: "Copy gateway Base URL" }));
    expect(writeTextMock).toHaveBeenCalledWith("https://guild.example.com/v1");
  });

  it("creates a personal API key and shows one-time plaintext dialog, then revokes a key", async () => {
    mockInitialFetches({ keys: [] });
    fetchMock.mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url.endsWith("/api/v1/api-keys")) {
        return Promise.resolve(Response.json({ keys: [] }));
      }
      if (method === "POST" && url.endsWith("/api/v1/api-keys")) {
        return Promise.resolve(
          Response.json({
            key: {
              id: "00000000-0000-4000-8000-000000000099",
              name: "Codex Key",
              prefix: "gk_newkey1",
              created_at: new Date().toISOString(),
              revoked_at: null,
            },
            plaintext: "gk_newkey1234567890abcdef",
          }),
        );
      }
      if (method === "DELETE" && url.endsWith("/api/v1/api-keys/00000000-0000-4000-8000-000000000099")) {
        return Promise.resolve(Response.json({}));
      }
      if (url.endsWith("/api/v1/models")) {
        return Promise.resolve(Response.json({ models: [], aliases: {}, routes: [] }));
      }
      if (url.endsWith("/api/v1/me/usage")) {
        return Promise.resolve(
          Response.json({
            today_tokens: 0,
            today_requests: 0,
            today_cost_usd: null,
            month_tokens: 0,
            month_requests: 0,
            month_cost_usd: null,
          }),
        );
      }
      return Promise.resolve(new Response("not found", { status: 404 }));
    });

    render(<GatewaySection />);
    expect(await screen.findByText(/No API keys yet/)).toBeTruthy();

    fireEvent.click(screen.getAllByRole("button", { name: "New API key" })[0]);
    const input = await screen.findByPlaceholderText("my scripts");
    fireEvent.change(input, { target: { value: "Codex Key" } });
    fireEvent.click(screen.getByRole("button", { name: "Create" }));

    expect(await screen.findByText("Copy your API key")).toBeTruthy();
    expect(screen.getByText("gk_newkey1234567890abcdef")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(await screen.findByText("Codex Key")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Revoke" }));
    expect(await screen.findByText(/Clients using this key immediately lose gateway access/)).toBeTruthy();
    const revokeBtns = screen.getAllByRole("button", { name: "Revoke" });
    fireEvent.click(revokeBtns[revokeBtns.length - 1]);

    await waitFor(() => {
      expect(screen.getByText("Revoked")).toBeTruthy();
    });
  });
});
