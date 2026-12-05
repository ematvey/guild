import { mcpIntegration } from "@guild/integration-sdk";

export default mcpIntegration({
  name: "slack",
  title: "Slack",
  version: "2.0.0",
  publisher: "Slack MCP Server contributors",
  summary: "List Slack channels, read channel history, and find users through Slack MCP",
  description: "List channels to obtain a channel ID, then read its history. Search users by name. The configured Slack bot determines channel access.",
  docs_url: "https://github.com/korotovsky/slack-mcp-server",
  categories: ["messaging"],
  mcp: {
    url: "http://slack-mcp.example.com:13080/mcp",
    headers: { Authorization: "Bearer {caller_token}" },
    envelope: false,
  },
  fields: [
    {
      name: "caller_token",
      kind: "secret",
      label: "Slack MCP caller token",
      required: true,
      default: null,
      placeholder: "Caller token",
      help: "The credential accepted by the private agentgateway route for Slack MCP.",
    },
  ],
  tool_classes: {
    channels_list: "read",
    conversations_history: "read",
    users_search: "read",
    conversations_add_message: "write",
  },
});
