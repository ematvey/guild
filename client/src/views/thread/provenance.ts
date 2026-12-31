// Pure derivation of a thread's provenance hierarchy for the thread header:
// optional linked Task (e.g. RES-4) -> ancestor chat chain (root to parent) ->
// current thread slug/title, plus an optional distinct subtitle.

import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import type {
  ChatProvenanceResponse,
  ChatSubagentNode,
  ChatSummary,
  ChatTree,
} from "../../lib/api/chats";

export interface ThreadLinkedBoard {
  id: string;
  boardKey: string;
  name: string;
}

export interface ThreadAncestor {
  chatId: string;
  label: string;
}

export interface ThreadLinkedTask {
  id: string;
  identifier: string;
  title: string;
  boardId?: string | null;
  channelId: string | null;
  projectId: string | null;
}

export interface ThreadProvenance {
  board?: ThreadLinkedBoard | null;
  task: ThreadLinkedTask | null;
  ancestors: ThreadAncestor[];
  currentLabel: string;
  subtitle: string | null;
}

export interface BuildThreadProvenanceInput {
  chatId: string | null;
  title: string;
  threadTitle?: string | null;
  childTree: ChatTree | null;
  childTrees?: Readonly<Record<string, ChatTree>>;
  subagentTrees?: Readonly<Record<string, readonly ChatSubagentNode[]>>;
  chats?: ReadonlyArray<Pick<ChatSummary, "id" | "title">> | null;
  archivedChats?: ReadonlyArray<Pick<ChatSummary, "id" | "title">> | null;
  tasks?: readonly ChannelTask[];
  boards?: ReadonlyArray<{ id: string; board_key: string; name: string }>;
}

const INSTANCE_HANDLE_RE = /^[a-z0-9][a-z0-9_-]*$/;
const INSTANCE_TITLE_SEPARATORS = [" · ", " — "] as const;

function cleanText(value: string | null | undefined): string {
  return value ? stripMarkdown(value).trim() : "";
}

function splitInstanceTitle(raw: string): { label: string; subtitle: string | null } {
  const cleaned = cleanText(raw);
  if (!cleaned) return { label: "", subtitle: null };
  for (const sep of INSTANCE_TITLE_SEPARATORS) {
    const idx = cleaned.indexOf(sep);
    if (idx <= 0) continue;
    const left = cleaned.slice(0, idx).trim();
    const right = cleaned.slice(idx + sep.length).trim();
    if (left && right && INSTANCE_HANDLE_RE.test(left)) {
      return { label: left, subtitle: right };
    }
  }
  return { label: cleaned, subtitle: null };
}

function sameLabel(a: string, b: string): boolean {
  const na = a.trim().toLowerCase();
  const nb = b.trim().toLowerCase();
  return na !== "" && na === nb;
}

function taskIdentifierOf(task: Pick<ChannelTask, "task_key" | "task_number">): string {
  if (task.task_key?.trim()) return task.task_key.trim();
  if (task.task_number && task.task_number > 0) return `#${task.task_number}`;
  return "Task";
}

function titleFromStores(
  chatId: string,
  childTrees: Readonly<Record<string, ChatTree>> | undefined,
  chats: ReadonlyArray<Pick<ChatSummary, "id" | "title">> | null | undefined,
  archivedChats: ReadonlyArray<Pick<ChatSummary, "id" | "title">> | null | undefined,
  fallback: string,
): string {
  const fromTree = cleanText(childTrees?.[chatId]?.title);
  if (fromTree) return fromTree;
  const fromActive = cleanText(chats?.find((c) => c.id === chatId)?.title);
  if (fromActive) return fromActive;
  const fromArchived = cleanText(archivedChats?.find((c) => c.id === chatId)?.title);
  if (fromArchived) return fromArchived;
  const fb = cleanText(fallback);
  return fb || "Parent thread";
}

function ancestorsFromSubagentTrees(
  chatId: string,
  childTree: ChatTree | null,
  childTrees: Readonly<Record<string, ChatTree>> | undefined,
  subagentTrees: Readonly<Record<string, readonly ChatSubagentNode[]>> | undefined,
  chats: ReadonlyArray<Pick<ChatSummary, "id" | "title">> | null | undefined,
  archivedChats: ReadonlyArray<Pick<ChatSummary, "id" | "title">> | null | undefined,
): ThreadAncestor[] {
  if (!subagentTrees) return [];
  const parentId = childTree?.parent?.chat_id ?? null;

  for (const nodes of Object.values(subagentTrees)) {
    if (!nodes || nodes.length === 0) continue;
    const matchSelf = nodes.find((n) => n.chat_id === chatId);
    const matchParent = !matchSelf && parentId ? nodes.find((n) => n.chat_id === parentId) : undefined;
    if (!matchSelf && !matchParent) continue;

    const byThread = new Map<string, ChatSubagentNode>();
    for (const node of nodes) {
      byThread.set(node.thread_id, node);
    }

    const chain: ThreadAncestor[] = [];
    const visited = new Set<string>();
    let cur: ChatSubagentNode | undefined = matchSelf
      ? matchSelf.parent_thread_id
        ? byThread.get(matchSelf.parent_thread_id)
        : undefined
      : matchParent;

    while (cur && !visited.has(cur.thread_id)) {
      visited.add(cur.thread_id);
      if (cur.chat_id !== chatId) {
        const label =
          cleanText(cur.title) ||
          titleFromStores(cur.chat_id, childTrees, chats, archivedChats, cur.agent_name || "Parent thread");
        chain.push({ chatId: cur.chat_id, label });
      }
      cur = cur.parent_thread_id ? byThread.get(cur.parent_thread_id) : undefined;
    }

    if (chain.length > 0) {
      return chain.reverse();
    }
  }

  return [];
}

function ancestorsFromChatTrees(
  chatId: string,
  childTree: ChatTree | null,
  childTrees: Readonly<Record<string, ChatTree>> | undefined,
  chats: ReadonlyArray<Pick<ChatSummary, "id" | "title">> | null | undefined,
  archivedChats: ReadonlyArray<Pick<ChatSummary, "id" | "title">> | null | undefined,
): ThreadAncestor[] {
  if (!childTree?.parent) return [];
  const chain: ThreadAncestor[] = [];
  const visited = new Set<string>([chatId]);
  let curParent: ChatTree["parent"] = childTree.parent;

  while (curParent && !visited.has(curParent.chat_id)) {
    visited.add(curParent.chat_id);
    chain.push({
      chatId: curParent.chat_id,
      label: titleFromStores(curParent.chat_id, childTrees, chats, archivedChats, curParent.title),
    });
    curParent = childTrees?.[curParent.chat_id]?.parent ?? null;
  }

  chain.reverse();

  if (childTree.origin && !visited.has(childTree.origin.chat_id)) {
    chain.unshift({
      chatId: childTree.origin.chat_id,
      label: titleFromStores(childTree.origin.chat_id, childTrees, chats, archivedChats, childTree.origin.title),
    });
  }

  return chain;
}

function findLinkedTask(
  chatId: string,
  ancestors: readonly ThreadAncestor[],
  childTree: ChatTree | null,
  currentTitle: string,
  tasks: readonly ChannelTask[] | undefined,
): ChannelTask | null {
  if (!tasks || tasks.length === 0) return null;

  const chainIds: string[] = [];
  for (const anc of ancestors) chainIds.push(anc.chatId);
  if (childTree?.origin && !chainIds.includes(childTree.origin.chat_id)) {
    chainIds.unshift(childTree.origin.chat_id);
  }
  if (!chainIds.includes(chatId)) chainIds.push(chatId);

  const idSet = new Set(chainIds);
  for (const cid of chainIds) {
    const exact = tasks.find((t) => t.chat_id === cid);
    if (exact) return exact;
  }

  // Fallback: match by swarm_instance_slug against any chat title (or its handle prefix) in the chain.
  const candidateTitles = new Set<string>();
  for (const anc of ancestors) {
    const n = anc.label.trim().toLowerCase();
    if (n) candidateTitles.add(n);
    const split = splitInstanceTitle(anc.label).label.toLowerCase();
    if (split) candidateTitles.add(split);
  }
  const curLower = currentTitle.trim().toLowerCase();
  if (curLower) candidateTitles.add(curLower);
  const curSplit = splitInstanceTitle(currentTitle).label.toLowerCase();
  if (curSplit) candidateTitles.add(curSplit);

  for (const task of tasks) {
    const slug = task.swarm_instance_slug?.trim().toLowerCase();
    if (slug && candidateTitles.has(slug)) {
      return task;
    }
    if (task.chat_id && idSet.has(task.chat_id)) {
      return task;
    }
  }

  return null;
}

/** Builds the hierarchical provenance for an open thread, or null when the
 *  thread has neither a parent chain nor a linked task. */
export function buildThreadProvenance(input: BuildThreadProvenanceInput): ThreadProvenance | null {
  const { chatId, title, threadTitle, childTree, childTrees, subagentTrees, chats, archivedChats, tasks, boards } = input;
  if (!chatId) return null;

  let ancestors = ancestorsFromSubagentTrees(chatId, childTree, childTrees, subagentTrees, chats, archivedChats);
  if (ancestors.length === 0) {
    ancestors = ancestorsFromChatTrees(chatId, childTree, childTrees, chats, archivedChats);
  }

  const treeTitle = cleanText(childTree?.title);
  const directTitle = cleanText(title);
  const rawTitle = treeTitle || directTitle;
  const linkedTask = findLinkedTask(chatId, ancestors, childTree, rawTitle, tasks);

  if (ancestors.length === 0 && !linkedTask) {
    return null;
  }

  // Match server/pkg/threads/provenance.go: when the linked task belongs to a
  // Swarm instance, include a separate non-clickable swarmSlug container
  // segment before the Lead/Worker chat ancestors, and keep each chat ancestor
  // at its own clean instance handle.
  const swarmSlug = linkedTask?.swarm_instance_slug?.trim() || "";
  const normalizedAncestors: ThreadAncestor[] = [];
  if (swarmSlug) {
    normalizedAncestors.push({ chatId: "", label: swarmSlug });
  }
  for (const anc of ancestors) {
    const split = splitInstanceTitle(anc.label);
    const label = split.label || anc.label || "Parent thread";
    normalizedAncestors.push({ chatId: anc.chatId, label });
  }

  const profileName = cleanText(childTree?.agent_name);
  const assigneeLabel = linkedTask?.assignee_label ?? "";

  const isDistinctSubtitle = (candidate: string, label: string): boolean =>
    Boolean(
      candidate &&
        !sameLabel(candidate, label) &&
        !sameLabel(candidate, profileName) &&
        !sameLabel(candidate, assigneeLabel),
    );

  let currentLabel: string;
  let subtitle: string | null = null;

  const parsedRaw = splitInstanceTitle(rawTitle);
  const explicitThreadTitle = cleanText(threadTitle);

  if (parsedRaw.subtitle) {
    currentLabel = parsedRaw.label;
    if (isDistinctSubtitle(parsedRaw.subtitle, currentLabel)) {
      subtitle = parsedRaw.subtitle;
    }
  } else {
    currentLabel =
      rawTitle || (childTree?.type === "routine" ? "Scheduled task run" : "Subagent thread");
    if (
      treeTitle &&
      directTitle &&
      INSTANCE_HANDLE_RE.test(treeTitle) &&
      isDistinctSubtitle(directTitle, currentLabel)
    ) {
      subtitle = directTitle;
    }
  }

  if (!subtitle && explicitThreadTitle && isDistinctSubtitle(explicitThreadTitle, currentLabel)) {
    subtitle = explicitThreadTitle;
  }

  let board: ThreadLinkedBoard | null = null;
  if (linkedTask?.board_id) {
    const matchedBoard = boards?.find((b) => b.id === linkedTask.board_id);
    if (matchedBoard) {
      board = {
        id: matchedBoard.id,
        boardKey: matchedBoard.board_key,
        name: matchedBoard.name,
      };
    } else {
      const keyPrefix = linkedTask.task_key?.match(/^([A-Z][A-Z0-9]*)-/)?.[1];
      if (keyPrefix) {
        board = {
          id: linkedTask.board_id,
          boardKey: keyPrefix,
          name: keyPrefix,
        };
      }
    }
  }

  return {
    board,
    task: linkedTask
      ? {
          id: linkedTask.id,
          identifier: taskIdentifierOf(linkedTask),
          title: linkedTask.title,
          boardId: linkedTask.board_id ?? null,
          channelId: linkedTask.channel_id,
          projectId: linkedTask.project_id,
        }
      : null,
    ancestors: normalizedAncestors,
    currentLabel,
    subtitle,
  };
}

/** Converts an authoritative server-side `GET /api/v1/chats/{id}/provenance`
 *  response into a `ThreadProvenance`, or null when the thread has no board,
 *  task, or ancestor chain (i.e. a plain root user chat). */
export function provenanceFromServer(res: ChatProvenanceResponse | null): ThreadProvenance | null {
  if (!res) return null;
  const board: ThreadLinkedBoard | null = res.board
    ? {
        id: res.board.id,
        boardKey: res.board.board_key,
        name: res.board.name,
      }
    : null;
  const task: ThreadLinkedTask | null = res.task
    ? {
        id: res.task.id,
        identifier: taskIdentifierOf({
          task_key: res.task.task_key,
          task_number: res.task.task_number,
        }),
        title: res.task.title,
        boardId: res.task.board_id ?? null,
        channelId: res.task.channel_id ?? null,
        projectId: res.task.project_id ?? null,
      }
    : null;
  const ancestors: ThreadAncestor[] = (res.ancestors ?? []).map((a) => ({
    chatId: a.id,
    label: cleanText(a.label) || "Parent thread",
  }));

  if (!board && !task && ancestors.length === 0) {
    return null;
  }

  return {
    board,
    task,
    ancestors,
    currentLabel: cleanText(res.current?.label) || "Subagent thread",
    subtitle: cleanText(res.current?.subtitle) || null,
  };
}
