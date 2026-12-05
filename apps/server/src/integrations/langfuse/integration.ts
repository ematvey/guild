import { mcpIntegration } from "@guild/integration-sdk";

export default mcpIntegration({
  name: "langfuse",
  title: "Langfuse",
  version: "2.0.0",
  publisher: "Guild",
  summary: "Read Langfuse observations and prompts through MCP",
  description: "Use a read-only Agent Gateway route to inspect one Langfuse project's observations and prompts.",
  docs_url: "https://langfuse.com/docs",
  categories: ["observability"],
  mcp: {
    url: "https://langfuse.example.com/guild-mcp",
    headers: { "X-Langfuse-MCP-Caller": "{caller_token}" },
    envelope: false,
  },
  fields: [{
    name: "caller_token",
    kind: "secret",
    label: "Langfuse MCP caller token",
    required: true,
    default: null,
    placeholder: "Caller token",
    help: "The credential accepted by the private Langfuse route in Agent Gateway.",
  }],
  tool_classes: {
    listObservations: "read",
    getObservation: "read",
    listPrompts: "read",
    getPrompt: "read",
  },
});
