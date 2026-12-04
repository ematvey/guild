// The integration shop and trait surface: the plugin manifests load, the
// trait tools take Guild-provided names and descriptions, only one
// integration provides a given trait, and hosted adapters declare their MCP contracts.

import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { describe, expect, it } from "vitest";
import { BUILTINS, builtinMcpByName } from "../integrations/loader.js";
import { TRAIT_BINDINGS_KEY } from "../platform/store/org-kv.js";
import { resolveIntegrations } from "../integrations/plugins.js";

const SECRETS: [string, string][] = [["token", "glsa_test"]];

function gateway(rows: { name: string; config: unknown; enabled: boolean }[], bindings: Record<string, string> = {}) {
  // A row names an instance of the kind of the same slug unless it says
  // otherwise: these suites exercise one instance per kind.
  const instances = rows.map((r) => ({ ...r, kind: r.name, label: "" }));
  return {
    objects: { get: async () => Buffer.alloc(0) },
    orgKv: { get: async (_org: string, key: string) => (key === TRAIT_BINDINGS_KEY ? JSON.stringify(bindings) : null) },
    integrations: { listEnabled: async () => instances },
    integrationSecrets: {
      names: async () => [],
      resolve: async () => SECRETS,
    },
    masterKey: () => Buffer.alloc(32, 1),
    registry: {
      approvedBundle: async () => null,
      getVersion: async () => ({ manifest: {}, bundle_sha256: null, object_key: "" }),
      listItems: async () => [],
    },
  };
}

describe("integration catalog", () => {
  it("loads every plugin with a unique slug, a summary, and a logo", () => {
    const names = BUILTINS.map((i) => i.name);
    expect(new Set(names).size).toBe(names.length);
    for (const integration of BUILTINS) {
      expect(integration.summary).not.toBe("");
      expect(integration.description).not.toBe("");
      expect(integration.logo).toContain("<svg");
      expect(integration.tools.every((t) => ["read", "write", "admin"].includes(t.class))).toBe(true);
    }
  });

  it("ships Grafana as a read-only MCP Integration", () => {
    const grafana = builtinMcpByName("grafana")!;
    expect(grafana.manifest["categories"]).toEqual(["observability"]);
    expect(grafana.manifest["tools"]).toMatchObject({ classes: {
      alerting_rules_read: "read",
      get_dashboard_by_uid: "read",
      list_datasources: "read",
      query_loki_logs: "read",
      query_prometheus: "read",
      search_dashboards: "read",
    } });
  });
});

describe("PostHog MCP integration", () => {
  it("declares read access for the seven project tools", () => {
    const posthog = builtinMcpByName("posthog")!.manifest;
    expect(posthog["categories"]).toEqual(["analytics"]);
    expect(posthog["tools"]).toEqual({ classes: {
      query: "read",
      list_insights: "read",
      get_insight: "read",
      list_dashboards: "read",
      get_dashboard: "read",
      list_feature_flags: "read",
      search_persons: "read",
    } });
  });
});

describe("trait tools", () => {
  it("selects an MCP trait provider with its native argument schema", async () => {
    const nativeSchema = {
      type: "object",
      properties: { query: { type: "string" }, limit: { type: "number" } },
      required: ["query"],
    };
    const server = createServer(async (req, res) => {
      const chunks: Uint8Array[] = [];
      for await (const chunk of req) chunks.push(chunk);
      const request = JSON.parse(Buffer.concat(chunks).toString());
      if (request.method === "notifications/initialized") {
        res.writeHead(202).end();
        return;
      }
      const result = request.method === "initialize"
        ? { protocolVersion: "2025-03-26", capabilities: { tools: {} }, serverInfo: { name: "search", version: "1" } }
        : { tools: [{ name: "search", inputSchema: nativeSchema, description: "Search the web" }] };
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ jsonrpc: "2.0", id: request.id, result }));
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    try {
      const url = `http://127.0.0.1:${(server.address() as AddressInfo).port}/mcp`;
      const source = gateway([
        { name: "searxng", config: { base_url: "http://searx.example.com" }, enabled: true },
        { name: "native-search", config: { mcp: { url } }, enabled: true },
      ], { web_search: "native-search" });
      const turns = await resolveIntegrations({
        ...source,
        registry: {
          ...source.registry,
          approvedBundle: async () => ["1", "fixture-sha"],
          getVersion: async () => ({ manifest: { traits: { web_search: "search" } }, bundle_sha256: "fixture-sha", object_key: "" }),
        },
      }, "org-1");
      expect(turns.flatMap((turn) => turn.tools).filter((tool) => tool.trait === "web_search")).toEqual([
        expect.objectContaining({ raw: "search", spec: expect.objectContaining({ parameters: nativeSchema }) }),
      ]);
    } finally {
      server.closeAllConnections();
      await new Promise<void>((resolve, reject) => server.close((error) => error ? reject(error) : resolve()));
    }
  });

  it("keep the provider-prefixed name and use the Guild description", async () => {
    const turns = await resolveIntegrations(
      gateway([{ name: "searxng", config: { base_url: "http://searx.test" }, enabled: true }]),
      "org-1",
    );
    expect(turns).toHaveLength(1);
    const tool = turns[0]!.tools.find((t) => t.trait === "web_search")!;
    expect(tool.spec.name).toBe("searxng_web_search");
    expect(tool.spec.description).toContain("Search the public web");
    expect(tool.raw).toBe("web_search");
  });

  it("fall back to catalog order when the bound provider is not enabled", async () => {
    const turns = await resolveIntegrations(
      gateway([{ name: "searxng", config: { base_url: "http://searx.test" }, enabled: true }], {
        web_search: "firecrawl",
      }),
      "org-1",
    );
    expect(turns[0]!.tools.map((t) => t.spec.name)).toContain("searxng_web_search");
  });

  it("declares Firecrawl's native traits and read-only tools", () => {
    const firecrawl = builtinMcpByName("firecrawl")!.manifest;
    expect(firecrawl["traits"]).toEqual({ web_search: "firecrawl_search", web_fetch: "firecrawl_scrape" });
    expect(firecrawl["tools"]).toEqual({ classes: {
      firecrawl_scrape: "read", firecrawl_search: "read", firecrawl_map: "read",
    } });
  });
});
