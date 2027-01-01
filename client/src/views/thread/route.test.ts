// The preview pane is address state: a file opens at its own URL, and
// leaving the thread closes it.
import { describe, expect, it } from "vitest";
import { MD_CLASS, MESSAGE_BODY_CLASS, parseInternalGuildPath, parseSpaceDocCitation } from "../markdown";
import { SPACES_HOME } from "../spaces/spaces-route";
import {
  detectSpaceMention,
  extractSpaceRefsFromPrompt,
  findInlineSpaceMentions,
  type MentionableSpace,
  type PickedSpaceMention,
} from "./hooks/use-composer";
import {
  CHAT_ROOT,
  applyRoutePatch,
  canonicalRoute,
  chatRoutePath,
  isOrgRoute,
  parseChatRoute,
  previewQuery,
} from "./route";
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
    const overview = applyRoutePatch(projTaskDetail, {
      projectId: "proj-1",
      projectView: "overview",
      projectTaskId: null,
    });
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

describe("hash-based message deep-linking", () => {
  it("parses #msg-<seq> and #<seq> hashes, falls back to ?seq=, and serializes to #msg-<seq>", () => {
    const byMsgHash = parseChatRoute("/thread/c1", "", "#msg-15");
    expect(byMsgHash.messageSeq).toBe(15);
    expect(routePath(byMsgHash)).toBe("/thread/c1#msg-15");

    const byNumericHash = parseChatRoute("/thread/c1", "", "#27");
    expect(byNumericHash.messageSeq).toBe(27);
    expect(routePath(byNumericHash)).toBe("/thread/c1#msg-27");

    const bySequenceQuery = parseChatRoute("/thread/c1", "?seq=8", "");
    expect(bySequenceQuery.messageSeq).toBe(8);
    expect(routePath(bySequenceQuery)).toBe("/thread/c1#msg-8");

    // Hash takes precedence over legacy ?seq=.
    expect(parseChatRoute("/thread/c1", "?seq=8", "#msg-19").messageSeq).toBe(19);

    // Non-positive or malformed hashes are ignored.
    expect(parseChatRoute("/thread/c1", "", "#msg-0").messageSeq).toBeUndefined();
    expect(parseChatRoute("/thread/c1", "", "#comment-abc").messageSeq).toBeUndefined();
    expect(parseChatRoute("/chats", "", "#msg-15").messageSeq).toBeUndefined();
  });
});

describe("rail tabs, boards, board settings, and filter URL state", () => {
  it("maps every rail tab to an unambiguous round-trip URL", () => {
    const cases: Array<{ path: string; expected: string }> = [
      { path: "/chats", expected: "/chats" },
      { path: "/channels", expected: "/channels" },
      { path: "/tasks", expected: "/tasks" },
      { path: "/work", expected: "/tasks" },
      { path: "/agents", expected: "/agents" },
      { path: "/agents/research-lead", expected: "/agents/research-lead" },
      { path: "/agents/swarm:sw-1", expected: "/agents/swarm%3Asw-1" },
      { path: "/spaces", expected: "/spaces" },
      { path: "/apps", expected: "/apps" },
      { path: "/skills", expected: "/skills" },
      { path: "/attention", expected: "/attention" },
      { path: "/connections", expected: "/connections" },
      { path: "/settings/account", expected: "/settings/account" },
    ];
    for (const { path, expected } of cases) {
      const parsed = parseChatRoute(path);
      const serialized = routePath(parsed);
      expect(serialized).toBe(expected);
      // Reloading the serialized URL produces the exact same route state.
      const [rePathname, reSearch = ""] = serialized.split("?");
      expect(parseChatRoute(rePathname!, reSearch ? `?${reSearch}` : "")).toEqual(parsed);
    }
    expect(parseChatRoute("/work").tasksPage).toBe(true);
  });

  it("parses and round-trips boards, board tasks, board settings, and column selection", () => {
    const board = parseChatRoute("/boards/board-1");
    expect(board.tasksPage).toBe(true);
    expect(board.tasksBoardId).toBe("board-1");
    expect(board.tasksBoardSettings).toBeUndefined();
    expect(routePath(board)).toBe("/boards/board-1");

    // Legacy `/tasks?board=<id>` parses to the same board route and canonicalizes to `/boards/<id>`.
    const legacyBoard = parseChatRoute("/tasks", "?board=board-1");
    expect(legacyBoard.tasksPage).toBe(true);
    expect(legacyBoard.tasksBoardId).toBe("board-1");
    expect(routePath(legacyBoard)).toBe("/boards/board-1");

    const boardTask = parseChatRoute("/boards/board-1/tasks/task-7");
    expect(boardTask.tasksPage).toBe(true);
    expect(boardTask.tasksBoardId).toBe("board-1");
    expect(boardTask.tasksTaskId).toBe("task-7");
    expect(routePath(boardTask)).toBe("/boards/board-1/tasks/task-7");

    const boardSettings = parseChatRoute("/boards/board-1/settings");
    expect(boardSettings.tasksPage).toBe(true);
    expect(boardSettings.tasksBoardId).toBe("board-1");
    expect(boardSettings.tasksBoardSettings).toBe(true);
    expect(boardSettings.tasksBoardSettingsColumn).toBeUndefined();
    expect(routePath(boardSettings)).toBe("/boards/board-1/settings");

    const boardSettingsCol = parseChatRoute("/boards/board-1/settings/needs_review");
    expect(boardSettingsCol.tasksPage).toBe(true);
    expect(boardSettingsCol.tasksBoardId).toBe("board-1");
    expect(boardSettingsCol.tasksBoardSettings).toBe(true);
    expect(boardSettingsCol.tasksBoardSettingsColumn).toBe("needs_review");
    expect(routePath(boardSettingsCol)).toBe("/boards/board-1/settings/needs_review");

    // Opening settings drops open taskId; switching boards drops settings & column.
    const settingsFromTask = applyRoutePatch(boardTask, {
      tasksPage: true,
      tasksBoardId: "board-1",
      tasksBoardSettings: true,
      tasksBoardSettingsColumn: "in_progress",
    });
    expect(settingsFromTask.tasksTaskId).toBeUndefined();
    expect(routePath(settingsFromTask)).toBe("/boards/board-1/settings/in_progress");

    const switchedBoard = applyRoutePatch(settingsFromTask, { tasksBoardId: "board-2" });
    expect(switchedBoard.tasksBoardSettings).toBeUndefined();
    expect(switchedBoard.tasksBoardSettingsColumn).toBeUndefined();
    expect(routePath(switchedBoard)).toBe("/boards/board-2");
  });

  it("parses and round-trips view (board/list) and filter query state on tasks, boards, and project tasks", () => {
    const filteredTasks = parseChatRoute("/tasks", "?view=board&filter=needs_review");
    expect(filteredTasks.tasksPage).toBe(true);
    expect(filteredTasks.tasksView).toBe("board");
    expect(filteredTasks.tasksFilter).toBe("needs_review");
    expect(routePath(filteredTasks)).toBe("/tasks?view=board&filter=needs_review");

    const boardList = parseChatRoute("/boards/b1", "?view=list&filter=agents");
    expect(boardList.tasksBoardId).toBe("b1");
    expect(boardList.tasksView).toBe("list");
    expect(boardList.tasksFilter).toBe("agents");
    expect(routePath(boardList)).toBe("/boards/b1?view=list&filter=agents");

    const projTasksBoard = parseChatRoute("/project/p1/tasks", "?view=board&filter=active");
    expect(projTasksBoard.projectId).toBe("p1");
    expect(projTasksBoard.projectView).toBe("tasks");
    expect(projTasksBoard.tasksView).toBe("board");
    expect(projTasksBoard.tasksFilter).toBe("active");
    expect(routePath(projTasksBoard)).toBe("/project/p1/tasks?view=board&filter=active");

    // Resetting filter to "all" drops the filter param while keeping view.
    const clearedFilter = applyRoutePatch(filteredTasks, { tasksFilter: "all" });
    expect(clearedFilter.tasksFilter).toBeUndefined();
    expect(clearedFilter.tasksView).toBe("board");
    expect(routePath(clearedFilter)).toBe("/tasks?view=board");
  });

  it("parses and round-trips Attention / Inbox filter tabs", () => {
    const tasksOnly = parseChatRoute("/attention", "?filter=tasks");
    expect(tasksOnly.attentionPage).toBe(true);
    expect(tasksOnly.attentionFilter).toBe("tasks");
    expect(routePath(tasksOnly)).toBe("/attention?filter=tasks");

    const itemWithFilter = parseChatRoute("/attention/task%3A42", "?filter=mentions");
    expect(itemWithFilter.attentionPage).toBe(true);
    expect(itemWithFilter.attentionItemKey).toBe("task:42");
    expect(itemWithFilter.attentionFilter).toBe("mentions");
    expect(routePath(itemWithFilter)).toBe("/attention/task%3A42?filter=mentions");

    const resetAll = applyRoutePatch(itemWithFilter, { attentionFilter: "all" });
    expect(resetAll.attentionFilter).toBeUndefined();
    expect(routePath(resetAll)).toBe("/attention/task%3A42");
  });

  it("cleanly clears previous surface state when switching between rail sections", () => {
    const onSpaces = parseChatRoute("/spaces/sp-1");
    const toAgents = applyRoutePatch(onSpaces, { agentsPage: true, agentsProfileId: null });
    expect(toAgents.agentsPage).toBe(true);
    expect(toAgents.spaces).toBeUndefined();
    expect(routePath(toAgents)).toBe("/agents");

    const toWork = applyRoutePatch(toAgents, { tasksPage: true });
    expect(toWork.tasksPage).toBe(true);
    expect(toWork.agentsPage).toBeUndefined();
    expect(routePath(toWork)).toBe("/tasks");

    const toChannels = applyRoutePatch(toWork, { channels: { channelId: "ch-1" } });
    expect(toChannels.channels?.channelId).toBe("ch-1");
    expect(toChannels.tasksPage).toBeUndefined();
    expect(routePath(toChannels)).toBe("/channels/ch-1");

    const toChats = applyRoutePatch(toChannels, { chatId: null, tab: "chats" });
    expect(toChats.channels).toBeUndefined();
    expect(routePath(toChats)).toBe("/chats");
  });

  it("models #msg-*, #comment-*, and #event-* hash targets and preserves them across non-entity patches", () => {
    const channelMsg = parseChatRoute("/channels/ch-1", "", "#msg-m42");
    expect(channelMsg.hashTarget).toEqual({ kind: "msg", value: "m42" });
    expect(routePath(channelMsg)).toBe("/channels/ch-1#msg-m42");

    // Toggling Cmd+K search preserves #msg-m42 on channels.
    const withSearch = applyRoutePatch(channelMsg, { searchOpen: true });
    expect(withSearch.hashTarget).toEqual({ kind: "msg", value: "m42" });
    expect(routePath(withSearch)).toBe("/channels/ch-1?search=1#msg-m42");

    const closedSearch = applyRoutePatch(withSearch, { searchOpen: false });
    expect(closedSearch.hashTarget).toEqual({ kind: "msg", value: "m42" });
    expect(routePath(closedSearch)).toBe("/channels/ch-1#msg-m42");

    // Switching to a different channel clears hashTarget.
    const otherChannel = applyRoutePatch(channelMsg, { channels: { channelId: "ch-2" } });
    expect(otherChannel.hashTarget).toBeUndefined();
    expect(routePath(otherChannel)).toBe("/channels/ch-2");

    // Task comment & event hashes survive view/filter changes and search toggles, and clear on task change or null patch.
    const taskComment = parseChatRoute("/boards/b1/tasks/t1", "", "#comment-c99");
    expect(taskComment.hashTarget).toEqual({ kind: "comment", value: "c99" });
    expect(routePath(taskComment)).toBe("/boards/b1/tasks/t1#comment-c99");

    const filtered = applyRoutePatch(taskComment, { tasksView: "list", tasksFilter: "active" });
    expect(filtered.hashTarget).toEqual({ kind: "comment", value: "c99" });
    expect(routePath(filtered)).toBe("/boards/b1/tasks/t1?view=list&filter=active#comment-c99");

    const clearedExplicit = applyRoutePatch(filtered, { hashTarget: null });
    expect(clearedExplicit.hashTarget).toBeUndefined();
    expect(routePath(clearedExplicit)).toBe("/boards/b1/tasks/t1?view=list&filter=active");

    const otherTask = applyRoutePatch(taskComment, { tasksTaskId: "t2" });
    expect(otherTask.hashTarget).toBeUndefined();
    expect(routePath(otherTask)).toBe("/boards/b1/tasks/t2");

    const taskEvent = parseChatRoute("/tasks/t1", "", "#event-e7");
    expect(taskEvent.hashTarget).toEqual({ kind: "event", value: "e7" });
    expect(routePath(taskEvent)).toBe("/tasks/t1#event-e7");
  });

  it("canonicalizes legacy aliases (/task/<id>, /inbox, /boards/new, /agents/<id>/routines)", () => {
    const singularTask = parseChatRoute("/task/t-55", "", "#comment-c12");
    expect(singularTask.tasksPage).toBe(true);
    expect(singularTask.tasksTaskId).toBe("t-55");
    expect(singularTask.hashTarget).toEqual({ kind: "comment", value: "c12" });
    expect(routePath(singularTask)).toBe("/tasks/t-55#comment-c12");

    const newBoard = parseChatRoute("/boards/new");
    expect(newBoard.tasksPage).toBe(true);
    expect(newBoard.tasksBoardNew).toBe(true);
    expect(newBoard.tasksBoardId).toBeUndefined();
    expect(routePath(newBoard)).toBe("/boards/new");

    const afterCreate = applyRoutePatch(newBoard, { tasksBoardId: "b-9", tasksBoardNew: false });
    expect(afterCreate.tasksBoardNew).toBeUndefined();
    expect(routePath(afterCreate)).toBe("/boards/b-9");

    const legacyInbox = parseChatRoute("/inbox", "?filter=mentions");
    expect(legacyInbox.attentionPage).toBe(true);
    expect(legacyInbox.attentionFilter).toBe("mentions");
    expect(routePath(legacyInbox)).toBe("/attention?filter=mentions");

    const legacyInboxItem = parseChatRoute("/inbox/mention%3Am1");
    expect(legacyInboxItem.attentionPage).toBe(true);
    expect(legacyInboxItem.attentionItemKey).toBe("mention:m1");
    expect(routePath(legacyInboxItem)).toBe("/attention/mention%3Am1");

    const agentRoutines = parseChatRoute("/agents/a1/routines");
    expect(isOrgRoute(agentRoutines)).toBe(false);
    expect(agentRoutines.agents).toEqual({
      view: "agent",
      agentId: "a1",
      tab: "routines",
      personalRoutines: true,
    });
    expect(routePath(agentRoutines)).toBe("/routines/a1");
    expect(
      canonicalRoute(agentRoutines, { role: "member", hasEngine: false, pathname: "/agents/a1/routines" }),
    ).toEqual({});

    const agentRoutineRun = parseChatRoute("/agents/a1/routines/r1/runs/run-9");
    expect(isOrgRoute(agentRoutineRun)).toBe(false);
    expect(routePath(agentRoutineRun)).toBe("/routines/a1/r1/runs/run-9");
  });

  it("parses and round-trips Channel Board Settings URLs", () => {
    const chSettings = parseChatRoute("/channels/ch-1/board/settings");
    expect(chSettings.channels).toEqual({
      channelId: "ch-1",
      view: "board",
      threadRootId: null,
      taskId: null,
      settingsOpen: true,
    });
    expect(routePath(chSettings)).toBe("/channels/ch-1/board/settings");

    const chSettingsCol = parseChatRoute("/channels/ch-1/board/settings/needs_review");
    expect(chSettingsCol.channels).toEqual({
      channelId: "ch-1",
      view: "board",
      threadRootId: null,
      taskId: null,
      settingsOpen: true,
      settingsColumn: "needs_review",
    });
    expect(routePath(chSettingsCol)).toBe("/channels/ch-1/board/settings/needs_review");
  });

  it("matches all internal Guild paths in parseInternalGuildPath and keeps MD_CLASS size-agnostic", () => {
    for (const path of [
      "/task/t1#comment-c1",
      "/tasks/t1",
      "/boards/new",
      "/work",
      "/channels/ch-1#msg-m1",
      "/thread/c1#msg-5",
      "/chats/new",
      "/agents/a1/routines",
      "/project/p1/tasks/t1",
      "/projects/shared",
      "/spaces/s1",
      "/apps/app1",
      "/skills/review",
      "/routines/a1",
      "/attention",
      "/inbox",
      "/connections",
      "/settings/account",
      "/org/users",
      "/control/workspace",
      "/activity",
      "/runs/r1",
      "/traces/tr1",
      "/onboard",
      "/device",
      "/install",
    ]) {
      expect(parseInternalGuildPath(path), path).toBe(path);
    }
    expect(parseInternalGuildPath("https://example.com/external")).toBeNull();
    expect(parseInternalGuildPath("//evil.example/tasks/t1")).toBeNull();
    expect(parseInternalGuildPath("mailto:alice@example.com")).toBeNull();

    // MD_CLASS must not hardcode text-sm so callers (ProgressiveMarkdown, PreviewPane, genui) keep text-base.
    expect(MD_CLASS.split(/\s+/)).not.toContain("text-sm");
    expect(MESSAGE_BODY_CLASS).toContain("text-base");
    expect(MESSAGE_BODY_CLASS).toContain("leading-[1.85]");
  });

  it("resets tab and settingsSection when navigating from /org/* or /settings/* to top-level workspace pages", () => {
    const origins = [parseChatRoute("/org/workspace"), parseChatRoute("/settings/account")];
    const destinations = [
      {
        label: "Tasks",
        patch: { ...CHAT_ROOT, tasksPage: true, tasksBoardId: null, tasksTaskId: null },
        expectedUrl: "/tasks",
      },
      {
        label: "Boards",
        patch: { ...CHAT_ROOT, tasksPage: true, tasksBoardId: "board-1", tasksTaskId: null },
        expectedUrl: "/boards/board-1",
      },
      {
        label: "Board task",
        patch: { ...CHAT_ROOT, tasksPage: true, tasksBoardId: "board-1", tasksTaskId: "task-9" },
        expectedUrl: "/boards/board-1/tasks/task-9",
      },
      {
        label: "Agents",
        patch: { ...CHAT_ROOT, agentsPage: true, agentsProfileId: null },
        expectedUrl: "/agents",
      },
      {
        label: "Agent profile",
        patch: { ...CHAT_ROOT, agentsPage: true, agentsProfileId: "research-lead" },
        expectedUrl: "/agents/research-lead",
      },
      {
        label: "Inbox",
        patch: { ...CHAT_ROOT, attentionPage: true, attentionItemKey: null },
        expectedUrl: "/attention",
      },
      {
        label: "Projects",
        patch: { ...CHAT_ROOT, projectsPage: true },
        expectedUrl: "/projects",
      },
      {
        label: "Connections",
        patch: { ...CHAT_ROOT, connectionsPage: true, connectionDetail: null },
        expectedUrl: "/connections",
      },
    ];

    for (const origin of origins) {
      expect(origin.tab).toBe("settings");
      expect(origin.settingsSection).not.toBeNull();
      for (const { label, patch, expectedUrl } of destinations) {
        const next = applyRoutePatch(origin, patch);
        expect(next.tab, `${label} from ${routePath(origin)}`).toBe("chats");
        expect(next.settingsSection, `${label} from ${routePath(origin)}`).toBeNull();
        expect(next.settingsDetail, `${label} from ${routePath(origin)}`).toBeNull();
        expect(isOrgRoute(next), `${label} from ${routePath(origin)}`).toBe(false);
        expect(routePath(next), `${label} from ${routePath(origin)}`).toBe(expectedUrl);
      }
    }
  });

  it("clears tasksBoardNew when navigating from /boards/new to All tasks, Needs review, or Cmd+K go-tasks", () => {
    const newBoard = parseChatRoute("/boards/new");
    expect(newBoard.tasksPage).toBe(true);
    expect(newBoard.tasksBoardNew).toBe(true);

    const allTasks = applyRoutePatch(newBoard, {
      ...CHAT_ROOT,
      tasksPage: true,
      tasksBoardId: null,
      tasksTaskId: null,
      tasksBoardSettings: false,
      tasksBoardSettingsColumn: null,
      tasksFilter: null,
    });
    expect(allTasks.tasksBoardNew).toBeUndefined();
    expect(routePath(allTasks)).toBe("/tasks");

    const needsReview = applyRoutePatch(newBoard, {
      ...CHAT_ROOT,
      tasksPage: true,
      tasksBoardId: null,
      tasksTaskId: null,
      tasksBoardSettings: false,
      tasksBoardSettingsColumn: null,
      tasksFilter: "needs_review",
    });
    expect(needsReview.tasksBoardNew).toBeUndefined();
    expect(routePath(needsReview)).toBe("/tasks?filter=needs_review");

    const goTasks = applyRoutePatch(newBoard, { ...CHAT_ROOT, tasksPage: true });
    expect(goTasks.tasksBoardNew).toBeUndefined();
    expect(routePath(goTasks)).toBe("/tasks");
  });

  it("clears skills, agents, chatId, projectId, and preview when navigating to settings via tab patch", () => {
    const previewId = "018f2c4e-0000-7000-8000-000000000001";
    const origins = [
      parseChatRoute("/skills"),
      parseChatRoute("/routines/a1"),
      parseChatRoute("/thread/c1", `?preview=attachment:${previewId}`),
    ];

    for (const origin of origins) {
      const next = applyRoutePatch(origin, { tab: "settings", settingsSection: "executors" });
      expect(next.tab, `from ${routePath(origin)}`).toBe("settings");
      expect(next.settingsSection, `from ${routePath(origin)}`).toBe("executors");
      expect(next.skills, `from ${routePath(origin)}`).toBeNull();
      expect(next.agents, `from ${routePath(origin)}`).toBeNull();
      expect(next.chatId, `from ${routePath(origin)}`).toBeNull();
      expect(next.projectId, `from ${routePath(origin)}`).toBeNull();
      expect(next.preview, `from ${routePath(origin)}`).toBeNull();
      expect(routePath(next), `from ${routePath(origin)}`).toBe("/org/executors");
    }
  });
});
