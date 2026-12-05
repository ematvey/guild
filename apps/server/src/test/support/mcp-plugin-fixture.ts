import { createHash } from "node:crypto";
import { registryManifest, type IntegrationManifest } from "@guild/integration-sdk";
import { packBundle } from "../../platform/bundle.js";

function fixtureManifest(slug: string, version: string): IntegrationManifest {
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
    auth_kind: "org_secret",
    identity_key: "email",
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
    tools: [
      { name: "echo", class: "read", description: "Echo the text", parameters: { type: "object" } },
      { name: "search", class: "read", description: "Search", parameters: { type: "object" } },
    ],
  };
}

export function fixtureMcpBundle(
  slug: string,
  version: string,
  url: string,
  opts: { readme?: string; legacyCode?: boolean } = {},
): { bytes: Buffer; sha256: string } {
  const manifest = registryManifest(fixtureManifest(slug, version));
  if (!opts.legacyCode) {
    delete manifest.runtime;
    manifest.mcp = { url, headers: { Authorization: "Bearer {token}" }, envelope: false };
  }
  const bytes = packBundle({
    "manifest.json": JSON.stringify(manifest),
    "logo.svg": "<svg/>",
    ...(opts.legacyCode ? { "plugin.js": "throw new Error('archive must never execute')" } : {}),
    ...(opts.readme ? { "README.md": opts.readme } : {}),
  });
  return { bytes, sha256: createHash("sha256").update(bytes).digest("hex") };
}
