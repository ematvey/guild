// Pure tests for the project surfaces (spec 2026-09-17 §5): sidebar
// grouping, chip label, picker recency, and the WSL path specifier state
// machine (sources → browse → confirm). No DOM, no I/O.

import { describe, expect, it } from "vitest";
import type { ChatSummary } from "../../lib/api/chats";
import {
  PROJECT_PAGE_INITIAL,
  PROJECT_PAGE_STEP,
  RECENT_PAGE_INITIAL,
  RECENT_PAGE_STEP,
  chatProjectOf,
  displayPath,
  expandError,
  expandPath,
  linuxJoin,
  linuxPathBreadcrumbs,
  outgoingProjectId,
  pickerFor,
  pickerReducer,
  sidebarGrouping,
} from "./projects";

const chat = (id: string, project_id?: string, created_at = "t"): ChatSummary =>
  ({ id, title: id, created_at, project_id }) as ChatSummary;

describe("sidebarGrouping", () => {
  const chats = [chat("c1", "p1"), chat("c2"), chat("c3", "p2"), chat("c4", "p1")];

  it("recents shows only the stateless chats, in list order", () => {
    const g = sidebarGrouping(chats);
    expect(g.visible.map((c) => c.id)).toEqual(["c2"]);
  });

  it("project-bound chats never appear in recents (they live under their project)", () => {
    const g = sidebarGrouping(chats);
    expect(g.visible.every((c) => !c.project_id)).toBe(true);
  });

  it("each project's fold-out list carries only that project's chats, in list order", () => {
    const g = sidebarGrouping(chats);
    expect(g.chatsByProject["p1"].map((c) => c.id)).toEqual(["c1", "c4"]);
    expect(g.chatsByProject["p2"].map((c) => c.id)).toEqual(["c3"]);
    expect(g.chatsByProject["missing"]).toBeUndefined();
  });

  it("stateless chats never appear under any project", () => {
    const g = sidebarGrouping(chats);
    for (const list of Object.values(g.chatsByProject)) {
      expect(list.every((c) => !!c.project_id)).toBe(true);
    }
  });

  it("tolerates a null list (still loading)", () => {
    expect(sidebarGrouping(null)).toEqual({ visible: [], chatsByProject: {} });
  });

  it("sorts each surface by recent activity, most recent first", () => {
    // Real stamps: the server's list order is already activity order — the
    // client-side re-sort matters when live event pushes move a background
    // chat's stamp forward between list refreshes.
    const active = [
      chat("old-quiet", "p1", "2026-10-15T09:00:00Z"),
      chat("busy", "p1", "2026-10-15T08:00:00Z"),
      chat("fresh-idle", "p1", "2026-10-15T10:00:00Z"),
    ];
    (active[1] as ChatSummary).last_activity_at = "2026-10-15T12:00:00Z";
    const g = sidebarGrouping(active);
    // The chat whose latest event is newest leads, even though a newer
    // creation and an older creation surround it.
    expect(g.chatsByProject["p1"].map((c) => c.id)).toEqual(["busy", "fresh-idle", "old-quiet"]);
  });

  it("sorts recents by recent activity too", () => {
    const active = [chat("quiet", undefined, "2026-10-15T09:00:00Z"), chat("live", undefined, "2026-10-15T08:00:00Z")];
    (active[1] as ChatSummary).last_activity_at = "2026-10-15T12:00:00Z";
    expect(sidebarGrouping(active).visible.map((c) => c.id)).toEqual(["live", "quiet"]);
  });

  it("rows without a stamp keep the stable list order (placeholder stamps parse as NaN → 0)", () => {
    const g = sidebarGrouping([chat("a", "p1"), chat("b", "p1"), chat("c", "p1")]);
    expect(g.chatsByProject["p1"].map((c) => c.id)).toEqual(["a", "b", "c"]);
  });

  it("pagination constants: a fold-out opens with 5, each click adds 20", () => {
    expect(PROJECT_PAGE_INITIAL).toBe(5);
    expect(PROJECT_PAGE_STEP).toBe(20);
  });

  it("history pagination constants: opens with 30, each click adds 50", () => {
    expect(RECENT_PAGE_INITIAL).toBe(30);
    expect(RECENT_PAGE_STEP).toBe(50);
  });
});

describe("chatProjectOf (fallback chip state from the sidebar row)", () => {
  it("derives the pick from the row's project fields", () => {
    expect(chatProjectOf(chat("c1"))).toBeNull();
    const row = { ...chat("c1", "p1"), project_name: "web" } as ChatSummary;
    expect(chatProjectOf(row)).toEqual({ id: "p1", name: "web" });
  });
});

describe("outgoingProjectId (request-wins only for an in-session pick)", () => {
  it("sends the project id only when the user picked it this session", () => {
    expect(outgoingProjectId({ id: "p1", name: "web" })).toBe("p1");
  });

  it("omits the field otherwise so the server uses the persisted binding", () => {
    // A stale sidebar row (possibly re-bound elsewhere since this list was
    // fetched) must never ride on the request.
    expect(outgoingProjectId(null)).toBeNull();
    expect(outgoingProjectId(undefined)).toBeNull();
  });
});

describe("specifier paths", () => {
  it("drives ~ display/expansion in Linux path space", () => {
    const home = "/home/me";
    expect(displayPath("/home/me/", home)).toBe("~");
    expect(displayPath("/home/me/src/", home)).toBe("~/src/");
    expect(displayPath("/etc/", home)).toBe("/etc/");
    expect(expandPath("~", home)).toBe("/home/me/");
    expect(expandPath("~/src", home)).toBe("/home/me/src/");
    expect(expandPath("/tmp/", home)).toBe("/tmp/");
    // without a home, ~ stays unexpandable
    expect(expandPath("~", null)).toBeNull();
    // …and committing it is an inline error, not a silent descend
    expect(expandError("~", null)).toBe("home directory unknown for this host");
    expect(expandError("~/src", null)).toBeNull();
    expect(expandError("~", "/home/me")).toBeNull();
  });

  it("anchors Linux breadcrumbs at home or the filesystem root", () => {
    expect(linuxPathBreadcrumbs("/home/me/", "/home/me").map((c) => c.label)).toEqual(["~"]);
    expect(linuxPathBreadcrumbs("/home/me/project/", "/home/me").map((c) => [c.label, c.path])).toEqual([
      ["~", "/home/me/"],
      ["project", "/home/me/project/"],
    ]);
    expect(linuxPathBreadcrumbs("/etc/", "/home/me").map((c) => c.label)).toEqual(["/", "etc"]);
    expect(linuxPathBreadcrumbs("/home/meet/", "/home/me").map((c) => c.label)).toEqual(["/", "home", "meet"]);
    expect(linuxPathBreadcrumbs("/var/log/", null).map((c) => c.label)).toEqual(["/", "var", "log"]);
  });
});

describe("picker state machine (sources → browse → confirm)", () => {
  const root = "/";

  it("choosing a source opens the browse view at the root", () => {
    const s = pickerFor("arch", root);
    expect(s).toMatchObject({ source: "arch", cwd: root, entries: null, confirmed: null });
  });

  it("loading/loaded pairs fill the listing; stale results are dropped", () => {
    let s = pickerFor("arch", root);
    s = pickerReducer(s, { type: "loading", path: root });
    s = pickerReducer(s, { type: "go", path: linuxJoin(root, "home") });
    s = pickerReducer(s, { type: "loaded", path: root, entries: [{ name: "me", is_dir: true }] });
    // the load for the previous cwd must not land after the move
    expect(s.entries).toBeNull();
    const next = s.cwd!;
    s = pickerReducer(s, { type: "loading", path: next });
    s = pickerReducer(s, { type: "loaded", path: next, entries: [{ name: "me", is_dir: true }] });
    expect(s.entries).toEqual([{ name: "me", is_dir: true }]);
  });

  it("descend follows the highlighted row; up goes one level; floor is the root", () => {
    let s = pickerFor("arch", root);
    s = pickerReducer(s, { type: "loading", path: root });
    s = pickerReducer(s, {
      type: "loaded",
      path: root,
      entries: [
        { name: "etc", is_dir: true },
        { name: "home", is_dir: true },
        { name: "notes.txt", is_dir: false },
      ],
    });
    s = pickerReducer(s, { type: "highlight", index: 1 });
    s = pickerReducer(s, { type: "descend" });
    expect(s.cwd).toBe("/home/");
    s = pickerReducer(s, { type: "up" });
    expect(s.cwd).toBe("/");
    s = pickerReducer(s, { type: "up" });
    expect(s.cwd).toBe("/");
    // descending onto a file (or with no listing) is a no-op
    s = pickerReducer(s, { type: "descend" });
    expect(s.cwd).toBe("/");
  });

  it("Enter-as-go navigates a typed path (canonicalized); confirm needs a loaded listing", () => {
    let s = pickerFor("arch", root);
    s = pickerReducer(s, { type: "loading", path: root });
    s = pickerReducer(s, { type: "loaded", path: root, entries: [] });
    s = pickerReducer(s, { type: "go", path: "/var//log" });
    expect(s.cwd).toBe("/var/log/");
    // confirm only on a real dir: the listing of the CURRENT cwd must have
    // landed (the UI confirms only when the browse pane shows it)
    s = pickerReducer(s, { type: "confirm" });
    expect(s.confirmed).toBeNull();
    const navigated = "/var/log/";
    s = pickerReducer(s, { type: "loading", path: navigated });
    s = pickerReducer(s, {
      type: "loaded",
      path: navigated,
      entries: [{ name: "www", is_dir: true }],
    });
    s = pickerReducer(s, { type: "confirm" });
    expect(s.confirmed).toBe("/var/log/");
  });

  it("confirm is refused without a successful listing", () => {
    let s = pickerFor("arch", root);
    s = pickerReducer(s, { type: "confirm" });
    expect(s.confirmed).toBeNull();
    s = pickerReducer(s, { type: "loading", path: root });
    s = pickerReducer(s, { type: "failed", path: root, error: "no route to host" });
    expect(s.error).toBe("no route to host");
    s = pickerReducer(s, { type: "confirm" });
    expect(s.confirmed).toBeNull();
  });

  it("an inline commit error (like an unavailable home for ~) shows without clearing the listing", () => {
    let s = pickerFor("arch", root);
    s = pickerReducer(s, { type: "loading", path: root });
    s = pickerReducer(s, { type: "loaded", path: root, entries: [{ name: "home", is_dir: true }] });
    s = pickerReducer(s, { type: "error", message: "home directory unknown for this distro" });
    expect(s.error).toBe("home directory unknown for this distro");
    expect(s.entries).not.toBeNull();
  });
});
