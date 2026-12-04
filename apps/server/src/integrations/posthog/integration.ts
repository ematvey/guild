import { mcpIntegration } from "@guild/integration-sdk";

export default mcpIntegration({
  name: "posthog",
  title: "PostHog",
  version: "2.0.0",
  publisher: "Guild",
  summary: "Query one PostHog project and read its analytics and feature flags",
  description: "Run HogQL and read insights, dashboards, feature flags, and person profiles through a project-scoped agentgateway route.",
  docs_url: "https://posthog.com/docs/api",
  categories: ["analytics"],
  mcp: {
    url: "https://posthog.example.com/guild-mcp",
    headers: {
      "X-PostHog-MCP-Caller": "{caller_token}",
      "X-PostHog-Upstream-Token": "{api_key}",
    },
    envelope: false,
  },
  fields: [
    {
      name: "caller_token",
      kind: "secret",
      label: "PostHog MCP caller token",
      required: true,
      default: null,
      placeholder: "Caller token",
      help: "The credential accepted by the private project route in agentgateway.",
    },
    {
      name: "api_key",
      kind: "secret",
      label: "PostHog API key",
      required: true,
      default: null,
      placeholder: "Personal API key",
      help: "The project-scoped PostHog personal API key used by agentgateway.",
    },
  ],
  tool_classes: {
    query: "read",
    list_insights: "read",
    get_insight: "read",
    list_dashboards: "read",
    get_dashboard: "read",
    list_feature_flags: "read",
    search_persons: "read",
  },
});
