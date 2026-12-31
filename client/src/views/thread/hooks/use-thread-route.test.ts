import { isControlRoute, withoutControlPrefix } from "../route";
import { describe, expect, it } from "vitest";
import { applyRoutePatch, canonicalRoute, canonicalSurfacePath, parseChatRoute, SURFACE_BASE } from "../route";
import { APPS_HOME } from "../../apps/apps-route";
import { canonicalSettings } from "../../settings/section-nav";
import { commitRoute, routePath } from "./use-thread-route";

describe("settings address normalisation", () => {
  it("lands an unknown or absent section on the default one", () => {
    expect(canonicalSettings("machines", null, "admin")).toEqual({ section: "account", detail: null });
    expect(canonicalSettings("machines", "x", "admin")).toEqual({ section: "account", detail: null });
    expect(canonicalSettings(null, null, "admin")).toEqual({ section: "account", detail: null });
  });

  it("keeps a known section and drops a sub-page it does not have", () => {
    expect(canonicalSettings("machine", null, "admin")).toEqual({ section: "machine", detail: null });
    expect(canonicalSettings("account", "bogus", "admin")).toEqual({ section: "account", detail: null });
    expect(canonicalSettings("users", "new", "admin")).toEqual({ section: "users", detail: "new" });
    expect(canonicalSettings("mcp", "group/server", "admin")).toEqual({
      section: "mcp",
      detail: "group/server",
    });
  });

  it("replaces the entry, so Back skips the bad address", () => {
    const history = fakeHistory("/chats");
    history.pushState(null, "", "/settings/machines");
    const route = parseChatRoute("/settings/machines", "");
    const shown = canonicalSettings(route.settingsSection, route.settingsDetail, "admin");
    commitRoute(
      history,
      history.current,
      applyRoutePatch(route, { tab: "settings", settingsSection: shown.section, settingsDetail: shown.detail }),
      { replace: true },
    );
    expect(history.current).toBe("/settings/account");
    history.back();
    expect(history.current).toBe("/chats");
  });

  it("lands a member on an admin section at the default one; an admin stays", () => {
    for (const section of ["users", "teams", "usage"]) {
      expect(canonicalSettings(section, "new", "member")).toEqual({ section: "account", detail: null });
      expect(canonicalSettings(section, null, "admin").section).toBe(section);
    }
    expect(canonicalSettings("mcp", null, "member")).toEqual({ section: "mcp", detail: null });
    expect(canonicalSettings("machine", null, "member")).toEqual({ section: "machine", detail: null });
  });

  it("replaces a member's admin address, so Back skips it", () => {
    const history = fakeHistory("/chats");
    history.pushState(null, "", "/settings/users");
    const route = parseChatRoute("/settings/users", "");
    const shown = canonicalSettings(route.settingsSection, route.settingsDetail, "member");
    commitRoute(
      history,
      history.current,
      applyRoutePatch(route, { tab: "settings", settingsSection: shown.section, settingsDetail: shown.detail }),
      { replace: true },
    );
    expect(history.current).toBe("/settings/account");
    history.back();
    expect(history.current).toBe("/chats");
  });
});

describe("agents and skills address normalisation", () => {
  const fix = (path: string) => canonicalSurfacePath(parseChatRoute(path, ""), path);

  it("rewrites a segment the parser read past to the page shown", () => {
    expect(fix("/agents/a1/bogus")).toBe("/agents/a1");
    expect(fix("/agents/a1/files/docs/a%20b.md")).toBe("/agents/a1");
    expect(fix("/agents/a1/settings/extra")).toBe("/agents/a1/settings");
    expect(fix("/agents/new/bogus")).toBe("/agents");
    expect(fix("/agents/new/model")).toBe("/agents");
    expect(fix("/skills/foo/bogus")).toBe("/skills/foo");
    expect(fix("/skills/activity/extra")).toBe("/skills/activity");
    expect(fix("/sessions/c1")).toBe("/chats/c1");
  });

  it("leaves canonical addresses and other surfaces alone", () => {
    expect(fix("/agents/a1")).toBeNull();
    expect(fix("/agents")).toBeNull();
    expect(fix("/skills")).toBeNull();
    expect(fix("/skills/foo/edit")).toBeNull();
    expect(fix("/activity")).toBeNull();
    expect(fix("/thread/c1")).toBeNull();
    expect(fix("/settings/machines")).toBeNull();
  });
});

describe("canonicalRoute", () => {
  const ctx = (role = "admin", hasEngine = true) => ({ role, hasEngine });
  const fix = (path: string, role = "admin", hasEngine = true) => {
    const route = parseChatRoute(path.split("?")[0]!, path.includes("?") ? path.slice(path.indexOf("?")) : "");
    const patch = canonicalRoute(route, {
      ...ctx(role, hasEngine),
      pathname: withoutControlPrefix(path.split("?")[0]!),
    });
    return patch === null ? null : routePath(applyRoutePatch(route, patch));
  };

  it("leaves canonical addresses alone", () => {
    for (const path of [
      "/chats",
      "/thread/c1",
      "/settings/account",
      "/org/profiles",
      "/org/activity",
      "/skills/machine",
    ]) {
      expect(fix(path)).toBeNull();
    }
  });

  it("lands a malformed address on the default route", () => {
    expect(fix("/thread/%E0%A4%A")).toBe("/chats");
  });

  it("moves a member off the admin activity surfaces", () => {
    expect(fix("/activity", "member")).toBe("/chats");
    expect(fix("/runs/r1", "member")).toBe("/chats");
    expect(fix("/sessions/c1", "member")).toBe("/chats");
    expect(fix("/agents/a1/activity", "member")).toBe("/chats");
  });

  it("keeps the surface address while a surface opened from settings owns the URL", () => {
    const route = applyRoutePatch(parseChatRoute("/settings/account", ""), {
      ...SURFACE_BASE,
      skills: null,
      agents: null,
      apps: APPS_HOME,
    });
    expect(canonicalRoute(route, { role: "admin", hasEngine: true, pathname: "/apps" })).toBeNull();
  });

  it("lands settings on a section the role may open", () => {
    expect(fix("/settings")).toBe("/settings/account");
    expect(fix("/settings/users", "member")).toBe("/settings/account");
    expect(fix("/settings/account/bogus")).toBe("/settings/account");
  });

  it("clamps the machine tab without an engine", () => {
    expect(fix("/skills/machine", "admin", false)).toBe("/skills");
  });

  it("rewrites a surface address the parser read past, and the old chat alias", () => {
    expect(fix("/agents/a1/bogus")).toBe("/org/workspace");
    expect(fix("/sessions/c1")).toBe("/org/chats/c1");
  });

  it("is stable: a canonical result needs no second pass", () => {
    for (const [path, role] of [
      ["/settings", "member"],
      ["/activity", "member"],
      ["/agents/a1/bogus", "admin"],
    ] as const) {
      const once = fix(path, role)!;
      expect(fix(once, role)).toBeNull();
    }
  });
});

/** A history stack with one cursor, enough to replay Back. */
function fakeHistory(start: string) {
  const entries = [start];
  let index = 0;
  return {
    get current() {
      return entries[index]!;
    },
    get length() {
      return entries.length;
    },
    pushState(_d: unknown, _t: string, url?: string | URL | null) {
      entries.splice(index + 1);
      entries.push(String(url));
      index = entries.length - 1;
    },
    replaceState(_d: unknown, _t: string, url?: string | URL | null) {
      entries[index] = String(url);
    },
    back() {
      index = Math.max(0, index - 1);
    },
  };
}

describe("commitRoute (history entries per navigation)", () => {
  it("a normalising rewrite replaces the entry, so Back leaves the thread", () => {
    const history = fakeHistory("/chats");
    const bare = parseChatRoute("/thread/c1", "");
    commitRoute(history, history.current, applyRoutePatch(parseChatRoute("/chats", ""), { chatId: "c1" }));
    expect(history.current).toBe("/thread/c1");
    commitRoute(history, history.current, applyRoutePatch(bare, { projectId: "p1" }), { replace: true });
    expect(history.current).toBe("/project/p1/thread/c1");
    expect(history.length).toBe(2);
    history.back();
    expect(history.current).toBe("/chats");
  });

  it("a plain navigation adds an entry", () => {
    const history = fakeHistory("/chats");
    commitRoute(history, history.current, applyRoutePatch(parseChatRoute("/chats", ""), { chatId: "c1" }));
    expect(history.length).toBe(2);
  });

  it("an unchanged address writes nothing", () => {
    const history = fakeHistory("/thread/c1");
    commitRoute(history, history.current, parseChatRoute("/thread/c1", ""));
    expect(history.length).toBe(1);
  });
});

describe("unified app and Organization settings addresses", () => {
  const fixOrgRole = (path: string) => {
    const route = parseChatRoute(path);
    const patch = canonicalRoute(route, { role: "member", hasEngine: false, pathname: withoutControlPrefix(path) });
    return patch ? routePath(applyRoutePatch(route, patch)) : routePath(route);
  };

  it("normalizes legacy control and admin settings links into /org/*", () => {
    expect(routePath(parseChatRoute("/settings/users/new"))).toBe("/org/users/new");
    expect(routePath(parseChatRoute("/control/settings/users/new"))).toBe("/org/users/new");
    expect(routePath(parseChatRoute("/control/agents/a1/settings"))).toBe("/org/workspace");
    expect(isControlRoute(parseChatRoute("/control"))).toBe(true);
    expect(routePath(parseChatRoute("/control"))).toBe("/org/workspace");
    expect(routePath(parseChatRoute("/org"))).toBe("/org/workspace");
    expect(routePath(parseChatRoute("/org/"))).toBe("/org/workspace");
    for (const name of ["models", "sso", "security", "assistant", "telemetry", "general", "registry"]) {
      const route = parseChatRoute(`/settings/${name}`);
      const patch = canonicalRoute(route, { role: "admin", hasEngine: false, pathname: `/settings/${name}` });
      expect(routePath(applyRoutePatch(route, patch ?? {}))).toBe("/settings/account");
    }
    expect(routePath(parseChatRoute("/skills/new"))).toBe("/org/skills/new");
    expect(routePath(parseChatRoute("/control/skills"))).toBe("/org/skills");
    expect(routePath(parseChatRoute("/org/skills"))).toBe("/org/skills");
    expect(routePath(parseChatRoute("/skills"))).toBe("/skills");
    expect(routePath(parseChatRoute("/control/apps/app1"))).toBe("/org/apps/app1");
    expect(routePath(parseChatRoute("/org/apps/app1"))).toBe("/org/apps/app1");
    expect(fixOrgRole("/org/apps/app1")).toBe("/apps/app1");
    expect(fixOrgRole("/org/skills/new")).toBe("/skills");
    expect(fixOrgRole("/org/users")).toBe("/settings/account");
  });

  it("reloads device setup over Devices and closes back to the same page", () => {
    const route = parseChatRoute("/settings/machine/device");
    expect(route.overlay).toEqual({ kind: "device" });
    expect(routePath(route)).toBe("/settings/machine/device");
    expect(routePath(applyRoutePatch(route, { overlay: null }))).toBe("/settings/machine");
  });

  it("keeps personal routines and member settings in the main app", () => {
    expect(routePath(parseChatRoute("/routines/a1/r1"))).toBe("/routines/a1/r1");
    expect(routePath(parseChatRoute("/routines/a1/r1/runs/run1"))).toBe("/routines/a1/r1/runs/run1");
    expect(routePath(parseChatRoute("/agents/a1/routines/r1"))).toBe("/routines/a1/r1");
    expect(routePath(parseChatRoute("/settings/appearance"))).toBe("/settings/appearance");
    expect(routePath(parseChatRoute("/settings/gateway"))).toBe("/settings/gateway");
    expect(
      canonicalRoute(parseChatRoute("/settings/gateway"), {
        role: "member",
        hasEngine: false,
        pathname: "/settings/gateway",
      }),
    ).toBeNull();
    expect(
      canonicalRoute(parseChatRoute("/settings/gateway"), {
        role: "admin",
        hasEngine: false,
        pathname: "/settings/gateway",
      }),
    ).toBeNull();
    expect(routePath(parseChatRoute("/thread/c1"))).toBe("/thread/c1");
  });
});

it("round-trips Work Projects, search and the chat history filter", () => {
  const projects = parseChatRoute("/projects", "?search=1&history=tasks");
  expect(routePath(projects)).toBe("/projects?search=1&history=tasks");
  expect(routePath(applyRoutePatch(projects, { searchOpen: false }))).toBe("/projects?history=tasks");
  expect(routePath(applyRoutePatch(projects, { chatId: "c1" }))).toBe("/thread/c1?history=tasks");
});

it("round-trips matched message #msg-<seq> hash on thread routes, falls back to legacy ?seq=, and drops it on chat switch", () => {
  const fromHash = parseChatRoute("/thread/c1", "", "#msg-42");
  expect(fromHash.messageSeq).toBe(42);
  expect(routePath(fromHash)).toBe("/thread/c1#msg-42");
  expect(parseChatRoute("/thread/c1", "", "#7").messageSeq).toBe(7);

  const fromSequenceQuery = parseChatRoute("/thread/c1", "?seq=42");
  expect(fromSequenceQuery.messageSeq).toBe(42);
  expect(routePath(fromSequenceQuery)).toBe("/thread/c1#msg-42");
  expect(parseChatRoute("/thread/c1", "?seq=12", "#msg-42").messageSeq).toBe(42);

  expect(routePath(applyRoutePatch(fromHash, { chatId: "c2" }))).toBe("/thread/c2");
  expect(routePath(applyRoutePatch(fromHash, { chatId: "c2", messageSeq: 99 }))).toBe("/thread/c2#msg-99");
  expect(parseChatRoute("/chats", "?seq=42").messageSeq).toBeUndefined();
  expect(parseChatRoute("/chats", "", "#msg-42").messageSeq).toBeUndefined();
});
