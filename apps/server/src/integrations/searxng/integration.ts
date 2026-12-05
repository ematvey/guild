import { mcpIntegration } from "@guild/integration-sdk";

export default mcpIntegration({
  name: "searxng",
  title: "SearXNG",
  version: "2.0.0",
  publisher: "Guild",
  summary: "Web search through a SearxNG instance",
  description: "Search the public web through a SearXNG route in Agent Gateway.",
  docs_url: "https://docs.searxng.org/",
  categories: ["search"],
  mcp: {
    url: "https://search.example.com/guild-mcp",
    headers: { "X-SearXNG-MCP-Caller": "{caller_token}" },
    envelope: false,
  },
  fields: [{
    name: "caller_token",
    kind: "secret",
    label: "SearXNG MCP caller token",
    required: true,
    default: null,
    placeholder: "Caller token",
    help: "The credential accepted by the private SearXNG route in Agent Gateway.",
  }],
  traits: { web_search: "web_search" },
  tool_classes: { web_search: "read" },
});
