import { describe, expect, it } from "vitest";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { ChatSubagentNode, ChatTree } from "../../lib/api/chats";
import { buildThreadProvenance, provenanceFromServer } from "./provenance";

function makeTask(over: Partial<ChannelTask> = {}): ChannelTask {
  return {
    id: "task-1",
    task_number: 4,
    task_key: "RES-4",
    channel_id: "ch-1",
    project_id: null,
    title: "Benchmark memory footprints",
    description: "",
    status: "in_progress",
    assignee_type: "profile",
    assignee_id: "prof-1",
    assignee_label: "Research Lead",
    swarm_instance_slug: "",
    claimed_by_type: null,
    claimed_by_id: null,
    claimed_by_label: "",
    claim_version: 0,
    parent_task_id: null,
    blocked_by_task_id: null,
    source_message_id: null,
    chat_id: "root-chat",
    position: 0,
    created_by_user_id: null,
    created_by_label: "",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...over,
  };
}

function makeTree(over: Partial<ChatTree> = {}): ChatTree {
  return {
    chat_id: "child-chat",
    type: "subagent",
    title: "research-lead-4",
    agent_id: "a1",
    agent_name: "Research Lead",
    status: "running",
    depth: 1,
    parent: { chat_id: "root-chat", title: "Research Swarm" },
    origin: { chat_id: "root-chat", title: "Research Swarm" },
    archived: false,
    deleted: false,
    own: true,
    ...over,
  };
}

describe("buildThreadProvenance", () => {
  it("walks multi-level subagentTrees and resolves linked task on root ancestor", () => {
    const nodes: ChatSubagentNode[] = [
      {
        thread_id: "t-root",
        chat_id: "root-chat",
        parent_thread_id: null,
        agent_name: "Research Swarm",
        title: "Research Swarm",
        depth: 0,
        status: "running",
      },
      {
        thread_id: "t-lead",
        chat_id: "lead-chat",
        parent_thread_id: "t-root",
        agent_name: "Research Lead",
        title: "research-lead-4",
        depth: 1,
        status: "running",
      },
      {
        thread_id: "t-eval",
        chat_id: "eval-chat",
        parent_thread_id: "t-lead",
        agent_name: "FM Evaluator",
        title: "fm-evaluator-2",
        depth: 2,
        status: "running",
      },
    ];

    const prov = buildThreadProvenance({
      chatId: "eval-chat",
      title: "fm-evaluator-2",
      childTree: makeTree({
        chat_id: "eval-chat",
        title: "fm-evaluator-2",
        agent_name: "FM Evaluator",
        depth: 2,
        parent: { chat_id: "lead-chat", title: "research-lead-4" },
        origin: { chat_id: "root-chat", title: "Research Swarm" },
      }),
      subagentTrees: { "root-chat": nodes },
      tasks: [makeTask({ board_id: "board-res" })],
      boards: [{ id: "board-res", board_key: "RES", name: "Research" }],
    });

    expect(prov).toEqual({
      board: { id: "board-res", boardKey: "RES", name: "Research" },
      task: {
        id: "task-1",
        identifier: "RES-4",
        title: "Benchmark memory footprints",
        boardId: "board-res",
        channelId: "ch-1",
        projectId: null,
      },
      swarm: null,
      ancestors: [
        { chatId: "root-chat", label: "Research Swarm" },
        { chatId: "lead-chat", label: "research-lead-4" },
      ],
      currentLabel: "fm-evaluator-2",
      subtitle: null,
    });
  });

  it("omits redundant profile display name next to instance slug", () => {
    const prov = buildThreadProvenance({
      chatId: "child-chat",
      title: "research-lead-4",
      childTree: makeTree(),
      tasks: [makeTask()],
    });

    expect(prov?.currentLabel).toBe("research-lead-4");
    expect(prov?.subtitle).toBeNull();
    expect(prov?.ancestors).toEqual([{ chatId: "root-chat", label: "Research Swarm" }]);
  });

  it("roots swarm-linked threads directly at the clickable swarm without nesting under board/task", () => {
    const swarmTask = makeTask({
      board_id: "board-res",
      assignee_type: "swarm",
      assignee_id: "swarm-1",
      assignee_label: "Research Swarm",
      swarm_instance_id: "inst-3",
      swarm_instance_slug: "research-swarm-3",
    });
    const withDistinct = buildThreadProvenance({
      chatId: "root-chat",
      title: "research-lead-1 · Q3 revenue analysis",
      childTree: null,
      tasks: [swarmTask],
      boards: [{ id: "board-res", board_key: "RES", name: "Research" }],
    });
    expect(withDistinct?.board).toBeNull();
    expect(withDistinct?.task).toBeNull();
    expect(withDistinct?.swarm).toEqual({
      id: "inst-3",
      slug: "research-swarm-3",
      label: "research-swarm-3",
    });
    expect(withDistinct?.ancestors).toEqual([]);
    expect(withDistinct?.currentLabel).toBe("research-lead-1");
    expect(withDistinct?.subtitle).toBe("Q3 revenue analysis");

    const withGeneric = buildThreadProvenance({
      chatId: "root-chat",
      title: "research-lead-1 · Research Swarm",
      childTree: null,
      tasks: [swarmTask],
    });
    expect(withGeneric?.ancestors).toEqual([]);
    expect(withGeneric?.currentLabel).toBe("research-lead-1");
    expect(withGeneric?.subtitle).toBeNull();
  });

  it("returns null for a plain user chat with no parent and no linked task", () => {
    const prov = buildThreadProvenance({
      chatId: "plain-chat",
      title: "Hello world",
      childTree: null,
      tasks: [makeTask()],
    });
    expect(prov).toBeNull();
  });
});

describe("provenanceFromServer", () => {
  it("maps clickable swarm root without nesting under board or task", () => {
    const prov = provenanceFromServer({
      board: { id: "board-1", board_key: "RES", name: "Research" },
      task: {
        id: "task-1",
        task_key: "RES-1",
        task_number: 1,
        title: "Benchmark memory footprints",
        board_id: "board-1",
        channel_id: null,
        project_id: null,
      },
      swarm: { id: "inst-4", slug: "research-swarm-4", label: "Research Swarm" },
      swarm_instance_slug: "research-swarm-4",
      ancestors: [{ id: "worker-chat", label: "fm-implementer-2" }],
      current: { id: "sub-chat", label: "code-reviewer-1", subtitle: "Review diff" },
    });

    expect(prov).toEqual({
      board: null,
      task: null,
      swarm: { id: "inst-4", slug: "research-swarm-4", label: "Research Swarm" },
      ancestors: [{ chatId: "worker-chat", label: "fm-implementer-2" }],
      currentLabel: "code-reviewer-1",
      subtitle: "Review diff",
    });
  });

  it("maps board, task, ancestors, and current node for non-swarm task threads", () => {
    const prov = provenanceFromServer({
      board: { id: "board-1", board_key: "RES", name: "Research" },
      task: {
        id: "task-1",
        task_key: "RES-1",
        task_number: 1,
        title: "Benchmark memory footprints",
        board_id: "board-1",
        channel_id: null,
        project_id: null,
      },
      ancestors: [{ id: "lead-chat", label: "research-lead-1" }],
      current: { id: "worker-chat", label: "fm-implementer-2", subtitle: "Implement provenance" },
    });

    expect(prov).toEqual({
      board: { id: "board-1", boardKey: "RES", name: "Research" },
      task: {
        id: "task-1",
        identifier: "RES-1",
        title: "Benchmark memory footprints",
        boardId: "board-1",
        channelId: null,
        projectId: null,
      },
      swarm: null,
      ancestors: [{ chatId: "lead-chat", label: "research-lead-1" }],
      currentLabel: "fm-implementer-2",
      subtitle: "Implement provenance",
    });
  });

  it("returns null for a plain user chat with no board, task, or ancestors", () => {
    expect(
      provenanceFromServer({
        ancestors: [],
        current: { id: "plain-chat", label: "Hello world" },
      }),
    ).toBeNull();
  });
});
