import { expect, it } from "vitest";
import { namespacedTool } from "../platform/domain/mcp.js";

it("qualifies MCP tool names with their integration namespace", () => {
  expect(namespacedTool("example_mcp", "echo")).toBe("example_mcp_echo");
});
