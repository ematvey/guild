import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { RouteHashTarget } from "../thread/route";

export interface TaskInboxItem {
  kind: "task";
  key: string;
  category: "tasks" | "mentions";
  mention?: NonNullable<ChannelTask["unread_mentions"]>[number];
  timestamp: number;
  isoTime: string;
  task: ChannelTask;
  decision?: NonNullable<ChannelTask["open_decisions"]>[number];
}

export function taskInboxItems(task: ChannelTask, memberId?: string | null): TaskInboxItem[] {
  const items: TaskInboxItem[] = [];
  for (const mention of task.unread_mentions ?? []) {
    items.push({
      kind: "task",
      key: `task-mention:${task.id}:${mention.comment_id}`,
      category: "mentions",
      timestamp: Date.parse(mention.created_at) || 0,
      isoTime: mention.created_at,
      task,
      mention,
    });
  }
  const responsible = !task.owner_user_id || task.owner_unavailable || task.owner_user_id === memberId;
  const reviewing =
    !task.reviewer_user_id ||
    task.reviewer_user_id === memberId ||
    (task.reviewer_unavailable && (task.created_by_user_id === memberId || task.owner_user_id === memberId));
  for (const decision of responsible ? (task.open_decisions ?? []) : []) {
    items.push({
      kind: "task",
      key: `decision:${task.id}:${decision.assignment_id}:${decision.comment_id}`,
      category: "tasks",
      timestamp: Date.parse(decision.created_at) || 0,
      isoTime: decision.created_at,
      task,
      decision,
    });
  }
  if ((reviewing && task.status === "needs_review") || (responsible && task.status === "blocked")) {
    const isoTime = task.updated_at || task.created_at || "";
    items.push({
      kind: "task",
      key: `task:${task.id}`,
      category: "tasks",
      timestamp: Date.parse(isoTime) || 0,
      isoTime,
      task,
    });
  }
  return items;
}

export function decisionTarget(key: string | null): RouteHashTarget | null {
  const match = /^(?:decision:[^:]+:[^:]+|task-mention:[^:]+):([^:]+)$/.exec(key ?? "");
  return match?.[1] ? { kind: "comment", value: match[1] } : null;
}
