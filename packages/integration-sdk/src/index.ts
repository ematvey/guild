// Integration manifests and helpers for built-in connectors and MCP integrations.

export type {
  GuildPlugin,
  IntegrationField,
  IntegrationManifest,
  IntegrationPlugin,
  IntegrationToolDecl,
  IntegrationTraits,
  McpIntegrationManifest,
  McpIntegrationPlugin,
  McpServer,
} from "./types.js";
export { isMcpPlugin, mcpIntegration } from "./types.js";
export * from "./shared.js";
export { PROBE_TIMEOUT_MS, probe } from "./probe.js";
export { assertPublicFetchTarget } from "./fetch-target.js";
export { isNonPublicAddress } from "./ip-guard.js";
export { apiTool } from "./api-tool.js";
export { traitNames, traitSpec, type TraitSpec } from "./traits.js";
export { mcpRegistryManifest } from "./bundle-manifest.js";
