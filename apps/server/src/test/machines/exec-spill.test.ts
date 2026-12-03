// The machine's shell answers with the path of its full-output file, and the
// env hands that path back to the caller — the same contract the sandbox
// keeps, so one mechanism covers every executor.

import { describe, expect, it } from "vitest";
import { MachineExecutionEnv, type MachineDispatch, type MachineToolOutcome } from "../../machines/dispatch.js";

type Call = Parameters<MachineDispatch["dispatch"]>[0];

type Dispatch = Pick<MachineDispatch, "dispatch">;

function engine(meta: unknown): { dispatch: Dispatch; calls: Call[] } {
  const calls: Call[] = [];
  const dispatch: Dispatch = {
    async dispatch(call): Promise<MachineToolOutcome> {
      calls.push(call);
      return { content: "exit code: 0\n--- stdout ---\nhi\n", is_error: false, meta, images: [] };
    },
  };
  return { dispatch, calls };
}

function env(dispatch: Dispatch): MachineExecutionEnv {
  return new MachineExecutionEnv({
    dispatch,
    machineId: "01a1b0c0-0000-7000-8000-000000000001" as never,
    orgId: "01a1b0c0-0000-7000-8000-000000000002" as never,
    chatId: "01a1b0c0-0000-7000-8000-000000000003" as never,
    workdir: "/home/user/project",
    timeoutMs: 30_000,
    stage: async () => "01a1b0c0-0000-7000-8000-000000000004",
  });
}

describe("machine exec and the full-output file", () => {
  it("sends the caller's spill threshold and returns the file path", async () => {
    const path = "/home/user/project/.guild/full-output/execute-1-2.log";
    const { dispatch, calls } = engine({ card: "terminal", exit_code: 0, full_output_path: path });

    const result = await env(dispatch).exec("ls", { spill: { afterBytes: 51_200, afterLines: 2000 } }, {} as never);

    expect(calls[0]?.name).toBe("execute");
    expect(calls[0]?.args).toMatchObject({
      command: "ls",
      spill_after_bytes: 51_200,
      spill_after_lines: 2000,
    });
    expect(result).toEqual({ ok: true, value: { exitCode: 0, spillPath: path } });
  });

  it("sends no threshold and returns no path when the caller asks for no spill", async () => {
    const { dispatch, calls } = engine({ card: "terminal", exit_code: 0 });

    const result = await env(dispatch).exec("ls", undefined, {} as never);

    expect(calls[0]?.args).not.toHaveProperty("spill_after_bytes");
    expect(calls[0]?.args).not.toHaveProperty("spill_after_lines");
    expect(result).toEqual({ ok: true, value: { exitCode: 0 } });
  });

  it("returns no path when the machine wrote no file", async () => {
    const { dispatch } = engine({ card: "terminal", exit_code: 0, full_output_path: 42 });

    const result = await env(dispatch).exec("ls", { spill: { afterBytes: 1024, afterLines: 10 } }, {} as never);

    expect(result).toEqual({ ok: true, value: { exitCode: 0 } });
  });
});
