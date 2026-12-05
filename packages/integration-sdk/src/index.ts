// MCP integration manifests and catalog helpers.

export type {
  IntegrationField,
  IntegrationTraits,
  McpIntegrationManifest,
  McpIntegrationPlugin,
  McpServer,
} from "./types.js";
export { isMcpPlugin, mcpIntegration } from "./types.js";
export { assertPublicFetchTarget } from "./fetch-target.js";
export { isNonPublicAddress } from "./ip-guard.js";
export { traitNames, traitSpec, type TraitSpec } from "./traits.js";
export { mcpRegistryManifest } from "./bundle-manifest.js";
