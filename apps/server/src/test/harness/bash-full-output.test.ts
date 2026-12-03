// A large bash result keeps one pointer: the harness full-output file inside
// the call's own environment. The read tool opens it. The chat mints no
// second artifact and no second path for the same result.

import { describe, expect, it } from "vitest";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { NodeExecutionEnv } from "@earendil-works/pi-durable/env/node";
import { createBashTool, createReadTool } from "@earendil-works/pi-durable/tools";

function env(): NodeExecutionEnv {
  return new NodeExecutionEnv({ cwd: mkdtempSync(path.join(tmpdir(), "guild-bash-full-")) });
}

interface ShellResult {
  structuredOutput?: { output: string; truncated: boolean; fullOutputPath?: string };
}

describe("a bash result past the retained window", () => {
  it("points at a file the read tool opens in the same environment", async () => {
    const sandbox = env();
    const diagnostics: { message?: string }[] = [];
    const api = {
      env: sandbox,
      output: () => {},
      retainedOutput: () => ({ text: "x".repeat(64), truncated: true }),
      diagnostic: (diagnostic: { message?: string }) => diagnostics.push(diagnostic),
    };

    const result = (await createBashTool().execute(
      { command: `python3 -c "print('y' * 200000)"` },
      api as never,
      {} as never,
    )) as ShellResult;

    const pointer = result.structuredOutput?.fullOutputPath;
    expect(pointer).toBeTruthy();
    // The pointer is a real path in the call's own environment, not a
    // server-side artifact name.
    expect(pointer).not.toContain(".guild/artifacts");
    expect(diagnostics.some((d) => d.message === `Full output: ${pointer}`)).toBe(true);

    const read = (await createReadTool().execute(
      { path: pointer!, limit: 1 },
      { env: sandbox } as never,
      {} as never,
    )) as {
      output: { type: string; text?: string }[];
    };
    const text = read.output.map((part) => part.text ?? "").join("");
    expect(text.length).toBeGreaterThan(0);
    expect(text).toMatch(/^y+$/);
  });
});
