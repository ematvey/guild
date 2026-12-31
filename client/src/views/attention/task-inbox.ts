import type { ChannelTask } from "../../lib/api/channel-tasks";
import type { RouteHashTarget } from "../thread/route";

export interface TaskInboxItem {
  kind: "task";
  key: string;
  category: "tasks";
  timestamp: number;
  isoTime: string;
  task: ChannelTask;
  decision?: NonNullable<ChannelTask["open_decisions"]>[number];
}

export function taskInboxItems(task: ChannelTask): TaskInboxItem[] {
  const items: TaskInboxItem[] = [];
  for (const decision of task.open_decisions ?? []) {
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
  if (task.status === "needs_review" || task.status === "blocked") {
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
  const match = /^decision:[^:]+:[^:]+:([^:]+)$/.exec(key ?? "");
  return match?.[1] ? { kind: "comment", value: match[1] } : null;
}
