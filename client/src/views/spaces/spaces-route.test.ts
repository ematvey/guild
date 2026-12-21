import { describe, expect, it } from "vitest";
import { clampSpacesRoute, parseSpacesRoute, SPACES_HOME, spacesRoutePath, type SpacesRoute } from "./spaces-route";

describe("spaces-route", () => {
  it("round-trips the index route and query params", () => {
    expect(parseSpacesRoute([])).toEqual(SPACES_HOME);
    expect(spacesRoutePath(SPACES_HOME)).toBe("/spaces");

    const filtered: SpacesRoute = { spaceId: null, q: "quarterly report", filter: "editable" };
    const path = spacesRoutePath(filtered);
    expect(path).toBe("/spaces?q=quarterly+report&filter=editable");

    const [, search = ""] = path.split("?");
    expect(parseSpacesRoute([], `?${search}`)).toEqual(filtered);
  });

  it("omits default filter 'all', unsupported filters, and empty query strings", () => {
    expect(parseSpacesRoute([], "?filter=all&q=")).toEqual(SPACES_HOME);
    expect(spacesRoutePath({ spaceId: null, filter: "all", q: "" })).toBe("/spaces");
    expect(parseSpacesRoute([], "?filter=invalid")).toEqual(SPACES_HOME);
    expect(parseSpacesRoute([], "?filter=org")).toEqual(SPACES_HOME);
    expect(parseSpacesRoute([], "?filter=shared")).toEqual(SPACES_HOME);
    expect(parseSpacesRoute([], "?filter=mine")).toEqual(SPACES_HOME);
  });

  it("round-trips space root and folder routes", () => {
    const spaceRoute: SpacesRoute = { spaceId: "space-1" };
    expect(spacesRoutePath(spaceRoute)).toBe("/spaces/space-1");
    expect(parseSpacesRoute(["space-1"])).toEqual(spaceRoute);

    const folderRoute: SpacesRoute = { spaceId: "space-1", folderId: "fold-2", q: "budget" };
    const path = spacesRoutePath(folderRoute);
    expect(path).toBe("/spaces/space-1/folder/fold-2?q=budget");
    const [, search = ""] = path.split("?");
    expect(parseSpacesRoute(["space-1", "folder", "fold-2"], `?${search}`)).toEqual(folderRoute);
  });

  it("round-trips document routes with version, mode, chunk, page, and panel", () => {
    const docRoute: SpacesRoute = {
      spaceId: "space-1",
      docId: "doc-42",
      versionId: "ver-3",
      mode: "edit",
      chunk: 0,
      page: 5,
      panel: "history",
    };
    const path = spacesRoutePath(docRoute);
    expect(path).toBe("/spaces/space-1/doc/doc-42?v=ver-3&mode=edit&chunk=0&page=5&panel=history");

    const [, search = ""] = path.split("?");
    expect(parseSpacesRoute(["space-1", "doc", "doc-42"], `?${search}`)).toEqual(docRoute);

    expect(parseSpacesRoute(["space-1", "doc", "doc-42"], "?panel=chunks")).toEqual({
      spaceId: "space-1",
      docId: "doc-42",
      panel: "chunks",
    });
    expect(parseSpacesRoute(["space-1", "doc", "doc-42"], "?panel=parsed")).toEqual({
      spaceId: "space-1",
      docId: "doc-42",
      panel: "parsed",
    });
    expect(parseSpacesRoute(["space-1", "doc", "doc-42"], "?panel=bogus")).toEqual({
      spaceId: "space-1",
      docId: "doc-42",
    });
  });

  it("ignores invalid numeric query params and default view mode", () => {
    expect(parseSpacesRoute(["space-1", "doc", "doc-9"], "?mode=view&chunk=-1&page=0")).toEqual({
      spaceId: "space-1",
      docId: "doc-9",
    });
    expect(spacesRoutePath({ spaceId: "space-1", docId: "doc-9", mode: "view", chunk: null, page: null })).toBe(
      "/spaces/space-1/doc/doc-9",
    );
  });

  it("returns null for malformed sub-paths", () => {
    expect(parseSpacesRoute(["space-1", "unknown", "x"])).toBeNull();
    expect(parseSpacesRoute(["space-1", "folder"])).toBeNull();
    expect(parseSpacesRoute(["space-1", "doc"])).toBeNull();
    expect(parseSpacesRoute(["space-1", "doc", "doc-1", "extra"])).toBeNull();
  });

  it("handles Control Center management flag and admin clamping", () => {
    const mgmt = parseSpacesRoute([], "", true);
    expect(mgmt).toEqual({ spaceId: null, management: true });
    expect(spacesRoutePath(mgmt!)).toBe("/spaces");

    expect(clampSpacesRoute(mgmt!, true)).toEqual({ spaceId: null, management: true });
    expect(clampSpacesRoute(mgmt!, false)).toEqual({ spaceId: null });
  });
});
