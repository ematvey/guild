PostHog query, insight, dashboard, feature flag, and person reads use a project-scoped agentgateway OpenAPI MCP route. Configure the route's PostHog origin and project path in the installation. Set its MCP URL, caller token, and PostHog personal API key in Guild.

The PostHog key needs read scopes for the enabled operations. Guild applies the Integration's Member and Agent access rules. The MCP catalog exposes upstream response formats, including pagination fields.
