import { describe, expect, it } from "vitest";
import {
  clampLibrariesRoute,
  LIBRARIES_HOME,
  librariesRoutePath,
  parseLibrariesRoute,
  type LibrariesRoute,
} from "./libraries-route";

describe("libraries-route", () => {
  it("round-trips the index route and query params", () => {
    expect(parseLibrariesRoute([])).toEqual(LIBRARIES_HOME);
    expect(librariesRoutePath(LIBRARIES_HOME)).toBe("/libraries");

    const filtered: LibrariesRoute = { libraryId: null, q: "quarterly report", filter: "editable" };
    const path = librariesRoutePath(filtered);
    expect(path).toBe("/libraries?q=quarterly+report&filter=editable");

    const [, search = ""] = path.split("?");
    expect(parseLibrariesRoute([], `?${search}`)).toEqual(filtered);
  });

  it("omits default filter 'all' and empty query strings", () => {
    expect(parseLibrariesRoute([], "?filter=all&q=")).toEqual(LIBRARIES_HOME);
    expect(librariesRoutePath({ libraryId: null, filter: "all", q: "" })).toBe("/libraries");
    expect(parseLibrariesRoute([], "?filter=invalid")).toEqual(LIBRARIES_HOME);
  });

  it("round-trips library root and folder routes", () => {
    const libRoute: LibrariesRoute = { libraryId: "lib-1" };
    expect(librariesRoutePath(libRoute)).toBe("/libraries/lib-1");
    expect(parseLibrariesRoute(["lib-1"])).toEqual(libRoute);

    const folderRoute: LibrariesRoute = { libraryId: "lib-1", folderId: "fold-2", q: "budget" };
    const path = librariesRoutePath(folderRoute);
    expect(path).toBe("/libraries/lib-1/folder/fold-2?q=budget");
    const [, search = ""] = path.split("?");
    expect(parseLibrariesRoute(["lib-1", "folder", "fold-2"], `?${search}`)).toEqual(folderRoute);
  });

  it("round-trips document routes with version, mode, chunk, and page", () => {
    const docRoute: LibrariesRoute = {
      libraryId: "lib-1",
      docId: "doc-42",
      versionId: "ver-3",
      mode: "edit",
      chunk: 0,
      page: 5,
    };
    const path = librariesRoutePath(docRoute);
    expect(path).toBe("/libraries/lib-1/doc/doc-42?v=ver-3&mode=edit&chunk=0&page=5");

    const [, search = ""] = path.split("?");
    expect(parseLibrariesRoute(["lib-1", "doc", "doc-42"], `?${search}`)).toEqual(docRoute);
  });

  it("ignores invalid numeric query params and default view mode", () => {
    expect(parseLibrariesRoute(["lib-1", "doc", "doc-9"], "?mode=view&chunk=-1&page=0")).toEqual({
      libraryId: "lib-1",
      docId: "doc-9",
    });
    expect(librariesRoutePath({ libraryId: "lib-1", docId: "doc-9", mode: "view", chunk: null, page: null })).toBe(
      "/libraries/lib-1/doc/doc-9",
    );
  });

  it("returns null for malformed sub-paths", () => {
    expect(parseLibrariesRoute(["lib-1", "unknown", "x"])).toBeNull();
    expect(parseLibrariesRoute(["lib-1", "folder"])).toBeNull();
    expect(parseLibrariesRoute(["lib-1", "doc"])).toBeNull();
    expect(parseLibrariesRoute(["lib-1", "doc", "doc-1", "extra"])).toBeNull();
  });

  it("handles Control Center management flag and admin clamping", () => {
    const mgmt = parseLibrariesRoute([], "", true);
    expect(mgmt).toEqual({ libraryId: null, management: true });
    expect(librariesRoutePath(mgmt!)).toBe("/libraries");

    expect(clampLibrariesRoute(mgmt!, true)).toEqual({ libraryId: null, management: true });
    expect(clampLibrariesRoute(mgmt!, false)).toEqual({ libraryId: null });
  });
});
