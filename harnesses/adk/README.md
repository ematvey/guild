# Optional Guild ADK harness

Build the image with `./harnesses/adk/build.sh <kagent-checkout> <image>`.
The build pins the kagent 1.0.1 source revision and replaces the ADK binary in
the upstream Go harness image. The overlay supports provider reasoning and
public reasoning summary tracing for the OpenAI-compatible model clients,
plus optional lifecycle actions. The stock kagent controller compiles and
starts the Harness.

Set the Harness workload image to the built image. The Harness can map each
lifecycle event to a Streamable HTTP MCP endpoint and a tool using one
environment variable in `Harness.spec.env`.

```yaml
env:
  - name: GUILD_LIFECYCLE_MCP
    value: >-
      {"firstPrompt":{"endpoint":"https://search.example.com/mcp","tool":"history.search"},
       "successfulTurn":{"endpoint":"https://store.example.com/mcp","tool":"save_turn"}}
```

Either event can be omitted. To disable all lifecycle actions, omit the
environment variable. Endpoints must be HTTPS or in-cluster Service URLs,
without embedded credentials, query strings, or fragments. Tool names can use
letters, digits, underscores, hyphens, and periods. Invalid mappings disable
all lifecycle actions and log a startup error. The Harness still serves A2A
turns.

Attach a stock kagent `EgressPolicy` to the Agent to grant each configured
origin and replace the outbound Authorization marker with an Actor JWT.
Use a separate origin for routes with other credentials because egress
credentials apply to an origin. Set the Harness annotation
`guild.dev/hook-egress-policy` to the policy name so Guild attaches the
grant when an administrator enables hooks. Lifecycle actions stay outside
the model's tool catalog.

| Event | MCP arguments | Result |
| --- | --- | --- |
| `firstPrompt` | `query`, the first prompt's text | A `structuredContent` object with an `items` array of text snippets, inserted as quoted context |
| `successfulTurn` | `turn_id`, `member_text`, and `agent_text` | Any successful MCP tool result |

The endpoint resolves the Actor's Agent and Session, checks the Agent's
`guild.dev/hooks` annotation, and enforces Session-owner scope. The client
supplies no owner, Session, or bank selector. Lifecycle MCP calls carry the
active invocation trace and keep request and response text out of lifecycle
spans. Normal turns continue when the endpoint is unavailable.
