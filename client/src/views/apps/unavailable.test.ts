import { describe, expect, it } from "vitest";
import type { ViewerFunction } from "./apps-api";
import { groupUnavailableFunctions, integrationLabel, unavailableGroupMessage } from "./unavailable";

const fn = (over: Partial<ViewerFunction> = {}): ViewerFunction => ({
  name: "deals",
  description: "Deals",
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
  ...over,
});

describe("unavailable app functions", () => {
  it("groups functions by integration and reason", () => {
    const groups = groupUnavailableFunctions([
      fn({ name: "won_page" }),
      fn({ name: "lost_count" }),
      fn({
        name: "other",
        integration: "google",
        integration_label: "Google",
        reason: 'tool "gmail_api" not found on Google',
      }),
    ]);
    expect(groups).toHaveLength(2);
    expect(groups[0]).toMatchObject({ label: "HubSpot", functions: ["won_page", "lost_count"] });
    expect(groups[1]).toMatchObject({ label: "Google", functions: ["other"] });
  });

  it("skips available and connection-gated functions", () => {
    const groups = groupUnavailableFunctions([
      fn({ name: "ok", available: true }),
      fn({ name: "personal", needs_connection: true }),
      fn({ name: "missing" }),
    ]);
    expect(groups.map((group) => group.functions)).toEqual([["missing"]]);
  });

  it("turns raw reasons into short user-facing sentences", () => {
    const [group] = groupUnavailableFunctions([fn({ name: "a" }), fn({ name: "b" })]);
    expect(unavailableGroupMessage(group)).toBe(
      'The HubSpot connection does not provide the "hubspot_api" tool needed by 2 functions.',
    );
    expect(unavailableGroupMessage(groupUnavailableFunctions([fn({ reason: 'tool "x" is disabled' })])[0])).toBe(
      'The "x" tool is disabled for 1 function.',
    );
    expect(
      unavailableGroupMessage(groupUnavailableFunctions([fn({ reason: 'integration "hubspot" is not enabled' })])[0]),
    ).toBe("The HubSpot integration is not enabled.");
    expect(
      unavailableGroupMessage(
        groupUnavailableFunctions([fn({ reason: 'tool "x" is denied by actor tool denylist' })])[0],
      ),
    ).toBe("Your account cannot use the HubSpot tool needed by 1 function.");
  });

  it("falls back to a title-cased integration slug", () => {
    expect(integrationLabel("hubspot")).toBe("Hubspot");
    expect(integrationLabel("google_workspace")).toBe("Google Workspace");
    expect(integrationLabel("hubspot", "HubSpot")).toBe("HubSpot");
  });
});
