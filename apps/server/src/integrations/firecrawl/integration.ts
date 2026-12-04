import { mcpIntegration } from "@guild/integration-sdk";

export default mcpIntegration({
  name: "firecrawl",
  title: "Firecrawl",
  version: "2.0.0",
  publisher: "Firecrawl",
  summary: "Read public web pages, search the web, and discover site links through Firecrawl MCP",
  description: "Use scrape to read a public URL, search to find public web results, and map to discover site links.",
  docs_url: "https://github.com/firecrawl/firecrawl-mcp-server",
  categories: ["web"],
  mcp: { url: "http://firecrawl-mcp.example.com:3000/mcp", envelope: false },
  fields: [],
  traits: { web_fetch: "firecrawl_scrape", web_search: "firecrawl_search" },
  tool_classes: {
    firecrawl_scrape: "read",
    firecrawl_search: "read",
    firecrawl_map: "read",
  },
});
