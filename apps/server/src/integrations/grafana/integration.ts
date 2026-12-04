import { mcpIntegration } from "@guild/integration-sdk";

export default mcpIntegration({
  name: "grafana",
  title: "Grafana",
  version: "2.0.0",
  publisher: "Grafana Labs",
  summary: "Read Prometheus metrics, Loki logs, Grafana dashboards, and alert rules through Grafana MCP",
  description: "Find a datasource UID before querying Prometheus or Loki. Search dashboards by name and read them by UID. Filter alert rules by state to find firing alerts.",
  docs_url: "https://grafana.com/docs/grafana/latest/developer-resources/mcp/",
  categories: ["observability"],
  mcp: {
    url: "http://grafana-mcp.example.com:8000/mcp",
    headers: {
      Authorization: "Bearer {caller_token}",
      "X-Grafana-Service-Account-Token": "{token}",
    },
    envelope: false,
  },
  fields: [
    {
      name: "token",
      kind: "secret",
      label: "Grafana service account token",
      placeholder: "glsa_…",
      required: true,
      default: null,
      help: "A service account token with read access to the configured Grafana instance.",
    },
    {
      name: "caller_token",
      kind: "secret",
      label: "Grafana MCP caller token",
      placeholder: "Caller token",
      required: true,
      default: null,
      help: "The token configured as MCP_GRAFANA_SERVER_TOKEN on the private MCP server.",
    },
  ],
  tool_classes: {
    alerting_rules_read: "read",
    get_dashboard_by_uid: "read",
    list_datasources: "read",
    query_loki_logs: "read",
    query_prometheus: "read",
    search_dashboards: "read",
  },
});
