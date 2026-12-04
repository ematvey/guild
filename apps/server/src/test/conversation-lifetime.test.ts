import { afterEach, describe, expect, it, vi } from "vitest";
import { BACKGROUND_CONTEXT as context } from "@earendil-works/chord/context";
import { createModels } from "@earendil-works/pi-ai";
import { createRegistry, Harness, MemoryStorage } from "@earendil-works/pi-durable";
import { ConversationHost } from "../harness/conversation-host.js";
import { ConversationAdmissions } from "../harness/operations.js";
import { namespacedTool } from "../platform/domain/mcp.js";
import { toolSchema, toolDetails } from "../harness/tool-schema.js";

afterEach(() => vi.useRealTimers());
describe("conversation ownership", () => {
  it("closes a resumed candidate when initialization fails and can open again", async () => {
    const host = new ConversationHost();
    const create = async () => {
      const storage = new MemoryStorage();
      return {
        storage,
        harness: await Harness.open(storage, { registry: createRegistry(), models: createModels() }, context),
        watches: new Map(),
      };
    };
    const candidate = await create();
    await expect(
      host.replace(
        async () => candidate,
        async (value) => {
          value.harness.resume();
          throw new Error("reconciliation unavailable");
        },
        () => {},
      ),
    ).rejects.toThrow("reconciliation unavailable");
    expect((await candidate.harness.closed).kind).toBe("closed");
    expect(host.value).toBeUndefined();
    await host.replace(
      create,
      async () => {},
      () => {},
    );
    expect(host.value).toBeDefined();
    await host.close();
    expect(host.value).toBeUndefined();
  });
  it("Stop cancels both discovering and waiting admissions while other chats proceed", async () => {
    const admissions = new ConversationAdmissions();
    let release!: () => void;
    const barrier = new Promise<void>((resolve) => {
      release = resolve;
    });
    const active = admissions.run("a", async (signal) => {
      await barrier;
      signal.throwIfAborted();
      return "admitted";
    });
    const queued = admissions.run("a", async () => "should not be admitted");
    const activeFailure = expect(active).rejects.toThrow("admission cancelled");
    const queuedFailure = expect(queued).rejects.toThrow("admission cancelled");
    admissions.cancel("a");
    expect(await admissions.run("b", async () => "other chat")).toBe("other chat");
    release();
    await activeFailure;
    await queuedFailure;
    expect(await admissions.run("a", async () => "new input")).toBe("new input");
    await admissions.close();
  });
  it("uses the shared tool naming rule and validates external schemas/metadata", () => {
    expect(namespacedTool("example_mcp", "echo")).toBe("example_mcp_echo");
    expect(() => toolSchema({ type: "string" })).toThrow("type object");
    expect(() => toolDetails({ value: Infinity })).toThrow("must be JSON");
    expect(toolDetails({ calls: [] })).toEqual({ calls: [] });
  });
});
