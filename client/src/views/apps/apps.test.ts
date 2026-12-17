import { describe, expect, it } from "vitest";
import { appsRoutePath, parseAppsRoute } from "./apps-route";
import { answerCall, pageResult, parsePageMessage, requestLine } from "./bridge";
import type { ViewerFunction } from "./apps-api";
import { applyRoutePatch, parseChatRoute, SURFACE_BASE } from "../thread/route";
import { routePath } from "../thread/hooks/use-thread-route";
import { applyMemberConnections, resetMemberConnections } from "../connections/connections-store";

const ID = "0192f3a1-7c2e-7a51-9d1e-3b5c7d9e1f20";

describe("apps route", () => {
  it("round-trips the list and one App", () => {
    expect(appsRoutePath(parseAppsRoute([]))).toBe("/apps");
    expect(appsRoutePath(parseAppsRoute([ID]))).toBe(`/apps/${ID}`);
  });

  it("is a top-level surface: parsed from the address, written back to it", () => {
    const route = parseChatRoute(`/apps/${ID}`);
    expect(route.apps).toEqual({ appId: ID });
    expect(route.chatId).toBeNull();
    expect(routePath(route)).toBe(`/apps/${ID}`);
  });

  it("opening a chat or another surface leaves it, and opening it leaves the others", () => {
    const onApps = parseChatRoute(`/apps/${ID}`);
    expect(applyRoutePatch(onApps, { chatId: "c1" }).apps ?? null).toBeNull();
    expect(
      applyRoutePatch(onApps, { ...SURFACE_BASE, skills: { view: "catalog", slug: null, editor: null } }).apps ?? null,
    ).toBeNull();
    const onSkills = parseChatRoute("/skills");
    const next = applyRoutePatch(onSkills, { ...SURFACE_BASE, apps: { appId: null } });
    expect(next.skills).toBeNull();
    expect(routePath(next)).toBe("/apps");
  });
});

describe("connections route & store", () => {
  it("round-trips /connections and detail sub-routes and clears when opening a chat", () => {
    const route = parseChatRoute("/connections");
    expect(route.connectionsPage).toBe(true);
    expect(route.connectionDetail).toBeUndefined();
    expect(routePath(route)).toBe("/connections");

    const integrationDetail = parseChatRoute("/connections/gmail");
    expect(integrationDetail.connectionsPage).toBe(true);
    expect(integrationDetail.connectionDetail).toEqual({ kind: "integration", id: "gmail" });
    expect(routePath(integrationDetail)).toBe("/connections/gmail");

    const customDetail = parseChatRoute("/connections/custom/srv-1");
    expect(customDetail.connectionsPage).toBe(true);
    expect(customDetail.connectionDetail).toEqual({ kind: "custom", id: "srv-1" });
    expect(routePath(customDetail)).toBe("/connections/custom/srv-1");

    const sharedDetail = parseChatRoute("/connections/shared/hubspot");
    expect(sharedDetail.connectionsPage).toBe(true);
    expect(sharedDetail.connectionDetail).toEqual({ kind: "integration", id: "hubspot", scope: "shared" });
    expect(routePath(sharedDetail)).toBe("/connections/shared/hubspot");

    const namedSharedDetail = parseChatRoute("/connections/shared/billing/extended");
    expect(namedSharedDetail.connectionsPage).toBe(true);
    expect(namedSharedDetail.connectionDetail).toEqual({
      kind: "integration",
      id: "billing",
      scope: "shared:extended",
    });
    expect(routePath(namedSharedDetail)).toBe("/connections/shared/billing/extended");

    const closed = applyRoutePatch(integrationDetail, { connectionsPage: true, connectionDetail: null });
    expect(routePath(closed)).toBe("/connections");

    const inChat = applyRoutePatch(integrationDetail, { chatId: "c1" });
    expect(inChat.connectionsPage).toBeUndefined();
    expect(inChat.connectionDetail).toBeUndefined();
  });

  it("updates and resets member connections state", () => {
    applyMemberConnections(2, [
      {
        integration: "github",
        kind: "github",
        label: "GitHub",
        mode: "per_user_oauth",
        required: true,
        required_teams: ["engineering"],
        status: "not_connected",
        ceiling: "write",
        tool_count: 5,
        oauth_configured: true,
      },
    ]);
    resetMemberConnections();
  });
});

const fn = (over: Partial<ViewerFunction> = {}): ViewerFunction => ({
  name: "deals",
  description: "Deals",
  integration: "hubspot",
  tool: "hubspot_search_deals",
  params: {},
  class: "read",
  available: true,
  confirm: false,
  granted: false,
  args: {},
  reason: null,
  ...over,
});

const call = (name: string, id = 1) => ({ guild: 1 as const, op: "call" as const, id, name, params: {} });

describe("bridge (safe-tools-only)", () => {
  it("reads only well-formed page messages", () => {
    expect(parsePageMessage({ guild: 1, op: "hello" })).toEqual({ guild: 1, op: "hello" });
    expect(parsePageMessage({ guild: 1, op: "call", id: 3, name: "deals" })).toEqual(call("deals", 3));
    expect(parsePageMessage({ op: "call", id: 3, name: "deals" })).toBeNull();
    expect(parsePageMessage("hello")).toBeNull();
  });

  it("parses JSON results and keeps text as text", () => {
    expect(pageResult('[{"a":1}]', null).data).toEqual([{ a: 1 }]);
    expect(pageResult("1. First result", null).data).toBe("1. First result");
  });

  const deps = (functions: ViewerFunction[]) => {
    const calls: string[] = [];
    return {
      calls,
      deps: {
        functions,
        call: async (name: string) => {
          calls.push(name);
          return { ok: true as const, content: '{"x":1}', meta: null };
        },
      },
    };
  };

  it("calls a safe read function directly without confirmation", async () => {
    const { calls, deps: d } = deps([fn()]);
    expect(await answerCall(call("deals"), d)).toMatchObject({ ok: true, result: { data: { x: 1 } } });
    expect(calls).toEqual(["deals"]);
  });

  it("refuses write or confirm-flagged functions without calling", async () => {
    const { calls, deps: d } = deps([fn({ confirm: true, class: "write" })]);
    expect(await answerCall(call("deals"), d)).toMatchObject({
      ok: false,
      error: "apps may only invoke safe read-only tools",
    });
    expect(calls).toEqual([]);
  });

  it("refuses unknown and unavailable functions without calling", async () => {
    const { calls, deps: d } = deps([fn({ name: "off", available: false, reason: "no access" })]);
    expect(await answerCall(call("nope"), d)).toMatchObject({ ok: false });
    expect(await answerCall(call("off"), d)).toMatchObject({ ok: false, error: "no access" });
    expect(calls).toEqual([]);
  });

  it("shows a raw API function as its method and path", () => {
    expect(requestLine(fn({ args: { method: "POST", path: "/crm/v3/objects/deals/search" } }))).toBe(
      "POST /crm/v3/objects/deals/search",
    );
    expect(requestLine(fn())).toBe("hubspot/hubspot_search_deals");
  });
});
