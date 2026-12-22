// The preview pane is address state: a file opens at its own URL, and
// leaving the thread closes it.
import { describe, expect, it } from "vitest";
import { parseSpaceDocCitation } from "../markdown";
import { SPACES_HOME } from "../spaces/spaces-route";
import {
  detectSpaceMention,
  extractSpaceRefsFromPrompt,
  findInlineSpaceMentions,
  type MentionableSpace,
  type PickedSpaceMention,
} from "./hooks/use-composer";
import {
  applyRoutePatch,
  canonicalRoute,
  canonicalSurfacePath,
  chatRoutePath,
  isOrgRoute,
  parseChatRoute,
  previewQuery,
} from "./route";

describe("preview pane in the address", () => {
  const id = "018f2c4e-0000-7000-8000-000000000001";
  it("parses the open file and the full-screen flag", () => {
    const route = parseChatRoute("/thread/c1", `?preview=attachment:${id}&full=1`);
    expect(route.preview).toEqual({ kind: "attachment", id });
    expect(route.previewFull).toBe(true);
  });

  it("parses and serializes space_doc previews with chunk and page anchors", () => {
    const route = parseChatRoute("/thread/c1", `?preview=space_doc:${id}&chunk=2&page=4`);
    expect(route.preview).toEqual({ kind: "space_doc", id, chunk: 2, page: 4 });
    expect(previewQuery(route)).toBe(`preview=space_doc%3A${id}&chunk=2&page=4`);

    const bare = parseChatRoute("/thread/c1", `?preview=space_doc:${id}`);
    expect(bare.preview).toEqual({ kind: "space_doc", id });
    expect(previewQuery(bare)).toBe(`preview=space_doc%3A${id}`);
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

describe("spaces routing", () => {
  it("parses /spaces, document routes, and /org/spaces management routes", () => {
    const root = parseChatRoute("/spaces");
    expect(root.spaces).toEqual(SPACES_HOME);
    expect(isOrgRoute(root)).toBe(false);

    const doc = parseChatRoute("/spaces/sp-1/doc/doc-2", "?chunk=3&page=7");
    expect(doc.spaces).toEqual({ spaceId: "sp-1", docId: "doc-2", chunk: 3, page: 7 });
    expect(
      chatRoutePath(null, null, null, null, "chats", null, null, false, null, doc.usage, null, doc.spaces ?? null),
    ).toBe("/spaces/sp-1/doc/doc-2?chunk=3&page=7");

    const org = parseChatRoute("/org/spaces");
    expect(org.spaces).toEqual({ spaceId: null, management: true });
    expect(isOrgRoute(org)).toBe(true);
    expect(canonicalRoute(org, { role: "member", hasEngine: false, pathname: "/spaces" })).toEqual({
      spaces: { spaceId: null },
    });
  });

  it("replaces other surfaces when opening spaces and clears spaces when navigating away", () => {
    const thread = parseChatRoute("/thread/c1", "?preview=attachment:018f2c4e-0000-7000-8000-000000000001");
    const sp = applyRoutePatch(thread, { spaces: { spaceId: "sp-1" } });
    expect(sp.spaces).toEqual({ spaceId: "sp-1" });
    expect(sp.chatId).toBeNull();
    expect(sp.preview).toBeNull();

    const backToChat = applyRoutePatch(sp, { chatId: "c2" });
    expect(backToChat.spaces).toBeUndefined();
    expect(backToChat.chatId).toBe("c2");

    const toProjects = applyRoutePatch(sp, { projectsPage: true });
    expect(toProjects.spaces).toBeUndefined();
    expect(toProjects.projectsPage).toBe(true);
  });
});

describe("project workspace routing", () => {
  it("parses and serializes /project/<id>/workspace, folder, and doc routes", () => {
    const root = parseChatRoute("/project/p-1/workspace");
    expect(root.projectId).toBe("p-1");
    expect(root.chatId).toBeNull();
    expect(root.projectWorkspace).toEqual({});
    expect(
      chatRoutePath(
        root.chatId,
        root.projectId,
        root.overlay,
        root.skills,
        root.tab,
        root.settingsSection,
        root.settingsDetail,
        root.newChat,
        root.agents,
        root.usage,
        root.apps ?? null,
        root.spaces ?? null,
        root.projectWorkspace ?? null,
      ),
    ).toBe("/project/p-1/workspace");

    const folder = parseChatRoute("/project/p-1/workspace/folder/f-2");
    expect(folder.projectWorkspace).toEqual({ folderId: "f-2" });
    expect(
      chatRoutePath(
        null,
        "p-1",
        null,
        null,
        "chats",
        null,
        null,
        false,
        null,
        folder.usage,
        null,
        null,
        folder.projectWorkspace ?? null,
      ),
    ).toBe("/project/p-1/workspace/folder/f-2");

    const doc = parseChatRoute("/project/p-1/workspace/doc/d-3", "?v=v2&mode=edit&chunk=4&page=2&panel=chunks");
    expect(doc.projectWorkspace).toEqual({
      docId: "d-3",
      versionId: "v2",
      mode: "edit",
      chunk: 4,
      page: 2,
      panel: "chunks",
    });
    expect(
      chatRoutePath(
        null,
        "p-1",
        null,
        null,
        "chats",
        null,
        null,
        false,
        null,
        doc.usage,
        null,
        null,
        doc.projectWorkspace ?? null,
      ),
    ).toBe("/project/p-1/workspace/doc/d-3?v=v2&mode=edit&chunk=4&page=2&panel=chunks");

    // canonicalSurfacePath keeps valid project workspace paths and normalizes malformed trailing segments.
    expect(canonicalSurfacePath(doc, "/project/p-1/workspace/doc/d-3")).toBeNull();
    const malformed = parseChatRoute("/project/p-1/workspace/unknown/extra");
    expect(canonicalSurfacePath(malformed, "/project/p-1/workspace/unknown/extra")).toBe("/project/p-1/workspace");
    expect(
      canonicalRoute(malformed, { role: "member", hasEngine: false, pathname: "/project/p-1/workspace/unknown/extra" }),
    ).toEqual({});

    // ?deleted=1 round-trips across project workspace root, folder, and document routes.
    const rootDeleted = parseChatRoute("/project/p-1/workspace", "?deleted=1");
    expect(rootDeleted.projectWorkspace).toEqual({ showDeleted: true });
    expect(
      chatRoutePath(
        null,
        "p-1",
        null,
        null,
        "chats",
        null,
        null,
        false,
        null,
        rootDeleted.usage,
        null,
        null,
        rootDeleted.projectWorkspace ?? null,
      ),
    ).toBe("/project/p-1/workspace?deleted=1");

    const folderDeleted = parseChatRoute("/project/p-1/workspace/folder/f-2", "?deleted=1");
    expect(folderDeleted.projectWorkspace).toEqual({ folderId: "f-2", showDeleted: true });
    expect(
      chatRoutePath(
        null,
        "p-1",
        null,
        null,
        "chats",
        null,
        null,
        false,
        null,
        folderDeleted.usage,
        null,
        null,
        folderDeleted.projectWorkspace ?? null,
      ),
    ).toBe("/project/p-1/workspace/folder/f-2?deleted=1");

    const docDeleted = parseChatRoute("/project/p-1/workspace/doc/d-3", "?panel=history&deleted=1");
    expect(docDeleted.projectWorkspace).toEqual({ docId: "d-3", panel: "history", showDeleted: true });
    expect(
      chatRoutePath(
        null,
        "p-1",
        null,
        null,
        "chats",
        null,
        null,
        false,
        null,
        docDeleted.usage,
        null,
        null,
        docDeleted.projectWorkspace ?? null,
      ),
    ).toBe("/project/p-1/workspace/doc/d-3?panel=history&deleted=1");
  });

  it("clears projectWorkspace when leaving the project or opening a chat/new chat", () => {
    const ws = parseChatRoute("/project/p-1/workspace/doc/d-1");
    expect(ws.projectWorkspace).toEqual({ docId: "d-1" });

    // Switching to another workspace doc keeps projectWorkspace.
    const nextDoc = applyRoutePatch(ws, { projectWorkspace: { docId: "d-2" } });
    expect(nextDoc.projectId).toBe("p-1");
    expect(nextDoc.projectWorkspace).toEqual({ docId: "d-2" });

    // Opening a chat or new chat clears projectWorkspace.
    expect(applyRoutePatch(ws, { chatId: "c-1", projectId: "p-1" }).projectWorkspace).toBeUndefined();
    expect(applyRoutePatch(ws, { chatId: null, projectId: "p-1", newChat: true }).projectWorkspace).toBeUndefined();

    // Switching to another project or closing workspace clears projectWorkspace.
    expect(applyRoutePatch(ws, { projectId: "p-2" }).projectWorkspace).toBeUndefined();
    expect(applyRoutePatch(ws, { projectWorkspace: null }).projectWorkspace).toBeUndefined();
    expect(applyRoutePatch(ws, { spaces: SPACES_HOME }).projectWorkspace).toBeUndefined();
  });
});

describe("parseSpaceDocCitation", () => {
  const spaceId = "018f2c4e-0000-7000-8000-000000000009";
  const projectId = "018f2c4e-0000-7000-8000-00000000000a";
  const id = "018f2c4e-0000-7000-8000-000000000001";

  it("parses relative Space and Project workspace document URLs with optional chunk and page", () => {
    expect(parseSpaceDocCitation(`/spaces/${spaceId}/doc/${id}?chunk=2&page=4`)).toEqual({
      id,
      spaceId,
      chunk: 2,
      page: 4,
    });
    expect(parseSpaceDocCitation(`/spaces/${spaceId}/doc/${id}?chunk=0`)).toEqual({ id, spaceId, chunk: 0 });
    expect(parseSpaceDocCitation(`/spaces/${spaceId}/doc/${id}`)).toEqual({ id, spaceId });
    expect(parseSpaceDocCitation(`/project/${projectId}/workspace/doc/${id}?chunk=1&page=3`)).toEqual({
      id,
      projectId,
      chunk: 1,
      page: 3,
    });
  });

  it("parses absolute URLs matching Space document paths", () => {
    const origin =
      typeof window !== "undefined" && window.location?.origin ? window.location.origin : "https://guild.example.com";
    expect(parseSpaceDocCitation(`${origin}/spaces/${spaceId}/doc/${id}?page=5`)).toEqual({
      id,
      spaceId,
      page: 5,
    });
    expect(parseSpaceDocCitation(`${origin}/project/${projectId}/workspace/doc/${id}`)).toEqual({
      id,
      projectId,
    });
  });

  it("rejects non-citation, cross-origin, or malformed URLs", () => {
    expect(parseSpaceDocCitation("https://example.com")).toBeNull();
    expect(parseSpaceDocCitation(`/spaces/not-a-uuid/doc/${id}`)).toBeNull();
    expect(parseSpaceDocCitation(`/spaces/${spaceId}/doc/not-a-uuid`)).toBeNull();
    expect(parseSpaceDocCitation(`//guild.example.com/spaces/${spaceId}/doc/${id}`)).toBeNull();
    expect(parseSpaceDocCitation(undefined)).toBeNull();
  });
});

describe("detectSpaceMention & inline mention extraction", () => {
  it("detects @ mentions at start or after whitespace and ignores emails", () => {
    expect(detectSpaceMention("@", 1)).toEqual({ start: 0, end: 1, query: "" });
    expect(detectSpaceMention("check @eng", 10)).toEqual({ start: 6, end: 10, query: "eng" });
    expect(detectSpaceMention("email alice@example.com", 23)).toBeNull();
    expect(detectSpaceMention("check @eng ", 11)).toBeNull();
    expect(detectSpaceMention("/skill", 6)).toBeNull();
  });

  it("matches longest names first on word boundaries and extracts deduplicated SpaceRefs", () => {
    const items: MentionableSpace[] = [
      { id: "s1", name: "Docs", kind: "space" },
      { id: "s2", name: "Docs Archive", kind: "space" },
      { id: "p1", name: "Q3 Launch", kind: "project" },
    ];
    const prompt = "Compare @Docs Archive with @Q3 Launch, not @Docker or alice@Docs, plus (@Docs).";
    const matches = findInlineSpaceMentions(prompt, items);
    expect(matches.map((m) => ({ text: prompt.slice(m.start, m.end), id: m.item.id }))).toEqual([
      { text: "@Docs Archive", id: "s2" },
      { text: "@Q3 Launch", id: "p1" },
      { text: "@Docs", id: "s1" },
    ]);
    expect(extractSpaceRefsFromPrompt(`${prompt} Also @Q3 Launch again.`, items)).toEqual([
      { kind: "space", id: "s2", label: "Docs Archive" },
      { kind: "space", id: "p1", label: "Q3 Launch" },
      { kind: "space", id: "s1", label: "Docs" },
    ]);
  });

  it("preserves exact picked resource ID when a Space and Project share the same display name", () => {
    const items: MentionableSpace[] = [
      { id: "space-research", name: "Research", kind: "space" },
      { id: "project-research-space", name: "Research", kind: "project", projectId: "proj-1" },
    ];

    // Picking the 2nd "Research" (Project) resolves to its exact space ID instead of the 1st catalog entry.
    const pickedProjectOnly: PickedSpaceMention[] = [
      { spaceId: "project-research-space", name: "Research", kind: "project", projectId: "proj-1" },
    ];
    expect(extractSpaceRefsFromPrompt("Summarize @Research notes", items, pickedProjectOnly)).toEqual([
      { kind: "space", id: "project-research-space", label: "Research" },
    ]);

    // Picking both attaches both distinct space IDs in order.
    const pickedBoth: PickedSpaceMention[] = [
      { spaceId: "project-research-space", name: "Research", kind: "project", projectId: "proj-1" },
      { spaceId: "space-research", name: "Research", kind: "space" },
    ];
    expect(extractSpaceRefsFromPrompt("Compare @Research and @Research", items, pickedBoth)).toEqual([
      { kind: "space", id: "project-research-space", label: "Research" },
      { kind: "space", id: "space-research", label: "Research" },
    ]);

    // Manually typed mention with no picked entry falls back to catalog lookup.
    expect(extractSpaceRefsFromPrompt("Check @Research", items, [])).toEqual([
      { kind: "space", id: "space-research", label: "Research" },
    ]);
  });
});
