// The chat's thread subtree and its header facts: the reads used by the REST
// routes and the member socket (agents/store/tree.ts), the frames that carry
// them, and the NOTIFY that tells every ancestor chat's viewers to re-push.

import type { ChatTree, SubagentNode } from "@guild/wire/rest";
import type { WsServerMsg } from "../hub/protocol.js";
import type { PlatformPool } from "../platform/db.js";
import type { AgentStore } from "./store.js";
import { notifySubagentTree } from "./store/tree.js";

export { chatSubagentNodes, chatTreeFacts } from "./store/tree.js";
export { notifySubagentTree };

/** One node of a chat's thread subtree, with its latest run status. */
export type { SubagentNode };

export function subagentTreeMsg(chatId: string, nodes: SubagentNode[]): WsServerMsg {
  return { type: "subagent_tree", chat_id: chatId, nodes };
}

export function chatTreeMsg(tree: ChatTree): WsServerMsg {
  return { type: "chat_tree", chat_id: tree.chat_id, tree };
}

interface ThreadActions {
  pool: PlatformPool;
  store: AgentStore;
  runtime: {
    canStopChat(chatId: string): boolean;
    stopChat(chatId: string): Promise<void>;
  };
}

async function stopSubtree(
  context: Pick<ThreadActions, "store" | "runtime">,
  threadId: string,
): Promise<number> {
  const active = await context.store.tree.activeRunsInSubtree(threadId);
  const cancelled = await context.store.tree.cancelSubtree(threadId);
  for (const chatId of new Set(active.map((run) => run.chat_id))) {
    if (!context.runtime.canStopChat(chatId)) continue;
    await context.runtime.stopChat(chatId);
  }
  return cancelled;
}

/** Stops in-flight turns in the subtree. The nodes stay addressable. */
export async function cancelThread(
  context: ThreadActions,
  threadId: string,
): Promise<{ thread_id: string; cancelled: number }> {
  const cancelled = await stopSubtree(context, threadId);
  await notifySubagentTree(context.pool, threadId);
  return { thread_id: threadId, cancelled };
}

/** Cancels the subtree and stamps closed_at on every node. Rows and
 *  attachments stay, and deliveries stop. */
export async function closeThread(
  context: ThreadActions,
  threadId: string,
): Promise<{ thread_id: string; closed: number; cancelled: number }> {
  const cancelled = await stopSubtree(context, threadId);
  const closed = await context.store.tree.closeSubtree(threadId);
  await notifySubagentTree(context.pool, threadId);
  return { thread_id: threadId, closed, cancelled };
}
