// Manifest contract for an MCP integration and its settings.

/** One admin-facing settings field (the shop's configure form schema). */
export interface IntegrationField {
  name: string;
  /** string | text | number | boolean | secret */
  kind: string;
  label: string | null;
  required: boolean;
  default: unknown;
  help: string | null;
  placeholder: string | null;
  /** Markdown: where an admin gets this value (a secret's console page,
   *  the scopes to grant). The setup page shows it beside the field. */
  obtain?: string | null;
}

/** A trait is a capability with a Guild-provided name and description; the
 *  integration supplies the implementation. The map value is the provider's
 *  own tool name. */
export type IntegrationTraits = Record<string, string>;

/** A remote MCP server an MCP plugin wraps. Each `{name}` in a header
 *  value is replaced by the stored secret of that name; a header whose
 *  secret is not stored is not sent. */
export interface McpServer {
  url: string;
  headers?: Record<string, string>;
  /** Send Guild's `x-guild-*` identity headers. Default true; a
   *  third-party server should get false. */
  envelope?: boolean;
}

export interface McpIntegrationManifest {
  name: string;
  title: string;
  version: string;
  publisher: string;
  /** One line for the shop card. */
  summary: string;
  /** Markdown the agent reads about the integration; the people-facing
   *  landing page is the plugin's README.md. */
  description: string;
  docs_url: string | null;
  categories: string[];
  /** The settings form; secret-kind fields are what the header templates
   *  reference. */
  fields: IntegrationField[];
  mcp: McpServer;
  /** Classes for tools the server serves, by the server's tool name. A tool
   *  not named here takes the admin's choice, else the class its read-only
   *  and destructive hints and its name suggest. */
  tool_classes?: Record<string, "read" | "write" | "admin">;
  /** Trait IDs mapped to native MCP tool names. */
  traits?: IntegrationTraits;
  /** Skill slugs that document this server. The first one is what
   *  `<slug>_guide` returns; with none, the Turn has no guide tool. */
  skills?: readonly string[];
}

/** A plugin that wraps a remote MCP server. */
export interface McpIntegrationPlugin {
  kind: "mcp";
  manifest: McpIntegrationManifest;
}

/** Declares a plugin that wraps a remote MCP server. */
export function mcpIntegration(manifest: McpIntegrationManifest): McpIntegrationPlugin {
  return { kind: "mcp", manifest };
}

export function isMcpPlugin(plugin: unknown): plugin is McpIntegrationPlugin {
  return plugin !== null && typeof plugin === "object" && "kind" in plugin && plugin.kind === "mcp"
    && "manifest" in plugin && plugin.manifest !== null && typeof plugin.manifest === "object";
}
