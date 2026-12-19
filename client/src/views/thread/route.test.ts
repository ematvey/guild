// The preview pane is address state: a file opens at its own URL, and
// leaving the thread closes it.
import { describe, expect, it } from "vitest";
import { parseGuildDocCitation } from "../markdown";
import { LIBRARIES_HOME } from "../libraries/libraries-route";
import { detectLibraryMention } from "./hooks/use-composer";
import { applyRoutePatch, canonicalRoute, chatRoutePath, isOrgRoute, parseChatRoute, previewQuery } from "./route";

describe("preview pane in the address", () => {
  const id = "018f2c4e-0000-7000-8000-000000000001";
  it("parses the open file and the full-screen flag", () => {
    const route = parseChatRoute("/thread/c1", `?preview=attachment:${id}&full=1`);
    expect(route.preview).toEqual({ kind: "attachment", id });
    expect(route.previewFull).toBe(true);
  });

  it("parses and serializes library_doc previews with chunk and page anchors", () => {
    const route = parseChatRoute("/thread/c1", `?preview=library_doc:${id}&chunk=2&page=4`);
    expect(route.preview).toEqual({ kind: "library_doc", id, chunk: 2, page: 4 });
    expect(previewQuery(route)).toBe(`preview=library_doc%3A${id}&chunk=2&page=4`);

    const bare = parseChatRoute("/thread/c1", `?preview=library_doc:${id}`);
    expect(bare.preview).toEqual({ kind: "library_doc", id });
    expect(previewQuery(bare)).toBe(`preview=library_doc%3A${id}`);
  });

  it("ignores a malformed value and an unknown kind", () => {
    expect(parseChatRoute("/thread/c1", "?preview=attachment:not-an-id").preview).toBeUndefined();
    expect(parseChatRoute("/thread/c1", "?preview=other:" + id).preview).toBeUndefined();
    expect(parseChatRoute("/thread/c1", "?preview=attachment").preview).toBeUndefined();
  });

  it("has no pane without an open thread", () => {
    expect(parseChatRoute("/chats", `?preview=attachment:${id}`).preview).toBeUndefined();
  });

  it("drops the pane when the navigation leaves the thread", () => {
    const route = parseChatRoute("/thread/c1", `?preview=artifact:${id}`);
    expect(applyRoutePatch(route, { chatId: null }).preview).toBeNull();
    expect(applyRoutePatch(route, { chatId: "c2" }).preview).toBeNull();
    expect(applyRoutePatch(route, { previewFull: true }).preview).toEqual({ kind: "artifact", id });
  });
});

describe("libraries routing", () => {
  it("parses /libraries, document routes, and /org/libraries management routes", () => {
    const root = parseChatRoute("/libraries");
    expect(root.libraries).toEqual(LIBRARIES_HOME);
    expect(isOrgRoute(root)).toBe(false);

    const doc = parseChatRoute("/libraries/lib-1/doc/doc-2", "?chunk=3&page=7");
    expect(doc.libraries).toEqual({ libraryId: "lib-1", docId: "doc-2", chunk: 3, page: 7 });
    expect(
      chatRoutePath(null, null, null, null, "chats", null, null, false, null, doc.usage, null, doc.libraries ?? null),
    ).toBe("/libraries/lib-1/doc/doc-2?chunk=3&page=7");

    const org = parseChatRoute("/org/libraries");
    expect(org.libraries).toEqual({ libraryId: null, management: true });
    expect(isOrgRoute(org)).toBe(true);
    expect(canonicalRoute(org, { role: "member", hasEngine: false, pathname: "/libraries" })).toEqual({
      libraries: { libraryId: null },
    });
  });

  it("replaces other surfaces when opening libraries and clears libraries when navigating away", () => {
    const thread = parseChatRoute("/thread/c1", "?preview=attachment:018f2c4e-0000-7000-8000-000000000001");
    const lib = applyRoutePatch(thread, { libraries: { libraryId: "lib-1" } });
    expect(lib.libraries).toEqual({ libraryId: "lib-1" });
    expect(lib.chatId).toBeNull();
    expect(lib.preview).toBeNull();

    const backToChat = applyRoutePatch(lib, { chatId: "c2" });
    expect(backToChat.libraries).toBeUndefined();
    expect(backToChat.chatId).toBe("c2");

    const toProjects = applyRoutePatch(lib, { projectsPage: true });
    expect(toProjects.libraries).toBeUndefined();
    expect(toProjects.projectsPage).toBe(true);
  });
});

describe("parseGuildDocCitation", () => {
  const id = "018f2c4e-0000-7000-8000-000000000001";

  it("parses valid guild-doc:// citations with optional chunk and page", () => {
    expect(parseGuildDocCitation(`guild-doc://${id}?chunk=2&page=4`)).toEqual({ id, chunk: 2, page: 4 });
    expect(parseGuildDocCitation(`guild-doc://${id}?chunk=0`)).toEqual({ id, chunk: 0 });
    expect(parseGuildDocCitation(`guild-doc://${id}`)).toEqual({ id });
  });

  it("rejects non-citation or malformed URIs", () => {
    expect(parseGuildDocCitation("https://example.com")).toBeNull();
    expect(parseGuildDocCitation("guild-doc://not-a-uuid")).toBeNull();
    expect(parseGuildDocCitation(undefined)).toBeNull();
  });
});

describe("detectLibraryMention", () => {
  it("detects @ mentions at start or after whitespace and ignores emails", () => {
    expect(detectLibraryMention("@", 1)).toEqual({ start: 0, end: 1, query: "" });
    expect(detectLibraryMention("check @eng", 10)).toEqual({ start: 6, end: 10, query: "eng" });
    expect(detectLibraryMention("email alice@example.com", 23)).toBeNull();
    expect(detectLibraryMention("check @eng ", 11)).toBeNull();
    expect(detectLibraryMention("/skill", 6)).toBeNull();
  });
});
