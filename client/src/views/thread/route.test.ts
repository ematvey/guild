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
import { applyRoutePatch, canonicalRoute, chatRoutePath, isOrgRoute, parseChatRoute, previewQuery } from "./route";
import { routePath } from "./hooks/use-thread-route";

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
    expect(toProjects.projectsTab).toBeUndefined();

    const toShared = applyRoutePatch(toProjects, { projectsTab: "shared" });
    expect(toShared.projectsPage).toBe(true);
    expect(toShared.projectsTab).toBe("shared");

    const toArchived = applyRoutePatch(toShared, { projectsTab: "archived" });
    expect(toArchived.projectsPage).toBe(true);
    expect(toArchived.projectsTab).toBe("archived");

    const backToAll = applyRoutePatch(toArchived, { projectsTab: "all" });
    expect(backToAll.projectsPage).toBe(true);
    expect(backToAll.projectsTab).toBeUndefined();
  });

  it("parses /projects, /projects/shared, and /projects/archived into URL route state", () => {
    const all = parseChatRoute("/projects");
    expect(all.projectsPage).toBe(true);
    expect(all.projectsTab).toBeUndefined();

    const shared = parseChatRoute("/projects/shared");
    expect(shared.projectsPage).toBe(true);
    expect(shared.projectsTab).toBe("shared");

    const archived = parseChatRoute("/projects/archived");
    expect(archived.projectsPage).toBe(true);
    expect(archived.projectsTab).toBe("archived");
  });
});

describe("legacy project workspace URL redirect", () => {
  it("resolves /project/<id>/workspace paths to the project home route", () => {
    const root = parseChatRoute("/project/p-1/workspace");
    expect(root.projectId).toBe("p-1");
    expect(root.chatId).toBeNull();
    expect(root.newChat).toBe(false);

    const doc = parseChatRoute("/project/p-1/workspace/doc/d-3", "?v=v2");
    expect(doc.projectId).toBe("p-1");
    expect(doc.chatId).toBeNull();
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

describe("first-class tasks routing", () => {
  it("parses and serializes /tasks and /tasks/<task_id>", () => {
    const root = parseChatRoute("/tasks");
    expect(root.tasksPage).toBe(true);
    expect(root.tasksTaskId).toBeUndefined();
    expect(routePath(root)).toBe("/tasks");

    const detail = parseChatRoute("/tasks/task-42");
    expect(detail.tasksPage).toBe(true);
    expect(detail.tasksTaskId).toBe("task-42");
    expect(routePath(detail)).toBe("/tasks/task-42");

    const closed = applyRoutePatch(detail, { tasksPage: true, tasksTaskId: null });
    expect(closed.tasksPage).toBe(true);
    expect(closed.tasksTaskId).toBeUndefined();
    expect(routePath(closed)).toBe("/tasks");

    const toChat = applyRoutePatch(detail, { chatId: "c1" });
    expect(toChat.tasksPage).toBeUndefined();
    expect(toChat.tasksTaskId).toBeUndefined();
    expect(toChat.chatId).toBe("c1");
  });

  it("parses and serializes /project/<id>/tasks and /project/<id>/tasks/<task_id>", () => {
    const projTasks = parseChatRoute("/project/proj-1/tasks");
    expect(projTasks.projectId).toBe("proj-1");
    expect(projTasks.projectView).toBe("tasks");
    expect(projTasks.projectTaskId).toBeUndefined();
    expect(routePath(projTasks)).toBe("/project/proj-1/tasks");

    const projTaskDetail = parseChatRoute("/project/proj-1/tasks/task-9");
    expect(projTaskDetail.projectId).toBe("proj-1");
    expect(projTaskDetail.projectView).toBe("tasks");
    expect(projTaskDetail.projectTaskId).toBe("task-9");
    expect(routePath(projTaskDetail)).toBe("/project/proj-1/tasks/task-9");

    // Switching back to Overview drops projectView and projectTaskId.
    const overview = applyRoutePatch(projTaskDetail, { projectId: "proj-1", projectView: "overview", projectTaskId: null });
    expect(overview.projectId).toBe("proj-1");
    expect(overview.projectView).toBeUndefined();
    expect(overview.projectTaskId).toBeUndefined();
    expect(routePath(overview)).toBe("/project/proj-1");

    // Switching to another project resets projectView and projectTaskId.
    const otherProj = applyRoutePatch(projTaskDetail, { projectId: "proj-2" });
    expect(otherProj.projectId).toBe("proj-2");
    expect(otherProj.projectView).toBeUndefined();
    expect(otherProj.projectTaskId).toBeUndefined();
  });
});
