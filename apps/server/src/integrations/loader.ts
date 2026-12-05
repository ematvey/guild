// Loads and validates the built-in MCP integration manifests.

import { readFileSync } from "node:fs";
import { mcpRegistryManifest, type McpIntegrationPlugin } from "@guild/integration-sdk";
import { validateV2, type Manifest } from "../platform/registry-manifest.js";
import { templateSecretNames, validateHeaderTemplates } from "./mcp-headers.js";
import { PLUGINS } from "./index.js";
import type { JsonObject } from "./shared.js";

export interface IntegrationToolSpec {
  name: string;
  description: string;
  /** JSON Schema object. */
  parameters: unknown;
}

/** One file of the plugin folder as text: logo.svg (a plugin without one
 *  gets the shop's monogram fallback) or README.md. Missing reads as "". */
function fileIn(dir: URL, name: string): string {
  try {
    return readFileSync(new URL(name, dir), "utf8");
  } catch {
    return "";
  }
}

function pluginDir(slug: string): URL {
  return new URL(`./${slug}/`, import.meta.url);
}

const SLUG = /^[a-z0-9][a-z0-9_-]{0,63}$/;
const TOOL_CLASSES = new Set(["read", "write", "admin"]);

function fail(slug: string, message: string): never {
  throw new Error(`integration ${slug}: ${message}`);
}

function assertUniqueSlugs(plugins: McpIntegrationPlugin[]): void {
  const seen = new Set<string>();
  for (const plugin of plugins) {
    if (seen.has(plugin.manifest.name)) fail(plugin.manifest.name, "two plugins declare this slug");
    seen.add(plugin.manifest.name);
  }
}

/** A built-in MCP plugin: its registry-shaped manifest and pages. */
export interface BuiltinMcp {
  name: string;
  manifest: JsonObject;
  logo: string;
  readme: string;
}

/** The built-in MCP plugins, each manifest validated as a registry bundle's
 *  would be, and every header template naming a declared secret field. */
export function loadBuiltinMcp(plugins: McpIntegrationPlugin[]): BuiltinMcp[] {
  assertUniqueSlugs(plugins);
  return plugins.map((plugin) => {
    const m = plugin.manifest;
    if (typeof m.name !== "string" || !SLUG.test(m.name)) fail(String(m.name), "slug must be [a-z0-9_-], at most 64 chars");
    const manifest = mcpRegistryManifest(m) as JsonObject;
    try {
      validateV2(manifest as unknown as Manifest);
      validateHeaderTemplates(m.mcp.headers ?? {});
    } catch (error) {
      fail(m.name, (error as Error).message);
    }
    const secrets = new Set(m.fields.filter((f) => f.kind === "secret").map((f) => f.name));
    for (const name of templateSecretNames(m.mcp.headers ?? {})) {
      if (!secrets.has(name)) fail(m.name, `header template names {${name}}, which is no secret field`);
    }
    for (const [tool, cls] of Object.entries(m.tool_classes ?? {})) {
      if (!TOOL_CLASSES.has(cls)) fail(m.name, `tool ${tool} has unknown class ${cls}`);
    }
    const dir = pluginDir(m.name);
    return { name: m.name, manifest, logo: fileIn(dir, "logo.svg"), readme: fileIn(dir, "README.md") };
  });
}

export const BUILTIN_MCP: BuiltinMcp[] = loadBuiltinMcp(PLUGINS);

export function builtinMcpByName(name: string): BuiltinMcp | undefined {
  return BUILTIN_MCP.find((p) => p.name === name);
}

/** True when a built-in MCP integration owns the slug: no registry item,
 *  catalog install or org MCP server may take it. */
export function isBuiltinSlug(name: string): boolean {
  return builtinMcpByName(name) !== undefined;
}
