// @vitest-environment happy-dom
// The agent store applies pushed frames: the list replaces, a run upserts
// into its agent's loaded list and reaches run listeners, a per-agent slice
// seeds over HTTP only until a frame owns it, and a reconnect re-seeds.
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Agent, AgentRun, AgentThread } from "./agents-api";
import { makeRoutine, makeRun, makeThread } from "./test-fixtures";
import { resetSessionState } from "../../lib/session-reset";

const api = vi.hoisted(() => ({
  listAgentRuns: vi.fn(),
  listAgentThreads: vi.fn(),
  listRoutines: vi.fn(),
}));
vi.mock("./agents-api", () => api);

import {
  applyAgentList,
  applyAgentRun,
  applyAgentThreads,
  applyRoutineList,
  clearAgentState,
  onAgentRun,
  resetAgentSlices,
  useAgentList,
  useAgentRuns,
  useAgentThreads,
  useMemberRoutines,
} from "./agents-store";

function run(id: string, status: AgentRun["status"], created_at: string): AgentRun {
  return makeRun({ id, status, created_at });
}

function thread(id: string, title: string): AgentThread {
  return makeThread({ id, chat_id: `chat-${id}`, title });
}

afterEach(() => {
  cleanup();
  clearAgentState();
  vi.clearAllMocks();
});

describe("agents store", () => {
  it("replaces the agent list on every agent_list frame", () => {
    const { result } = renderHook(() => useAgentList());
    expect(result.current).toBeNull();
    act(() => applyAgentList([{ id: "a1", name: "one" } as Agent]));
    expect(result.current?.map((a) => a.name)).toEqual(["one"]);
    act(() => applyAgentList([{ id: "a1", name: "renamed" } as Agent]));
    expect(result.current?.map((a) => a.name)).toEqual(["renamed"]);
  });

  it("seeds runs once, then upserts pushed runs and tells run listeners", async () => {
    api.listAgentRuns.mockResolvedValue([run("r1", "succeeded", "2026-11-01T00:00:00Z")]);
    const heard: string[] = [];
    const off = onAgentRun((r) => heard.push(`${r.id}:${r.status}`));
    const { result } = renderHook(() => useAgentRuns("a1"));
    await waitFor(() => expect(result.current.rows).not.toBeNull());
    act(() => applyAgentRun(run("r2", "running", "2026-11-02T00:00:00Z")));
    expect(result.current.rows?.map((r) => `${r.id}:${r.status}`)).toEqual(["r2:running", "r1:succeeded"]);
    act(() => applyAgentRun(run("r2", "succeeded", "2026-11-02T00:00:00Z")));
    expect(result.current.rows?.map((r) => `${r.id}:${r.status}`)).toEqual(["r2:succeeded", "r1:succeeded"]);
    expect(heard).toEqual(["r2:running", "r2:succeeded"]);
    expect(api.listAgentRuns).toHaveBeenCalledTimes(1);
    off();
  });

  it("lets a thread frame win over a late seed and re-seeds after a reconnect", async () => {
    let resolveSeed: (rows: AgentThread[]) => void = () => {};
    api.listAgentThreads.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveSeed = resolve;
      }),
    );
    const { result } = renderHook(() => useAgentThreads("a1"));
    act(() => applyAgentThreads("a1", [thread("t1", "pushed")]));
    await act(async () => {
      resolveSeed([thread("t1", "stale")]);
    });
    expect(result.current.rows?.map((t) => t.title)).toEqual(["pushed"]);

    api.listAgentThreads.mockResolvedValueOnce([thread("t1", "after reconnect")]);
    act(() => resetAgentSlices());
    await waitFor(() => expect(result.current.rows?.map((t) => t.title)).toEqual(["after reconnect"]));
  });

  it("keeps a run pushed before its agent's seed and merges it over the read", async () => {
    let resolveSeed: (rows: AgentRun[]) => void = () => {};
    api.listAgentRuns.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveSeed = resolve;
      }),
    );
    const { result } = renderHook(() => useAgentRuns("a1"));
    act(() => applyAgentRun(run("r2", "succeeded", "2026-11-02T00:00:00Z")));
    expect(result.current.rows).toBeNull();
    await act(async () => {
      resolveSeed([run("r2", "running", "2026-11-02T00:00:00Z"), run("r1", "succeeded", "2026-11-01T00:00:00Z")]);
    });
    expect(result.current.rows?.map((r) => `${r.id}:${r.status}`)).toEqual(["r2:succeeded", "r1:succeeded"]);
  });

  it("reports a failed seed as an error, not an empty list, and retries", async () => {
    api.listAgentThreads.mockRejectedValueOnce(new Error("offline"));
    const { result } = renderHook(() => useAgentThreads("a1"));
    await waitFor(() => expect(result.current.error).toBe("offline"));
    expect(result.current.rows).toBeNull();
    api.listAgentThreads.mockResolvedValueOnce([thread("t1", "back")]);
    act(() => result.current.retry());
    await waitFor(() => expect(result.current.rows?.map((t) => t.title)).toEqual(["back"]));
    expect(result.current.error).toBeNull();
  });

  it("drops a seed that lands after sign-out", async () => {
    let resolveSeed: (rows: AgentThread[]) => void = () => {};
    api.listAgentThreads.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveSeed = resolve;
      }),
    );
    api.listAgentThreads.mockReturnValue(new Promise(() => {}));
    const { result } = renderHook(() => useAgentThreads("a1"));
    act(() => resetSessionState());
    await act(async () => {
      resolveSeed([thread("t1", "previous user")]);
    });
    expect(result.current.rows).toBeNull();
  });

  it("updates member routines live on routine_list frames and resets on clear", () => {
    const { result } = renderHook(() => useMemberRoutines());
    expect(result.current).toBeNull();

    act(() =>
      applyRoutineList([
        makeRoutine({
          id: "rt-1",
          owner_user_id: "u1",
          delivery_chat_id: "chat-1",
          enabled: true,
          consecutive_failures: 0,
          auto_paused_at: null,
        }),
      ]),
    );
    expect(result.current).toHaveLength(1);
    expect(result.current?.[0]).toMatchObject({ id: "rt-1", enabled: true, consecutive_failures: 0 });

    act(() =>
      applyAgentRun(
        makeRun({
          id: "run-fail-3",
          routine_id: "rt-1",
          status: "failed",
          created_at: "2026-11-03T09:00:12Z",
        }),
      ),
    );
    expect(result.current?.[0]?.last_run?.status).toBe("failed");

    act(() =>
      applyRoutineList([
        makeRoutine({
          id: "rt-1",
          owner_user_id: "u1",
          delivery_chat_id: "chat-1",
          enabled: false,
          consecutive_failures: 3,
          auto_paused_at: "2026-11-03T09:00:12Z",
        }),
      ]),
    );
    expect(result.current?.[0]).toMatchObject({
      id: "rt-1",
      enabled: false,
      consecutive_failures: 3,
      auto_paused_at: "2026-11-03T09:00:12Z",
    });

    act(() => clearAgentState());
    expect(result.current).toBeNull();
  });
});
