// Reactive snapshot store for org-scoped resources pushed via `workspace_sync`
// server frames (boards, agent swarms, team executors, and agent profile memory).
// Views read live state directly from this store and seed via HTTP only for
// initial paint when a slice is not yet hydrated. Resets on sign-out.

import type { WorkspaceSyncResource } from "@guild/wire/types";
import type { Board } from "./api/boards";
import type { BoardStatus, TaskComment } from "./api/channel-tasks";
import type { TeamExecutor } from "./api/executors";
import type { AgentSwarm, SwarmInstance } from "./api/swarms";
import type { AgentMemorySnapshot } from "../views/org/runtime/runtime-api";
import { registerSessionReset } from "./session-reset";
import { createStore } from "./store";

export type { WorkspaceSyncResource };

export interface TaskDetailSnapshot {
  task_id: string;
  comments: TaskComment[];
  comments_with_dms: TaskComment[];
  swarm: SwarmInstance | null;
}

export interface WorkspaceSyncState {
  boards: Board[] | null;
  swarms: AgentSwarm[] | null;
  swarmInstances: SwarmInstance[] | null;
  teamExecutors: TeamExecutor[] | null;
  profileMemory: Record<string, AgentMemorySnapshot>;
  taskDetails: Record<string, TaskDetailSnapshot>;
  taskDetailReconnectEpoch: number;
  boardStatuses: Record<string, BoardStatus[]>;
}

const INITIAL_STATE: WorkspaceSyncState = {
  boards: null,
  swarms: null,
  swarmInstances: null,
  teamExecutors: null,
  profileMemory: {},
  taskDetails: {},
  taskDetailReconnectEpoch: 0,
  boardStatuses: {},
};

export const workspaceSyncStore = createStore<WorkspaceSyncState>(INITIAL_STATE);

registerSessionReset(() => {
  workspaceSyncStore.set(INITIAL_STATE);
});

/** Applies a live `workspace_sync` server frame directly into the store without HTTP refetching. */
export function applyWorkspaceSync(resource: WorkspaceSyncResource, entityId?: string, data?: unknown): void {
  if (data === undefined || data === null) {
    return;
  }
  workspaceSyncStore.update((prev) => {
    switch (resource) {
      case "boards":
        if (!Array.isArray(data)) return prev;
        return { ...prev, boards: data as Board[] };
      case "swarms":
        if (Array.isArray(data)) {
          return { ...prev, swarms: data as AgentSwarm[] };
        }
        if (typeof data === "object") {
          const payload = data as { swarms?: AgentSwarm[]; instances?: SwarmInstance[] };
          return {
            ...prev,
            swarms: Array.isArray(payload.swarms) ? payload.swarms : prev.swarms,
            swarmInstances: Array.isArray(payload.instances) ? payload.instances : prev.swarmInstances,
          };
        }
        return prev;
      case "team_executors":
        if (!Array.isArray(data)) return prev;
        return { ...prev, teamExecutors: data as TeamExecutor[] };
      case "profile_memory": {
        if (typeof data !== "object") return prev;
        const snap = data as AgentMemorySnapshot;
        const key = entityId || snap.profile_id;
        if (!key) return prev;
        return {
          ...prev,
          profileMemory: {
            ...prev.profileMemory,
            [key]: snap,
          },
        };
      }
      case "task_detail": {
        if (typeof data !== "object") return prev;
        const snap = data as TaskDetailSnapshot;
        const key = entityId || snap.task_id;
        if (!key) return prev;
        return {
          ...prev,
          taskDetails: {
            ...prev.taskDetails,
            [key]: snap,
          },
        };
      }
      case "board_statuses": {
        if (!entityId || !Array.isArray(data)) return prev;
        return {
          ...prev,
          boardStatuses: {
            ...prev.boardStatuses,
            [entityId]: data as BoardStatus[],
          },
        };
      }
      default:
        return prev;
    }
  });
}

/** Seeds or updates the boards snapshot in the store (initial paint or local mutation). */
export function setSyncedBoards(boards: Board[]): void {
  workspaceSyncStore.update((prev) => ({ ...prev, boards }));
}

/** Seeds or updates the swarms snapshot in the store (initial paint or local mutation). */
export function setSyncedSwarms(swarms: AgentSwarm[]): void {
  workspaceSyncStore.update((prev) => ({ ...prev, swarms }));
}

/** Seeds or updates the direct swarm instances snapshot in the store. */
export function setSyncedSwarmInstances(swarmInstances: SwarmInstance[]): void {
  workspaceSyncStore.update((prev) => ({ ...prev, swarmInstances }));
}

/** Seeds or updates the team executors snapshot in the store (initial paint or local mutation). */
export function setSyncedTeamExecutors(teamExecutors: TeamExecutor[]): void {
  workspaceSyncStore.update((prev) => ({ ...prev, teamExecutors }));
}

/** Seeds or updates one profile's memory snapshot in the store (initial paint or local mutation). */
export function setSyncedProfileMemory(profileId: string, snapshot: AgentMemorySnapshot): void {
  if (!profileId) return;
  workspaceSyncStore.update((prev) => ({
    ...prev,
    profileMemory: {
      ...prev.profileMemory,
      [profileId]: snapshot,
    },
  }));
}

export function useSyncedBoards(): Board[] | null {
  return workspaceSyncStore.use((s) => s.boards);
}

export function useSyncedSwarms(): AgentSwarm[] | null {
  return workspaceSyncStore.use((s) => s.swarms);
}

export function useSyncedSwarmInstances(): SwarmInstance[] | null {
  return workspaceSyncStore.use((s) => s.swarmInstances);
}

export function useSyncedTeamExecutors(): TeamExecutor[] | null {
  return workspaceSyncStore.use((s) => s.teamExecutors);
}

export function useSyncedProfileMemory(profileId?: string | null): AgentMemorySnapshot | null {
  return workspaceSyncStore.use((s) => (profileId ? (s.profileMemory[profileId] ?? null) : null));
}

export function setSyncedBoardStatuses(scopeKey: string, statuses: BoardStatus[]): void {
  if (!scopeKey) return;
  workspaceSyncStore.update((prev) => ({
    ...prev,
    boardStatuses: {
      ...prev.boardStatuses,
      [scopeKey]: statuses,
    },
  }));
}

/** Clears cached scoped snapshots on socket reconnect so open/reopened views re-seed fresh state. */
export function invalidateWorkspaceTaskDetails(): void {
  workspaceSyncStore.update((prev) => ({
    ...prev,
    taskDetails: {},
    boardStatuses: {},
    profileMemory: {},
    taskDetailReconnectEpoch: prev.taskDetailReconnectEpoch + 1,
  }));
}

export function useSyncedTaskDetail(taskId?: string | null): TaskDetailSnapshot | null {
  return workspaceSyncStore.use((s) => (taskId ? (s.taskDetails[taskId] ?? null) : null));
}

export function useTaskDetailReconnectEpoch(): number {
  return workspaceSyncStore.use((s) => s.taskDetailReconnectEpoch);
}

export function useSyncedBoardStatuses(scopeKey?: string | null): BoardStatus[] | null {
  return workspaceSyncStore.use((s) => (scopeKey ? (s.boardStatuses[scopeKey] ?? null) : null));
}
