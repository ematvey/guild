Grafana uses the official [Grafana MCP server](https://grafana.com/docs/grafana/latest/developer-resources/mcp/) with Streamable HTTP. Run it on a private endpoint with caller authentication and a fixed Grafana base URL. Configure the integration endpoint in agentgateway and in Guild. Use a Grafana Viewer service account and disable write operations and the generic API tool on the MCP server.

Grant only the intended read tools. List data sources before issuing Prometheus or Loki queries, which take a datasource UID. Search dashboards by title and retrieve them by UID. To find firing alerts, run `alerting_rules_read` with operation `list` and states `["firing"]`.

The MCP server authenticates Guild with its caller token. The Grafana service account token travels separately with each RPC. The deployment sets the default Grafana organization or configures the `X-Grafana-Org-Id` integration header.
