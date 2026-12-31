// Reactive revision counters for org-scoped resources pushed via
// `workspace_sync` server frames (boards, agent swarms, team executors,
// and agent profile memory). Views subscribe to a resource's revision
// (optionally scoped to an entity ID) to re-read authoritative state on
// live org changes and WebSocket reconnects without polling. Resets on sign-out.

import type { WorkspaceSyncResource } from "@guild/wire/types";
import { createStore } from "./store";

export type { WorkspaceSyncResource };

export interface WorkspaceSyncState {
  /** Monotonic revision bumped on any `workspace_sync` for a resource or on reconnect. */
  revisions: Record<WorkspaceSyncResource, number>;
  /** Monotonic revision bumped on unscoped `workspace_sync` (no entity_id) or on reconnect. */
  globalRevisions: Record<WorkspaceSyncResource, number>;
  /** Monotonic revision bumped on entity-scoped `workspace_sync`, keyed by `${resource}:${entityId}`. */
  entityRevisions: Record<string, number>;
}

const INITIAL_STATE: WorkspaceSyncState = {
  revisions: {
    boards: 0,
    swarms: 0,
    team_executors: 0,
    profile_memory: 0,
  },
  globalRevisions: {
    boards: 0,
    swarms: 0,
    team_executors: 0,
    profile_memory: 0,
  },
  entityRevisions: {},
};

export const workspaceSyncStore = createStore<WorkspaceSyncState>(INITIAL_STATE);

/** Applies a live `workspace_sync` frame by bumping the matching revision counters. */
export function applyWorkspaceSync(resource: WorkspaceSyncResource, entityId?: string): void {
  workspaceSyncStore.update((prev) => {
    const nextRevisions = {
      ...prev.revisions,
      [resource]: (prev.revisions[resource] ?? 0) + 1,
    };
    if (!entityId) {
      return {
        ...prev,
        revisions: nextRevisions,
        globalRevisions: {
          ...prev.globalRevisions,
          [resource]: (prev.globalRevisions[resource] ?? 0) + 1,
        },
      };
    }
    const key = `${resource}:${entityId}`;
    return {
      ...prev,
      revisions: nextRevisions,
      entityRevisions: {
        ...prev.entityRevisions,
        [key]: (prev.entityRevisions[key] ?? 0) + 1,
      },
    };
  });
}

/** Bumps all workspace sync revisions on WebSocket reconnect so mounted views refresh. */
export function bumpAllWorkspaceSyncRevisions(): void {
  workspaceSyncStore.update((prev) => ({
    ...prev,
    revisions: {
      boards: prev.revisions.boards + 1,
      swarms: prev.revisions.swarms + 1,
      team_executors: prev.revisions.team_executors + 1,
      profile_memory: prev.revisions.profile_memory + 1,
    },
    globalRevisions: {
      boards: prev.globalRevisions.boards + 1,
      swarms: prev.globalRevisions.swarms + 1,
      team_executors: prev.globalRevisions.team_executors + 1,
      profile_memory: prev.globalRevisions.profile_memory + 1,
    },
  }));
}

/** Subscribes to the live revision counter for one org resource (optionally scoped to an entity). */
export function useWorkspaceSyncRevision(
  resource: WorkspaceSyncResource,
  entityId?: string | null,
): number {
  return workspaceSyncStore.use((s) => {
    if (entityId) {
      return (s.entityRevisions[`${resource}:${entityId}`] ?? 0) + (s.globalRevisions[resource] ?? 0);
    }
    return s.revisions[resource] ?? 0;
  });
}
