import { createHash } from "node:crypto";
import { mcpRegistryManifest, type McpIntegrationManifest } from "@guild/integration-sdk";
import { packBundle } from "../../platform/bundle.js";

function fixtureManifest(slug: string, version: string, url: string): McpIntegrationManifest {
  return {
    name: slug,
    title: `Acme ${slug}`,
    version,
    publisher: "Acme",
    summary: "Acme test plugin",
    description: "A plugin the tests build in memory.",
    docs_url: null,
    categories: ["test"],
    traits: { web_search: "search" },
    mcp: { url, headers: { Authorization: "Bearer {token}" }, envelope: false },
    fields: [
      {
        name: "greeting",
        kind: "string",
        label: "Greeting",
        required: false,
        default: "hi",
        help: null,
        placeholder: null,
      },
      {
        name: "token",
        kind: "secret",
        label: "Token",
        required: true,
        default: null,
        help: null,
        placeholder: null,
        obtain: "Create one under **Settings → Tokens**.",
      },
    ],
    tool_classes: { echo: "read", search: "read" },
  };
}

export function fixtureMcpBundle(
  slug: string,
  version: string,
  url: string,
  opts: { readme?: string; legacyCode?: boolean } = {},
): { bytes: Buffer; sha256: string } {
  const manifest = mcpRegistryManifest(fixtureManifest(slug, version, url));
  if (opts.legacyCode) {
    delete manifest.mcp;
    manifest.runtime = "code";
  }
  const bytes = packBundle({
    "manifest.json": JSON.stringify(manifest),
    "logo.svg": "<svg/>",
    ...(opts.legacyCode ? { "plugin.js": "throw new Error('archive must never execute')" } : {}),
    ...(opts.readme ? { "README.md": opts.readme } : {}),
  });
  return { bytes, sha256: createHash("sha256").update(bytes).digest("hex") };
}
