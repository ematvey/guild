import { mcpIntegration } from "@guild/integration-sdk";

export default mcpIntegration({
  name: "atlassian",
  title: "Atlassian",
  version: "2.0.0",
  publisher: "MCP Atlassian contributors",
  summary: "Search Jira and Confluence, read issues and pages, and create approved Confluence pages",
  description: "Search Jira with JQL and Confluence with CQL. Read issues by key and pages by ID. Access and approvals come from the selected Integration.",
  docs_url: "https://github.com/sooperset/mcp-atlassian",
  categories: ["project-management"],
  mcp: {
    url: "http://atlassian-mcp.example.com:8000/mcp",
    headers: { Authorization: "Bearer {caller_token}" },
    envelope: false,
  },
  fields: [
    {
      name: "caller_token",
      kind: "secret",
      label: "Atlassian MCP caller token",
      required: true,
      default: null,
      placeholder: "Caller token",
      help: "The credential accepted by the private agentgateway route for Atlassian MCP.",
    },
  ],
  tool_classes: {
    jira_get_issue: "read",
    jira_search: "read",
    jira_search_projects: "read",
    confluence_get_comments: "read",
    confluence_get_page: "read",
    confluence_get_page_children: "read",
    confluence_get_space_page_tree: "read",
    confluence_search: "read",
    confluence_create_page: "write",
  },
});
