Guild can read observations and prompts through a project-scoped Langfuse MCP route in Agent Gateway.

## Setup

Configure a private Agent Gateway route to the project's native Langfuse MCP service. Configure the upstream Langfuse project credential on the gateway. Require a separate caller credential for Guild and allow only `listObservations`, `getObservation`, `listPrompts` and `getPrompt` on the route.

Install Langfuse in Guild, supply the route's MCP URL and caller token, and verify discovery before granting access to Members or Agents. The upstream project can contain prompts and model outputs. Grant access to callers authorized to read that project.

Guild exports Run telemetry through its configured OTLP collector. The MCP integration is only for project reads.
