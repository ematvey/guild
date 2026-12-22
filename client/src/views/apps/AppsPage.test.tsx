// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { App } from "@guild/wire/rest";

const store = vi.hoisted(() => ({ apps: null as App[] | null }));
vi.mock("./apps-store", () => ({
  useApps: () => store.apps,
}));
vi.mock("../../lib/profile-store", () => ({
  useMemberProfile: () => ({ id: "u1", role: "member" }),
}));
const api = vi.hoisted(() => ({ getAppDetail: vi.fn() }));
vi.mock("./apps-api", () => ({
  getAppDetail: api.getAppDetail,
  deleteApp: vi.fn(),
}));
vi.mock("./AppFrame", () => ({ AppFrame: () => <div>frame</div> }));

import { AppsPage, appHasLiveTools, liveToolsLabel } from "./AppsPage";
import { APPS_HOME } from "./apps-route";

const base: App = {
  id: "0192f3a1-7c2e-7a51-9d1e-3b5c7d9e1f20",
  org_id: "0192f3a1-0000-7000-8000-000000000001",
  owner_user_id: "u2",
  owner_label: "Ada Lovelace",
  owner_avatar_url: null,
  agent_id: null,
  agent_name: null,
  chat_id: null,
  name: "Pipeline",
  description: "Deals by stage",
  visibility: "org",
  can_edit: false,
  version: 2,
  functions: [
    {
      name: "deals",
      description: "Deals",
      integration: "hubspot",
      tool: "hubspot_search_deals",
      args: {},
      params: {},
    },
  ],
  created_at: "2026-10-01T10:00:00Z",
  updated_at: "2026-10-12T10:00:00Z",
};

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-10-12T12:00:00Z"));
  store.apps = [base];
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("Apps list display", () => {
  it("reports live tools from the App's functions", () => {
    expect(appHasLiveTools(base)).toBe(true);
    expect(liveToolsLabel(base)).toBe("1 live tool");
    const plain = { ...base, functions: [] };
    expect(appHasLiveTools(plain)).toBe(false);
    expect(liveToolsLabel(plain)).toBe("0 live tools");
  });

  it("shows the author, updated date and live tools without the tile icon", () => {
    const { container } = render(<AppsPage route={APPS_HOME} navigate={() => {}} onOpenChat={null} />);
    expect(screen.getByText("Pipeline")).toBeTruthy();
    expect(screen.getByText("Ada Lovelace")).toBeTruthy();
    expect(screen.getByText("updated 2h ago")).toBeTruthy();
    expect(screen.getByText("1 live tool")).toBeTruthy();
    expect(screen.getByText("AL")).toBeTruthy();
    expect(container.querySelector('[data-icon="app-tile"]')).toBeNull();
    expect(screen.getByText("Pipeline").closest("button")?.querySelectorAll("svg").length).toBe(2);
  });

  it("omits the live tools badge for an App with no functions", () => {
    store.apps = [{ ...base, id: "app-2", name: "Static", functions: [] }];
    render(<AppsPage route={APPS_HOME} navigate={() => {}} onOpenChat={null} />);
    expect(screen.getByText("Static")).toBeTruthy();
    expect(screen.queryByText(/live tool/)).toBeNull();
  });

  it("shows the author in the management table", () => {
    render(<AppsPage route={{ appId: null, management: true }} navigate={() => {}} onOpenChat={null} />);
    expect(screen.getByRole("columnheader", { name: "Author" })).toBeTruthy();
    expect(screen.getByText("Ada Lovelace")).toBeTruthy();
    expect(screen.getByText("1 live tool")).toBeTruthy();
  });

  it("summarizes unavailable functions by connection and hides the long list in details", async () => {
    vi.useRealTimers();
    const longList = Array.from({ length: 14 }, (_, index) => ({
      name: `metric_${index}`,
      description: "Metric",
      integration: "hubspot",
      integration_label: "HubSpot",
      tool: "hubspot_api",
      params: {},
      class: null,
      available: false,
      confirm: false,
      granted: false,
      args: {},
      reason: 'tool "hubspot_api" not found on HubSpot',
    }));
    api.getAppDetail.mockResolvedValue({
      app: base,
      functions: longList,
      access_status: "unavailable",
      missing_tools: ["hubspot/hubspot_api"],
    });
    render(<AppsPage route={{ appId: base.id }} navigate={() => {}} onOpenChat={null} />);

    expect(await screen.findByText("Some data is unavailable")).toBeTruthy();
    expect(
      screen.getByText('The HubSpot connection does not provide the "hubspot_api" tool needed by 14 functions.'),
    ).toBeTruthy();
    const summary = screen.getByText("Show details (14)");
    const details = summary.closest("details");
    const detailsList = screen.getByText(/metric_0, metric_1/);
    expect(detailsList.closest("details")).toBe(details);
    expect(details?.open).toBe(false);
    fireEvent.click(summary);
    expect(details?.open).toBe(true);
  });

  it("keeps App header metadata in the options menu, not on the page", async () => {
    vi.useRealTimers();
    api.getAppDetail.mockResolvedValue({ app: base, functions: [] });
    render(<AppsPage route={{ appId: base.id }} navigate={() => {}} onOpenChat={null} />);
    expect(await screen.findByText("frame")).toBeTruthy();
    expect(screen.queryByText("Ada Lovelace")).toBeNull();
    expect(screen.queryByText(/updated/)).toBeNull();
    expect(screen.queryByText(/live tool/)).toBeNull();
    expect(screen.queryByText(/Private|Shared/)).toBeNull();
    expect(screen.getByRole("button", { name: "App options" })).toBeTruthy();
  });
});
