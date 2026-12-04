// The typed handle proxy in SandboxExecutionEnv repeats the method list in
// HANDLE_METHODS. This test walks the wire table and asserts the proxy
// answers every method it names, so a new handle method cannot land in one
// copy only.

import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { BACKGROUND_CONTEXT } from "@earendil-works/chord/context";
import { NodeExecutionEnv } from "@earendil-works/pi-durable/env/node";
import { ExecutionError, FileError, type Result } from "@earendil-works/pi-durable/env";
import { SandboxExecutionEnv } from "../../sandbox/env.js";
import { decodeValue, encodeValue, HANDLE_METHODS, handleMethodName, LineSplitter, wirePair, type HandleKind } from "../../sandbox/protocol.js";
import { serveEnv } from "../../sandbox/serve.js";

function unwrap<T>(result: Result<T, unknown>): T {
  if (!result.ok) throw new Error(`handle open failed: ${JSON.stringify(result.error)}`);
  return result.value;
}

describe("sandbox handle proxy", () => {
  it("exposes every method HANDLE_METHODS names for its handle kind", async () => {
    const dir = mkdtempSync(path.join(tmpdir(), "guild-sbx-handles-"));
    mkdirSync(path.join(dir, "sub"));
    writeFileSync(path.join(dir, "file.txt"), "one\ntwo\n");
    const served: Promise<void>[] = [];
    const env = new SandboxExecutionEnv({
      id: "sandbox:test",
      cwd: dir,
      connect: async () => {
        const [client, agent] = wirePair();
        served.push(serveEnv(new NodeExecutionEnv({ cwd: dir }), agent));
        return client;
      },
    });
    try {
      const handles: Record<HandleKind, object> = {
        textLineReader: unwrap(await env.openTextLineReader(path.join(dir, "file.txt"), BACKGROUND_CONTEXT)),
        binaryReader: unwrap(await env.openBinaryReader(path.join(dir, "file.txt"), undefined, BACKGROUND_CONTEXT)),
        dirReader: unwrap(await env.openDirReader(path.join(dir, "sub"), BACKGROUND_CONTEXT)),
        watcher: unwrap(await env.watch([{ path: dir }], () => {}, BACKGROUND_CONTEXT)),
      };
      for (const [kind, methods] of Object.entries(HANDLE_METHODS)) {
        const handle = handles[kind as HandleKind] as Record<string, unknown>;
        for (const method of methods) {
          expect(typeof handle[handleMethodName(kind as HandleKind, method)], `${kind}.${method}`).toBe("function");
        }
      }
      for (const [kind, handle] of Object.entries(handles)) {
        const close = (handle as Record<string, (context: typeof BACKGROUND_CONTEXT) => Promise<void>>)[
          handleMethodName(kind as HandleKind, "close")
        ]!;
        await close.call(handle, BACKGROUND_CONTEXT);
      }
    } finally {
      env.disconnect();
      await Promise.all(served);
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe("wire codec", () => {
  it("round-trips bytes, undefined, and env errors", () => {
    const value = {
      bytes: new Uint8Array([0, 1, 255]),
      missing: undefined,
      list: [undefined, 1],
      fileError: new FileError("not_found", "nope", "/x"),
      execError: Object.assign(new ExecutionError("timeout", "slow"), { spillPath: "/tmp/s" }),
    };
    const decoded = decodeValue(JSON.parse(JSON.stringify(encodeValue(value)))) as typeof value;
    expect(decoded.bytes).toEqual(new Uint8Array([0, 1, 255]));
    expect("missing" in decoded && decoded.missing).toBe(undefined);
    expect(decoded.list).toEqual([undefined, 1]);
    expect(decoded.fileError).toBeInstanceOf(FileError);
    expect(decoded.fileError.code).toBe("not_found");
    expect(decoded.fileError.path).toBe("/x");
    expect(decoded.execError).toBeInstanceOf(ExecutionError);
    expect(decoded.execError.spillPath).toBe("/tmp/s");
  });

  it("keeps U+0000 in a call argument, so a binary write is lossless", () => {
    const value = { path: "/tmp/x", content: "PK\u0000tail", "a\u0000b": 1 };
    const decoded = decodeValue(JSON.parse(JSON.stringify(encodeValue(value)))) as typeof value;
    expect(decoded.content).toBe("PK\u0000tail");
    expect(decoded["a\u0000b"]).toBe(1);
  });

  it("splits frames across chunk boundaries and multibyte characters", () => {
    const lines: string[] = [];
    const splitter = new LineSplitter();
    const bytes = Buffer.from('{"a":"é"}\n{"b":1}\n{"c"');
    splitter.push(bytes.subarray(0, 8), (l) => lines.push(l)); // splits é
    splitter.push(bytes.subarray(8), (l) => lines.push(l));
    splitter.push(Buffer.from(":2}\n"), (l) => lines.push(l));
    expect(lines).toEqual(['{"a":"é"}', '{"b":1}', '{"c":2}']);
  });
});
