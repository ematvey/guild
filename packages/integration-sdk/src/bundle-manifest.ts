import type { McpIntegrationManifest } from "./types.js";

/** The registry manifest.json of an MCP plugin: its server, settings and
 *  any declared tool classes. It lists no tools; they are discovered live. */
export function mcpRegistryManifest(m: McpIntegrationManifest): Record<string, unknown> {
  return {
    kind: "integration",
    slug: m.name,
    version: m.version,
    title: m.title,
    summary: m.summary,
    description: m.description,
    publisher: m.publisher,
    docs_url: m.docs_url,
    categories: m.categories,
    mcp: { url: m.mcp.url, headers: m.mcp.headers ?? {}, envelope: m.mcp.envelope !== false },
    auth: {
      kind: "org_secret",
      secret_names: m.fields.filter((f) => f.kind === "secret").map((f) => f.name),
      identity_key: "email",
    },
    settings: { fields: m.fields },
    ...(m.traits === undefined ? {} : { traits: m.traits }),
    tools: { classes: { ...(m.tool_classes ?? {}) } },
    ...(m.skills === undefined ? {} : { skills: [...m.skills] }),
  };
}
