// Agent state shared by every view: the agent list, the member's own routines,
// and per agent its runs, threads and routines. Every slice is live through
// member-socket frames (`agent_list`, `routine_list`, `agent_run`,
// `agent_threads`, `agent_routines`). A per-agent slice is seeded over HTTP
// only for the first paint of a connection: the server pushes it when it
// changes, not on connect, so a reconnect drops the per-agent slices and the
// views on screen seed them again. A frame that lands before its seed wins
// over the seed: a pushed list replaces the slice, and a pushed run is held
// until the seed lands and merged over it.

import { useEffect } from "react";
import type { Agent, AgentRoutine, AgentRun, AgentThread } from "./agents-api";
import type { ActivityListQuery } from "@guild/wire/rest";
import type { ServerFrame } from "@guild/wire/types";
import { listAgentRuns, listAgentThreads, listRoutines } from "./agents-api";
import { registerSessionReset } from "../../lib/session-reset";
import { createStore } from "../../lib/store";

type Slice = "runs" | "threads" | "routines";

interface AgentState {
  /** Every agent the member may see; null until the first push. */
  agents: Agent[] | null;
  /** The member's own routines; null until the first `routine_list` push. */
  memberRoutines: AgentRoutine[] | null;
  /** Per agent, newest first. */
  runs: Record<string, AgentRun[]>;
  threads: Record<string, AgentThread[]>;
  routines: Record<string, AgentRoutine[]>;
  /** Why a slice's seed failed, by `slice:agentId`. */
  errors: Record<string, string>;
  /** Bumps on every reconnect and sign-out: the seeding hooks run again,
   *  and a seed started under an older epoch is dropped. */
  epoch: number;
}

const EMPTY: AgentState = {
  agents: null,
  memberRoutines: null,
  runs: {},
  threads: {},
  routines: {},
  errors: {},
  epoch: 0,
};

const agentStore = createStore<AgentState>(EMPTY);
/** Never reset: a seed in flight across a reset must see the epoch move. */
let epochCounter = 0;
/** Runs pushed for an agent whose run seed is in flight, merged by the seed. */
const pendingRuns = new Map<string, AgentRun[]>();
/** `slice:agentId` of every seed in flight. */
const seeding = new Set<string>();
const runListeners = new Set<(run: AgentRun) => void>();
type ActivityRunFrame = Extract<ServerFrame, { type: "activity_run" | "activity_run_unavailable" }>;
const activityRunListeners = new Set<(frame: ActivityRunFrame, epoch: number) => void>();

export function applyActivityRun(frame: ActivityRunFrame): void {
  const epoch = agentStore.get().epoch;
  for (const listener of activityRunListeners) listener(frame, epoch);
}

export function useActivityRunUpdates(listener: (frame: ActivityRunFrame, epoch: number) => void): void {
  useEffect(() => {
    activityRunListeners.add(listener);
    return () => {
      activityRunListeners.delete(listener);
    };
  });
}

const activityList = createStore<Extract<ServerFrame, { type: "activity_list" }> | null>(null);
const activityListError = createStore<ActivityListQuery | null>(null);

/** A list for this query arrived: it replaces the failure, if any. */
export function applyActivityList(frame: Extract<ServerFrame, { type: "activity_list" }> | null): void {
  if (frame !== null) activityListError.set(null);
  activityList.set(frame);
}

/** The list read failed; the page offers a retry. */
export const applyActivityListUnavailable = (
  frame: Extract<ServerFrame, { type: "activity_list_unavailable" }>,
): void => activityListError.set(frame.query);

function sameActivityListQuery(a: ActivityListQuery | null | undefined, b: ActivityListQuery): boolean {
  if (!a) return false;
  return (
    a.period === b.period &&
    a.query === b.query &&
    a.background === b.background &&
    a.limit === b.limit &&
    (a.agent_id ?? "") === (b.agent_id ?? "")
  );
}

export function useActivityList(query: ActivityListQuery) {
  return activityList.use((frame) => (sameActivityListQuery(frame?.query, query) ? frame : null));
}

/** Whether the newest read of this query failed. */
export function useActivityListError(query: ActivityListQuery): boolean {
  return activityListError.use((failed) => sameActivityListQuery(failed, query));
}

let resyncSocket: (() => void) | null = null;

/** The socket's resync, so a failed list read can ask again. */
export function registerSocketResync(resync: () => void): void {
  resyncSocket = resync;
}

export function retryActivityList(): void {
  resyncSocket?.();
}

type ActivityConversationFrame = Extract<ServerFrame, { type: "activity_conversation" }>;
const conversationListeners = new Set<(frame: ActivityConversationFrame) => void>();

export function applyActivityConversation(frame: ActivityConversationFrame): void {
  for (const listener of conversationListeners) listener(frame);
}

export function useActivityConversationUpdates(listener: (frame: ActivityConversationFrame) => void): void {
  useEffect(() => {
    conversationListeners.add(listener);
    return () => {
      conversationListeners.delete(listener);
    };
  });
}

const sliceKey = (slice: Slice, agentId: string) => `${slice}:${agentId}`;

/** Newest first: the order every run list shows. */
function byCreatedDesc(a: { created_at: string }, b: { created_at: string }): number {
  return Date.parse(b.created_at) - Date.parse(a.created_at);
}

/** Puts one run into a list by id: a changed run replaces its row, a new one
 *  joins in creation order. */
export function upsertRun<T extends { id: string; created_at: string }>(rows: T[], run: T): T[] {
  const index = rows.findIndex((row) => row.id === run.id);
  if (index >= 0) return rows.map((row, i) => (i === index ? { ...row, ...run } : row));
  return [...rows, run].sort(byCreatedDesc);
}

/** Replaces the agent list (the `agent_list` frame). */
export function applyAgentList(agents: Agent[]): void {
  agentStore.update((state) => ({
    ...state,
    agents,
  }));
}

/** Applies one run (the `agent_run` frame): its agent's loaded run list moves,
 *  and every view that keeps its own run rows hears it. A run for an agent
 *  whose seed is still in flight waits for that seed. */
export function applyAgentRun(run: AgentRun): void {
  const state = agentStore.get();
  const agentId = run.agent_id;
  const rows = agentId ? state.runs[agentId] : undefined;
  const hasMemberRoutine = Boolean(
    run.routine_id && state.memberRoutines?.some((routine) => routine.id === run.routine_id),
  );
  if (rows !== undefined || hasMemberRoutine) {
    agentStore.update((cur) => ({
      ...cur,
      ...(agentId && rows !== undefined
        ? { runs: { ...cur.runs, [agentId]: upsertRun(cur.runs[agentId] ?? [], run) } }
        : {}),
      ...(hasMemberRoutine && cur.memberRoutines !== null
        ? {
            memberRoutines: cur.memberRoutines.map((routine) =>
              routine.id === run.routine_id ? { ...routine, last_run: run } : routine,
            ),
          }
        : {}),
    }));
  }
  if (agentId && rows === undefined && seeding.has(sliceKey("runs", agentId))) {
    pendingRuns.set(agentId, upsertRun(pendingRuns.get(agentId) ?? [], run));
  }
  for (const listener of runListeners) listener(run);
}

/** Replaces one agent's thread list (the `agent_threads` frame). */
export function applyAgentThreads(agentId: string, threads: AgentThread[]): void {
  agentStore.update((state) => ({ ...state, threads: { ...state.threads, [agentId]: threads } }));
}

/** Replaces one agent's routines (the `agent_routines` frame). */
export function applyAgentRoutines(agentId: string, routines: AgentRoutine[]): void {
  agentStore.update((state) => ({ ...state, routines: { ...state.routines, [agentId]: routines } }));
}

/** Replaces the caller's member-owned routines (the `routine_list` frame). */
export function applyRoutineList(routines: AgentRoutine[]): void {
  agentStore.update((state) => ({ ...state, memberRoutines: routines }));
}

function dropSeeds(): void {
  pendingRuns.clear();
  seeding.clear();
}

/** A new connection: the per-agent slices may have missed changes while the
 *  socket was down, so they seed again. The agent list stays until the
 *  connect push replaces it. */
export function resetAgentSlices(): void {
  activityList.set(null);
  activityListError.set(null);
  dropSeeds();
  agentStore.update((state) => ({
    ...state,
    runs: {},
    threads: {},
    routines: {},
    errors: {},
    epoch: ++epochCounter,
  }));
}

/** Drops everything; sign-out runs it so one user's agents never reach
 *  the next session. */
export function clearAgentState(): void {
  dropSeeds();
  activityListError.set(null);
  agentStore.set({ ...EMPTY, epoch: ++epochCounter });
}
registerSessionReset(clearAgentState);

/** Seeds one per-agent slice from its HTTP read, unless a frame got there
 *  first. Runs merge: a pushed row is newer than the read. */
function seed(slice: Slice, agentId: string, rows: AgentRun[] | AgentThread[] | AgentRoutine[]): void {
  agentStore.update((state) => {
    if (slice === "runs") {
      const pushed = [...(state.runs[agentId] ?? []), ...(pendingRuns.get(agentId) ?? [])];
      pendingRuns.delete(agentId);
      const read = [...(rows as AgentRun[])].sort(byCreatedDesc);
      return { ...state, runs: { ...state.runs, [agentId]: pushed.reduce((all, run) => upsertRun(all, run), read) } };
    }
    if (state[slice][agentId] !== undefined) return state;
    return { ...state, [slice]: { ...state[slice], [agentId]: rows } };
  });
}

function failSeed(slice: Slice, agentId: string, err: unknown): void {
  if (slice === "runs") pendingRuns.delete(agentId);
  const message = err instanceof Error && err.message ? err.message : "Could not load this list.";
  agentStore.update((state) => ({ ...state, errors: { ...state.errors, [sliceKey(slice, agentId)]: message } }));
}

function clearSeedError(slice: Slice, agentId: string): void {
  const key = sliceKey(slice, agentId);
  agentStore.update((state) => {
    if (!(key in state.errors)) return state;
    const errors = { ...state.errors };
    delete errors[key];
    return { ...state, errors };
  });
}

/** Subscribes to every run frame; views that keep their own run rows (the
 *  such as a Routine's run history) patch from it. */
export function onAgentRun(listener: (run: AgentRun) => void): () => void {
  runListeners.add(listener);
  return () => {
    runListeners.delete(listener);
  };
}

/** The same subscription as a hook. The listener may change every render. */
export function useAgentRunUpdates(listener: (run: AgentRun) => void): void {
  useEffect(() => onAgentRun(listener));
}

/** Every agent the member may see; null until the first push. */
export function useAgentList(): Agent[] | null {
  return agentStore.use((state) => state.agents);
}

/** The member's own routines; null until the first `routine_list` push. */
export function useMemberRoutines(): AgentRoutine[] | null {
  return agentStore.use((state) => state.memberRoutines);
}

/** The native member socket's generation, for views that seed live slices. */
export function useAgentConnectionEpoch(): number {
  return agentStore.use((state) => state.epoch);
}

/** A seeded per-agent slice: `rows` is null until it seeds; `error` says why
 *  the seed failed (rows stay null), and `retry` seeds again. */
export interface SeededSlice<T> {
  rows: T[] | null;
  error: string | null;
  retry: () => void;
}

function useSeededSlice<T>(slice: Slice, agentId: string, load: (id: string) => Promise<T[]>): SeededSlice<T> {
  const rows = agentStore.use((state) => (state[slice][agentId] as T[] | undefined) ?? null);
  const error = agentStore.use((state) => state.errors[sliceKey(slice, agentId)] ?? null);
  const epoch = agentStore.use((state) => state.epoch);
  const needed = rows === null && error === null;
  useEffect(() => {
    if (!needed) return;
    const key = sliceKey(slice, agentId);
    let live = true;
    seeding.add(key);
    const current = () => live && agentStore.get().epoch === epoch;
    load(agentId)
      .then(
        (loaded) => {
          if (current()) seed(slice, agentId, loaded as AgentRun[]);
        },
        (err: unknown) => {
          if (current()) failSeed(slice, agentId, err);
        },
      )
      .finally(() => {
        if (agentStore.get().epoch === epoch) seeding.delete(key);
      });
    return () => {
      live = false;
    };
  }, [slice, agentId, epoch, needed, load]);
  return { rows, error, retry: () => clearSeedError(slice, agentId) };
}

/** One agent's runs, newest first; rows null until seeded. */
export function useAgentRuns(agentId: string): SeededSlice<AgentRun> {
  return useSeededSlice("runs", agentId, listAgentRuns);
}

/** The member's open threads with one agent; rows null until seeded. */
export function useAgentThreads(agentId: string): SeededSlice<AgentThread> {
  return useSeededSlice("threads", agentId, listAgentThreads);
}

/** One agent's routines with their newest runs; rows null until seeded. */
export function useAgentRoutines(agentId: string): SeededSlice<AgentRoutine> {
  return useSeededSlice("routines", agentId, listRoutines);
}
