import { afterEach,describe,expect,it,vi } from "vitest";
import { namespacedTool } from "../platform/domain/mcp.js";
import { toolSchema,toolDetails } from "../harness/tool-schema.js";

afterEach(() => vi.useRealTimers());
describe("conversation ownership", () => {
  it("uses the shared tool naming rule and validates external schemas/metadata", () => {
    expect(namespacedTool("example_mcp", "echo")).toBe("example_mcp_echo");
    expect(() => toolSchema({ type: "string" })).toThrow("type object");
    expect(() => toolDetails({ value: Infinity })).toThrow("must be JSON");
    expect(toolDetails({ calls: [] })).toEqual({ calls: [] });
  });
});
