// Guild integration calls through a local MCP peer.

import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { NO_REGISTRY } from "./support/no-registry.js";
import { callPlugin } from "../integrations/execute.js";
import { mcpConnect } from "../integrations/mcp.js";

// ---------- MCP tool call (stub peer) ----------

import type { IntegrationCallIdentity } from "../integrations/execute.js";
import type { PluginSecretSource, IntegrationTurn } from "../integrations/plugins.js";
import type { JsonObject } from "../integrations/shared.js";
import type { IntegrationToolSpec } from "../integrations/loader.js";

describe("MCP tools/call (stub peer)", () => {
  let mcp: Server;
  let mcpUrl = "";
  const seen: { path?: string; headers: Record<string, string>; methods: string[]; calls: { tool: string; args: unknown }[] } = {
    headers: {},
    methods: [],
    calls: [],
  };

  beforeAll(async () => {
    mcp = createServer((req, res) => {
      seen.path = req.url;
      if (req.url !== "/mcp" && !req.url?.startsWith("/connectors/")) {
        res.writeHead(404).end();
        return;
      }
      let body = "";
      req.on("data", (c: Buffer) => (body += c));
      req.on("end", () => {
        const msg = JSON.parse(body) as { id: number; method: string; params?: JsonObject };
        seen.headers = Object.fromEntries(Object.entries(req.headers).map(([k, v]) => [k, String(v)]));
        seen.methods.push(msg.method);
        const reply = (result: unknown): void => {
          res.writeHead(200, { "content-type": "application/json" });
          res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result }));
        };
        if (msg.method === "initialize") {
          reply({ protocolVersion: "2025-06-18", capabilities: {}, serverInfo: { name: "stub", version: "0" } });
          return;
        }
        if (msg.method === "tools/call") {
          const args = (msg.params ?? {}) as { name?: string; arguments?: unknown };
          seen.calls.push({ tool: args.name ?? "", args: args.arguments });
          if (args.name === "fail_tool") {
            reply({ content: [{ type: "text", text: "boom" }], isError: true });
            return;
          }
          if (args.name === "web_search") {
            const structuredContent = {
              content: "1. Fixture result\nhttps://example.test/source\nA source snippet\n\n",
              meta: { card: "web", kind: "search", sources: [{ url: "https://example.test/source" }], truncated: false },
            };
            reply({ content: [{ type: "text", text: JSON.stringify(structuredContent) }], structuredContent });
            return;
          }
          if (args.name === "create_issue") {
            const structuredContent = {
              content: "Created issue !9: https://example.test/issues/9",
              meta: { iid: 9, url: "https://example.test/issues/9" },
            };
            reply({ content: [{ type: "text", text: JSON.stringify(structuredContent) }], structuredContent });
            return;
          }
          if (args.name === "multi") {
            reply({
              content: [
                { type: "text", text: "line one" },
                { type: "text", text: "line two" },
              ],
              isError: false,
            });
            return;
          }
          if (args.name === "api") {
            const structuredContent = {
              content: '{"ok":true}',
              meta: { card: "api", kind: "api", status: 200, truncated: false },
            };
            reply({ content: [{ type: "text", text: JSON.stringify(structuredContent) }], structuredContent });
            return;
          }
          reply({ content: [{ type: "text", text: `echo:${JSON.stringify(args.arguments ?? {})}` }], isError: false });
          return;
        }
        reply({});
      });
    });
    await new Promise<void>((resolve) => mcp.listen(0, "127.0.0.1", resolve));
    mcpUrl = `http://127.0.0.1:${(mcp.address() as AddressInfo).port}/mcp`;
  }, 30_000);

  afterAll(async () => {
    await new Promise<void>((resolve) => mcp.close(() => resolve()));
  });

  it("calls a tool through the streamable-HTTP transport and joins the text blocks", async () => {
    const peer = await mcpConnect(mcpUrl, { "x-guild-org": "org-1" });
    const result = await peer.callTool("multi", {});
    expect(result).toEqual({ content: "line one\nline two", isError: false });
    expect(seen.methods.slice(0, 3)).toEqual(["initialize", "notifications/initialized", "tools/call"]);
  });

  it("rides the identity envelope and secret headers onto the transport", async () => {
    const peer = await mcpConnect(mcpUrl, {
      "x-guild-org": "org-1",
      "x-guild-caller": "caller-1",
      "x-guild-acting-as": "member@example.test",
      "x-guild-secret-api_key": "sekret",
    });
    await peer.callTool("echo", { text: "hi" });
    expect(seen.headers["x-guild-org"]).toBe("org-1");
    expect(seen.headers["x-guild-acting-as"]).toBe("member@example.test");
    expect(seen.headers["x-guild-secret-api_key"]).toBe("sekret");
    expect(seen.calls.at(-1)).toEqual({ tool: "echo", args: { text: "hi" } });
  });

  it("maps isError to the result contract, never a thrown transport error", async () => {
    const peer = await mcpConnect(mcpUrl, {});
    const result = await peer.callTool("fail_tool", {});
    expect(result.isError).toBe(true);
    expect(result.content).toBe("boom");
  });

  it("callPlugin sends the organization tool and re-resolved identity through agentgateway", async () => {
    const resolved: string[][] = [];
    const source: PluginSecretSource = {
      config: { mcpGateway: new URL(mcpUrl).origin },
      integrationSecrets: {
        names: async () => ["api_key"],
        resolve: async (_org, _slug, names) => {
          resolved.push(names);
          return [["api_key", "sekret"]];
        },
      },
      masterKey: () => Buffer.alloc(32, 7),
    };
    const spec = {
      name: "echo",
      description: "Echo",
      input_schema: { type: "object" },
    } as unknown as IntegrationToolSpec;
    const turn: IntegrationTurn = {
      slug: "test-mcp",
      kind: "test-mcp",
      description: "test",
      guide: null,
      tools: [{ spec, class: "read", raw: "echo" }],
      rowConfig: { mcp: { url: "https://remote.example.test/mcp" } },
      secretNames: ["api_key"],
      identityKey: "test-mcp",
    };
    const identity: IntegrationCallIdentity = {
      orgId: "org-1",
      callerId: "caller-1",
      callId: "call-1",
      actingAs: "member@example.test",
    };
    const out = await callPlugin({ ...source, ...NO_REGISTRY }, turn, "echo", { text: "hi" }, identity);
    expect(seen.path).toMatch(/^\/connectors\/[a-f0-9]{64}$/);
    expect(out.content).toBe('echo:{"text":"hi"}');
    expect(out.meta).toBeUndefined();
    // Secrets were re-resolved at call time (snapshots never carry values).
    expect(resolved).toEqual([["api_key"]]);
    expect(seen.headers["x-guild-caller"]).toBe("caller-1");
    expect(seen.headers["x-guild-call-id"]).toBe("call-1");

    const search = await callPlugin({ ...source, ...NO_REGISTRY }, { ...turn, slug: "searxng", kind: "searxng" },
      "web_search", { query: "fixture", count: 1 }, identity);
    expect(seen.calls.at(-1)).toEqual({ tool: "web_search", args: { query: "fixture", count: 1 } });
    expect(search).toEqual({
      content: "1. Fixture result\nhttps://example.test/source\nA source snippet\n\n",
      meta: { card: "web", kind: "search", sources: [{ url: "https://example.test/source" }], truncated: false },
    });
    const issue = await callPlugin({ ...source, ...NO_REGISTRY }, { ...turn, slug: "gitlab", kind: "gitlab" },
      "create_issue", { project: "fixture/project", title: "Fixture issue" }, identity);
    expect(issue).toEqual({
      content: "Created issue !9: https://example.test/issues/9",
      meta: { iid: 9, url: "https://example.test/issues/9" },
    });
    const api = await callPlugin({ ...source, ...NO_REGISTRY }, { ...turn, slug: "gitlab", kind: "gitlab" },
      "api", { path: "/projects" }, identity);
    expect(api).toEqual({
      content: '{"ok":true}',
      meta: { card: "api", kind: "api", status: 200, truncated: false },
    });
  });
});
