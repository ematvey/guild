// Unified reactive store for first-class tasks across `/tasks`, Projects, and
// Channels, hydrated from member WebSocket `channel_tasks` frames and
// optimistic local mutations. Resets on sign-out.

import { useMemo } from "react";
import type { ChannelTask } from "../../lib/api/channel-tasks";
import { registerSessionReset } from "../../lib/session-reset";
import { createStore } from "../../lib/store";

export interface ChannelTasksStoreState {
  byId: Record<string, ChannelTask>;
  globalLoaded: boolean;
  loadedChannels: Record<string, boolean>;
  loadedProjects: Record<string, boolean>;
}

const INITIAL_STATE: ChannelTasksStoreState = {
  byId: {},
  globalLoaded: false,
  loadedChannels: {},
  loadedProjects: {},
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

/** Replaces/syncs all visible tasks from a global snapshot (`channel_id == null`). */
export function applyGlobalTasks(tasks: ChannelTask[]): void {
  const nextById: Record<string, ChannelTask> = {};
  for (const task of tasks) {
    nextById[task.id] = task;
  }
  channelTasksStore.update((prev) => ({
    ...prev,
    byId: nextById,
    globalLoaded: true,
  }));
}

/** Replaces the task list for one channel while preserving tasks in other scopes. */
export function applyChannelTasks(channelId: string, tasks: ChannelTask[]): void {
  channelTasksStore.update((prev) => {
    const nextById: Record<string, ChannelTask> = {};
    for (const [id, existing] of Object.entries(prev.byId)) {
      if (existing.channel_id !== channelId) {
        nextById[id] = existing;
      }
    }
    for (const task of tasks) {
      nextById[task.id] = task;
    }
    return {
      ...prev,
      byId: nextById,
      loadedChannels: {
        ...prev.loadedChannels,
        [channelId]: true,
      },
    };
  });
}

/** Replaces the task list for one project while preserving tasks in other scopes. */
export function applyProjectTasks(projectId: string, tasks: ChannelTask[]): void {
  channelTasksStore.update((prev) => {
    const nextById: Record<string, ChannelTask> = {};
    for (const [id, existing] of Object.entries(prev.byId)) {
      if (existing.project_id !== projectId) {
        nextById[id] = existing;
      }
    }
    for (const task of tasks) {
      nextById[task.id] = task;
    }
    return {
      ...prev,
      byId: nextById,
      loadedProjects: {
        ...prev.loadedProjects,
        [projectId]: true,
      },
    };
  });
}

/** Inserts or updates a single task in the normalized store without marking
 *  unloaded scopes as fully synced. */
export function upsertChannelTask(task: ChannelTask): void {
  channelTasksStore.update((prev) => ({
    ...prev,
    byId: {
      ...prev.byId,
      [task.id]: task,
    },
  }));
}

/** Removes a deleted task from the normalized store. Accepts `(taskId)` or `(channelId, taskId)`. */
export function removeChannelTask(taskId: string): void;
export function removeChannelTask(channelId: string, taskId: string): void;
export function removeChannelTask(channelIdOrTaskId: string, maybeTaskId?: string): void {
  const taskId = maybeTaskId ?? channelIdOrTaskId;
  channelTasksStore.update((prev) => {
    if (!(taskId in prev.byId)) return prev;
    const { [taskId]: _removed, ...rest } = prev.byId;
    return {
      ...prev,
      byId: rest,
    };
  });
}

/** Resets all task state (called on sign-out / workspace switch). */
export function resetChannelTasksStore(): void {
  channelTasksStore.reset();
}

registerSessionReset(resetChannelTasksStore);

/** Subscribes to all visible tasks and global load flag. */
export function useAllTasks(): {
  tasks: ChannelTask[];
  loaded: boolean;
} {
  const state = channelTasksStore.use();
  const tasks = useMemo(() => {
    const values = Object.values(state.byId);
    return values.length === 0 ? EMPTY_TASKS : sortChannelTasks(values);
  }, [state.byId]);
  return {
    tasks,
    loaded: state.globalLoaded,
  };
}

/** Subscribes to a channel's task list and load flag. */
export function useChannelTasks(channelId: string | null): {
  tasks: ChannelTask[];
  loaded: boolean;
} {
  const state = channelTasksStore.use();
  const tasks = useMemo(() => {
    if (!channelId) return EMPTY_TASKS;
    const filtered = Object.values(state.byId).filter((t) => t.channel_id === channelId);
    return filtered.length === 0 ? EMPTY_TASKS : sortChannelTasks(filtered);
  }, [state.byId, channelId]);
  if (!channelId) {
    return { tasks: EMPTY_TASKS, loaded: false };
  }
  return {
    tasks,
    loaded: Boolean(state.loadedChannels[channelId] || state.globalLoaded),
  };
}

/** Subscribes to a project's task list and load flag. */
export function useProjectTasks(projectId: string | null): {
  tasks: ChannelTask[];
  loaded: boolean;
} {
  const state = channelTasksStore.use();
  const tasks = useMemo(() => {
    if (!projectId) return EMPTY_TASKS;
    const filtered = Object.values(state.byId).filter((t) => t.project_id === projectId);
    return filtered.length === 0 ? EMPTY_TASKS : sortChannelTasks(filtered);
  }, [state.byId, projectId]);
  if (!projectId) {
    return { tasks: EMPTY_TASKS, loaded: false };
  }
  return {
    tasks,
    loaded: Boolean(state.loadedProjects[projectId] || state.globalLoaded),
  };
}
