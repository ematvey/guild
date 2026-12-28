// Reactive store for per-channel task boards, hydrated from member WebSocket
// `channel_tasks` frames and optimistic local mutations. Resets on sign-out.

import type { ChannelTask } from "../../lib/api/channel-tasks";
import { registerSessionReset } from "../../lib/session-reset";
import { createStore } from "../../lib/store";

export interface ChannelTasksStoreState {
  tasksByChannel: Record<string, ChannelTask[]>;
  loadedByChannel: Record<string, boolean>;
}

const INITIAL_STATE: ChannelTasksStoreState = {
  tasksByChannel: {},
  loadedByChannel: {},
};

const EMPTY_TASKS: ChannelTask[] = [];

export const channelTasksStore = createStore<ChannelTasksStoreState>(INITIAL_STATE);

function sortChannelTasks(tasks: readonly ChannelTask[]): ChannelTask[] {
  return [...tasks].sort((a, b) => {
    if (a.position !== b.position) return a.position - b.position;
    const t = a.created_at.localeCompare(b.created_at);
    return t !== 0 ? t : a.id.localeCompare(b.id);
  });
}

/** Replaces the task list for one channel (from a `channel_tasks` frame or initial REST load). */
export function applyChannelTasks(channelId: string, tasks: ChannelTask[]): void {
  channelTasksStore.update((prev) => ({
    tasksByChannel: {
      ...prev.tasksByChannel,
      [channelId]: sortChannelTasks(tasks),
    },
    loadedByChannel: {
      ...prev.loadedByChannel,
      [channelId]: true,
    },
  }));
}

/** Inserts or updates a single task in its channel's task list. */
export function upsertChannelTask(task: ChannelTask): void {
  channelTasksStore.update((prev) => {
    const existing = prev.tasksByChannel[task.channel_id] ?? EMPTY_TASKS;
    const idx = existing.findIndex((t) => t.id === task.id);
    const next = idx === -1 ? [...existing, task] : existing.map((t, i) => (i === idx ? task : t));
    return {
      tasksByChannel: {
        ...prev.tasksByChannel,
        [task.channel_id]: sortChannelTasks(next),
      },
      loadedByChannel: {
        ...prev.loadedByChannel,
        [task.channel_id]: true,
      },
    };
  });
}

/** Removes a deleted task from its channel's task list. */
export function removeChannelTask(channelId: string, taskId: string): void {
  channelTasksStore.update((prev) => {
    const existing = prev.tasksByChannel[channelId];
    if (!existing) return prev;
    return {
      ...prev,
      tasksByChannel: {
        ...prev.tasksByChannel,
        [channelId]: existing.filter((t) => t.id !== taskId),
      },
    };
  });
}

/** Resets all channel task state (called on sign-out / workspace switch). */
export function resetChannelTasksStore(): void {
  channelTasksStore.reset();
}

registerSessionReset(resetChannelTasksStore);

/** Subscribes to a channel's task list and load flag. */
export function useChannelTasks(channelId: string | null): {
  tasks: ChannelTask[];
  loaded: boolean;
} {
  const state = channelTasksStore.use();
  if (!channelId) {
    return { tasks: EMPTY_TASKS, loaded: false };
  }
  return {
    tasks: state.tasksByChannel[channelId] ?? EMPTY_TASKS,
    loaded: Boolean(state.loadedByChannel[channelId]),
  };
}
