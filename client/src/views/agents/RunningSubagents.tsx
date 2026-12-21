// The chat's running subagents, rendered at the end of the transcript. It is
// part of the chat body: scrolling up takes it out of view, nothing pins it
// and nothing draws a border. Only running threads appear — the spawn and
// result records in the transcript are the history. The nodes arrive on the
// member socket (the sync bracket plus the guild_subagent_tree push), so the
// tree is always the current server state.

import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import type { ChatSubagentNode } from "../../lib/api/chats";
import { Frame } from "../frame";
import { FadeText } from "@guild/ui/components/fade-text";

export interface RunningSubagentNode {
  node: ChatSubagentNode;
  children: RunningSubagentNode[];
}

export function isRunningStatus(status: string | null | undefined): boolean {
  return status === "running" || status === "queued";
}

/** Builds the tree under the chat's own thread and keeps only the part that
 *  is still running: a node stays when it runs or when a descendant runs.
 *  Null when nothing runs. */
export function runningSubagentTree(nodes: readonly ChatSubagentNode[]): RunningSubagentNode | null {
  const byThread = new Map<string, ChatSubagentNode>();
  for (const node of nodes) byThread.set(node.thread_id, node);
  // A chat's subtree starts at its own thread. That thread has no parent
  // for a top-level chat, but a child chat's own thread names the parent
  // chat's thread — which is not in this list. The root is the node whose
  // parent is absent from the subtree, not the one with a null parent.
  const root = nodes.find((node) => node.parent_thread_id === null || !byThread.has(node.parent_thread_id));
  if (root === undefined) return null;

  const childrenOf = new Map<string, ChatSubagentNode[]>();
  for (const node of nodes) {
    if (node.parent_thread_id === null) continue;
    if (!byThread.has(node.parent_thread_id)) continue;
    const list = childrenOf.get(node.parent_thread_id);
    if (list === undefined) childrenOf.set(node.parent_thread_id, [node]);
    else list.push(node);
  }

  const keep = (node: ChatSubagentNode): RunningSubagentNode | null => {
    const kept = (childrenOf.get(node.thread_id) ?? [])
      .map(keep)
      .filter((child): child is RunningSubagentNode => child !== null);
    if (!isRunningStatus(node.status) && kept.length === 0) return null;
    return { node, children: kept };
  };

  const keptRoot = keep(root);
  if (keptRoot === null || keptRoot.children.length === 0) return null;
  return keptRoot;
}

function label(node: ChatSubagentNode): string {
  const title = stripMarkdown(node.title);
  return title === "" ? node.agent_name : `${node.agent_name} · ${title}`;
}

/** How many nodes in the kept tree are still live. A finished parent kept for
 *  a running grandchild does not count itself. */
export function countRunning(node: RunningSubagentNode): number {
  return node.children.reduce((n, child) => n + (isRunningStatus(child.node.status) ? 1 : 0) + countRunning(child), 0);
}

/** One vertical guide column: a full line for an ancestor with following
 *  siblings, nothing otherwise. */
function Guide({ draw }: { draw: boolean }) {
  return (
    <span className="relative w-4 shrink-0 self-stretch">
      {draw && <span className="absolute inset-y-0 left-1/2 border-l border-border/60" />}
    </span>
  );
}

function Row({
  entry,
  guides,
  isLast,
  onOpen,
}: {
  entry: RunningSubagentNode;
  guides: readonly boolean[];
  isLast: boolean;
  onOpen: (chatId: string) => void;
}) {
  const { node } = entry;
  const text = label(node);
  return (
    <>
      <div className="flex items-stretch text-sm">
        {guides.map((draw, i) => (
          <Guide key={i} draw={draw} />
        ))}
        <span className="relative w-4 shrink-0 self-stretch">
          <span className={`absolute left-1/2 top-0 border-l border-border/60 ${isLast ? "h-1/2" : "inset-y-0"}`} />
          <span className="absolute left-1/2 top-1/2 w-1/2 border-t border-border/60" />
        </span>
        <FadeText
          as="button"
          type="button"
          onClick={() => onOpen(node.chat_id)}
          className="min-w-0 flex-1 rounded py-0.5 text-left text-sm text-foreground/80 hover:text-foreground"
          title={`Open ${text}`}
        >
          {text}
        </FadeText>
      </div>
      {entry.children.map((child, i) => (
        <Row
          key={child.node.thread_id}
          entry={child}
          guides={[...guides, !isLast]}
          isLast={i === entry.children.length - 1}
          onOpen={onOpen}
        />
      ))}
    </>
  );
}

/** The kept tree rows, starting at the running children. */
export function SubagentTree({ tree, onOpen }: { tree: RunningSubagentNode; onOpen: (chatId: string) => void }) {
  return (
    <div>
      {tree.children.map((child, i) => (
        <Row
          key={child.node.thread_id}
          entry={child}
          guides={[]}
          isLast={i === tree.children.length - 1}
          onOpen={onOpen}
        />
      ))}
    </div>
  );
}

/** Renders nothing when no descendant of this chat is running. The chat's
 *  own title never appears: the tree starts at the running children. The
 *  header carries the live count and opens the full tree below. */
export function RunningSubagents({
  nodes,
  onOpen,
}: {
  nodes: readonly ChatSubagentNode[];
  onOpen: (chatId: string) => void;
}) {
  const tree = runningSubagentTree(nodes);
  if (tree === null) return null;
  return (
    <Frame
      title={
        <>
          <span className="font-medium text-foreground/80">Subagents working</span>
          <span className="ml-2 text-muted-foreground/70">({countRunning(tree)})</span>
        </>
      }
    >
      <SubagentTree tree={tree} onOpen={onOpen} />
    </Frame>
  );
}
