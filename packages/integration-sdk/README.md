# @guild/integration-sdk

The contract between Guild and an integration plugin, the request helpers
every integration builds on, and the `guild-plugin` CLI that packs,
publishes and catalogs plugin bundles. The server's built-in integrations
use the same package.

## Build and ship

```
guild-plugin pack src/integration.ts --out dist
guild-plugin publish dist/acme-1.0.0.guildplugin --server https://guild.example.com --token $GUILD_TOKEN --approve
guild-plugin catalog add dist/acme-1.0.0.guildplugin --index catalog/index.json --name "Acme plugins"
```

`pack` needs Bun. `publish` uploads to one server's registry (`--approve`
with an admin token also approves and installs it). `catalog add` lists the
version in a catalog index; host the index and its `bundles/` folder in a
public repository (served as a URL) or a private GitHub/GitLab repository
(each org reads it with its own GitHub/GitLab integration).

## MCP plugins

A published integration connects to a remote MCP server. Its module
exports `mcpIntegration(...)`: the server, the settings an admin fills in,
and how they reach the server as headers. It declares no tools: Guild
discovers them live once an admin configures the integration.

```ts
import { mcpIntegration } from "@guild/integration-sdk";

export default mcpIntegration({
  name: "acme",
  title: "Acme",
  version: "1.0.0",
  publisher: "Acme",
  summary: "One line for the shop card",
  description: "What the agent reads about this integration",
  docs_url: "https://acme.example/docs/mcp",
  categories: ["crm"],
  mcp: {
    url: "https://mcp.acme.example",
    headers: { Authorization: "Bearer {acme_key}" },
    envelope: false,
  },
  fields: [
    { name: "acme_key", kind: "secret", label: "API key", required: true, default: null,
      help: null, placeholder: null, obtain: "Where the admin gets the value" },
  ],
  // Optional: classes for tools you know, by the server's tool name.
  tool_classes: { delete_record: "admin" },
});
```

Each `{name}` in a header template is replaced by the stored secret of
that name. A header whose secret is not stored is not sent, so an optional
secret field makes an optional header. `envelope: false` keeps Guild's
`x-guild-*` identity headers away from a third-party server.

Each discovered tool is on until an admin turns it off. Its class is the admin's choice,
else `tool_classes`, else the class the server's `readOnlyHint` or
`destructiveHint` suggests, else `read` for a name starting with a read
verb (`get_`, `list_`, `search_` …) and `write` for anything else.

The same module serves both ways:

- **Built in:** a folder under `apps/server/src/integrations/<slug>/`
  (`integration.ts`, `README.md`, `logo.svg`) listed in that directory's
  `index.ts`. It ships with Guild and needs no publishing
  (`stripe/` is the example).
- **Published:** `guild-plugin pack <folder>/integration.ts` writes a bundle
  of `manifest.json`, `README.md` and `logo.svg` with no code, which
  `publish` and `catalog add` handle like any other bundle.

## Catalog format

```json
{
  "format": "guild-plugin-catalog/1",
  "name": "Acme plugins",
  "plugins": [
    {
      "slug": "acme", "title": "Acme", "summary": "…", "publisher": "Acme Inc.",
      "categories": ["search"], "traits": ["web_search"], "docs_url": null,
      "versions": [
        { "version": "1.0.0", "sha256": "<hex>", "bundle": "bundles/acme-1.0.0.guildplugin", "published_at": "…" }
      ]
    }
  ]
}
```

Versions are newest first. `bundle` is a path relative to the index or an
absolute URL; the server refuses bytes that do not match `sha256`.
