// @vitest-environment happy-dom
// An admin section opened by a member's address renders the default section
// instead, so none of the admin section's requests leave the client.
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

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

import { WorkAppearanceProvider } from "../../theme";
import { SETTINGS_SECTIONS } from "./settings-catalog";
import { SettingsSectionPane } from "./settings-sections";
import { clearSettingsCaches } from "./use-cached-api";

let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  fetchMock = vi.fn(() => new Promise<Response>(() => {}));
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  cleanup();
  clearSettingsCaches();
  vi.unstubAllGlobals();
});

function adminRequests(): string[] {
  return fetchMock.mock.calls
    .map(([input]) => String(input instanceof Request ? input.url : input))
    .filter((url) => url.includes("/admin/"));
}

function pane(sectionId: string, role: string) {
  return render(<SettingsSectionPane sectionId={sectionId} email="m@example.com" role={role} />);
}

describe("SettingsSectionPane", () => {
  it("never renders an admin section for a member, so it issues no admin request", async () => {
    for (const section of ["users", "models", "general"]) {
      pane(section, "member");
      cleanup();
    }
    await new Promise((r) => setTimeout(r, 0));
    expect(adminRequests()).toEqual([]);
  });

  it("keeps admin requests out of the work settings for admins", async () => {
    pane("users", "admin");
    await new Promise((r) => setTimeout(r, 0));
    expect(adminRequests()).toEqual([]);
  });

  it("loads MCP tools when the connection details open", async () => {
    const id = "00000000-0000-4000-8000-000000000001";
    const description = "A long tool description ".repeat(25).trim();
    fetchMock.mockResolvedValueOnce(
      Response.json({
        servers: [{ id, name: "sample", url: "https://mcp.example.test/mcp", enabled: true, oauth: true, headers: [] }],
      }),
    );
    fetchMock.mockResolvedValueOnce(
      Response.json({
        ok: true,
        tools: [{ name: "sample_tool", call_name: "sample_sample_tool", description }],
      }),
    );
    render(
      <SettingsSectionPane sectionId="mcp" detail={id} onDetailChange={() => {}} email="m@example.com" role="member" />,
    );
    expect(await screen.findByText("sample_tool")).toBeTruthy();
    expect(fetchMock).toHaveBeenCalledWith(
      `/api/v1/mcp/servers/${id}/tools`,
      expect.objectContaining({ method: "GET" }),
    );
    expect(screen.queryByRole("button", { name: "Test connection" })).toBeNull();
    const text = screen.getByText(description);
    const expansion = text.closest("details");
    expect(text.classList.contains("overflow-hidden")).toBe(true);
    expect(text.classList.contains("whitespace-nowrap")).toBe(true);
    expect(text.classList.contains("truncate")).toBe(false);
    expect(expansion?.open).toBe(false);
    fireEvent.click(text);
    expect(expansion?.open).toBe(true);
  });

  it("restores the MCP authorization form from its settings URL", () => {
    render(
      <SettingsSectionPane
        sectionId="mcp"
        detail="authorize"
        onDetailChange={() => {}}
        email="m@example.com"
        role="member"
      />,
    );
    expect(screen.getByRole("button", { name: "Finish connecting" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Connect" })).toBeNull();
  });

  it("marks every workspace section admin-only", () => {
    expect(SETTINGS_SECTIONS.filter((s) => s.group === "workspace").every((s) => s.admin)).toBe(true);
    expect(SETTINGS_SECTIONS.filter((s) => s.group === "user").some((s) => s.admin)).toBe(false);
    expect(SETTINGS_SECTIONS.find((s) => s.id === "gateway")).toMatchObject({
      group: "user",
      admin: false,
    });
  });

  it("renders LLM Gateway section for members without making admin requests", async () => {
    pane("gateway", "member");
    await new Promise((r) => setTimeout(r, 0));
    expect(screen.getByRole("heading", { name: "LLM Gateway" })).toBeTruthy();
    expect(adminRequests()).toEqual([]);
  });

  it("offers seven global text sizes with Medium as default", () => {
    const store = new Map<string, string>();
    vi.stubGlobal("localStorage", {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => store.set(k, v),
      removeItem: (k: string) => store.delete(k),
      clear: () => store.clear(),
    });
    const { unmount } = render(
      <WorkAppearanceProvider>
        <SettingsSectionPane sectionId="appearance" email="m@example.com" role="member" />
      </WorkAppearanceProvider>,
    );
    expect(document.documentElement.dataset.workTextSize).toBe("md");
    const group = screen.getByRole("group", { name: "Text size" });
    expect(
      within(group)
        .getAllByRole("button")
        .map((button) => button.textContent),
    ).toEqual(["Extra small", "Small", "Medium", "Large", "Extra large", "2XL", "3XL"]);
    expect(within(group).getByRole("button", { name: "Medium" }).getAttribute("aria-pressed")).toBe("true");

    fireEvent.click(within(group).getByRole("button", { name: "Large" }));
    expect(document.documentElement.dataset.workTextSize).toBe("lg");
    expect(within(group).getByRole("button", { name: "Large" }).getAttribute("aria-pressed")).toBe("true");
    expect(JSON.parse(store.get("guild.work.appearance") ?? "{}").textSize).toBe("lg");

    fireEvent.keyDown(window, { key: "+", metaKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("xl");
    fireEvent.keyDown(window, { key: "=", ctrlKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("xxl");
    fireEvent.keyDown(window, { key: "+", ctrlKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("xxxl");
    fireEvent.keyDown(window, { key: "+", metaKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("xxxl");
    fireEvent.keyDown(window, { key: "-", ctrlKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("xxl");
    fireEvent.keyDown(window, { key: "-", metaKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("xl");
    fireEvent.keyDown(window, { key: "0", metaKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("md");
    fireEvent.keyDown(window, { key: "-", metaKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("sm");
    fireEvent.click(within(group).getByRole("button", { name: "Extra small" }));
    expect(document.documentElement.dataset.workTextSize).toBe("xs");
    fireEvent.keyDown(window, { key: "-", metaKey: true });
    expect(document.documentElement.dataset.workTextSize).toBe("xs");
    fireEvent.keyDown(window, { key: "+" });
    expect(document.documentElement.dataset.workTextSize).toBe("xs");
    unmount();

    render(
      <WorkAppearanceProvider>
        <SettingsSectionPane sectionId="appearance" email="m@example.com" role="member" />
      </WorkAppearanceProvider>,
    );
    expect(document.documentElement.dataset.workTextSize).toBe("xs");
  });

  it("defaults to Black & White palette and upgrades unversioned legacy Slate default", () => {
    const store = new Map<string, string>();
    vi.stubGlobal("localStorage", {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => store.set(k, v),
      removeItem: (k: string) => store.delete(k),
      clear: () => store.clear(),
    });
    const { unmount } = render(
      <WorkAppearanceProvider>
        <SettingsSectionPane sectionId="appearance" email="m@example.com" role="member" />
      </WorkAppearanceProvider>,
    );
    expect(document.documentElement.dataset.workPalette).toBe("Black & White");
    expect(screen.getByRole("button", { name: "Black & White" }).getAttribute("aria-pressed")).toBe("true");
    unmount();

    // Legacy unversioned default "Slate" upgrades to "Black & White"
    store.set("guild.work.appearance", JSON.stringify({ palette: "Slate", font: "Inter" }));
    const { unmount: unmountLegacy } = render(
      <WorkAppearanceProvider>
        <SettingsSectionPane sectionId="appearance" email="m@example.com" role="member" />
      </WorkAppearanceProvider>,
    );
    expect(document.documentElement.dataset.workPalette).toBe("Black & White");
    unmountLegacy();

    // Explicit v2 selection of "Slate" is preserved
    store.set("guild.work.appearance", JSON.stringify({ version: 2, palette: "Slate", font: "Inter" }));
    render(
      <WorkAppearanceProvider>
        <SettingsSectionPane sectionId="appearance" email="m@example.com" role="member" />
      </WorkAppearanceProvider>,
    );
    expect(document.documentElement.dataset.workPalette).toBe("Slate");
  });
});
