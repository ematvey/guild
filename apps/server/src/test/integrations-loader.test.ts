// The plugin loader: built-ins keep their order, two plugins may not share a
// slug, and a manifest that breaks the contract is refused.

import { describe, expect, it } from "vitest";
import { mcpIntegration, type McpIntegrationManifest } from "@guild/integration-sdk";
import { loadBuiltinMcp } from "../integrations/loader.js";
import hubspot from "../integrations/hubspot/integration.js";
import { firstSkill, indexDescription } from "../integrations/plugins.js";

function mcpPlugin(name: string, patch: Partial<McpIntegrationManifest> = {}) {
  return mcpIntegration({
    name,
    title: name,
    version: "1.0.0",
    publisher: "Test",
    summary: "test MCP server",
    description: "",
    docs_url: null,
    categories: [],
    fields: [
      { name: "key", kind: "secret", label: "Key", required: true, default: null, help: null, placeholder: null },
    ],
    mcp: { url: "https://mcp.example.test", headers: { Authorization: "Bearer {key}" }, envelope: false },
    ...patch,
  });
}

describe("loadBuiltinMcp", () => {
  it("serves MCP plugins as registry manifests", () => {
    const plugins = [mcpPlugin("remote", { tool_classes: { pay: "admin" } })];
    const [remote] = loadBuiltinMcp(plugins);
    expect(remote!.manifest).toMatchObject({
      kind: "integration",
      slug: "remote",
      mcp: { url: "https://mcp.example.test", headers: { Authorization: "Bearer {key}" }, envelope: false },
      auth: { kind: "org_secret", secret_names: ["key"] },
      tools: { classes: { pay: "admin" } },
    });
    expect(remote!.manifest["runtime"]).toBeUndefined();
  });

  it("refuses a header template naming no secret field", () => {
    const bad = mcpPlugin("bad", { mcp: { url: "https://mcp.example.test", headers: { "X-Key": "{nope}" } } });
    expect(() => loadBuiltinMcp([bad])).toThrow(/names \{nope\}, which is no secret field/);
  });

  it("carries the skill slugs into the registry manifest", () => {
    const [remote] = loadBuiltinMcp([mcpPlugin("remote", { skills: ["remote-guide"] })]);
    expect(remote!.manifest["skills"]).toEqual(["remote-guide"]);
  });

  it("refuses a non-http server URL and duplicate slugs", () => {
    expect(() => loadBuiltinMcp([mcpPlugin("ftp", { mcp: { url: "ftp://x" } })])).toThrow(/mcp.url/);
    expect(() => loadBuiltinMcp([mcpPlugin("dup"), mcpPlugin("dup")])).toThrow(/two plugins declare this slug/);
  });
});

describe("integration catalog descriptions", () => {
  it("chooses the first guide skill when present", () => {
    expect(firstSkill({skills:["hubspot-analytics", "hubspot"]})).toBe("hubspot-analytics");
    expect(firstSkill({})).toBeNull();
  });

  it("indexes an integration by its summary, one line", () => {
    expect(indexDescription({ summary: "HubSpot CRM\nsearch", description: "long prose" })).toBe("HubSpot CRM search");
    expect(indexDescription({ description: "v1 bundle\nonly prose" })).toBe("v1 bundle only prose");
    expect(indexDescription({ summary: "  " })).toBe("");
  });
});

describe("HubSpot MCP integration", () => {
  it("requires write access for CRM mutations and directory reads", () => {
    const connector = loadBuiltinMcp([hubspot])[0]!;
    expect(connector.manifest.tools).toMatchObject({ classes: {
      search_deals: "read",
      batch_read_associations: "read",
      get_email_events: "read",
      create_object: "write",
      batch_upsert: "write",
      list_hubspot_users: "write",
      list_object_schemas: "write",
    } });
  });
});
