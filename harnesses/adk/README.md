# Optional ADK harness with lifecycle hooks

Build the image with `./harnesses/adk/build.sh <kagent-checkout> <image>`.
The build pins the kagent 1.0.1 source revision and replaces the ADK binary in
the upstream Go harness image. The overlay supports provider reasoning and
public reasoning summary tracing for the OpenAI-compatible model clients,
plus optional lifecycle actions. The stock kagent controller compiles and
starts the Harness.

Select this Harness explicitly on Agents that opt into lifecycle hooks; keep the
platform default Harness on the stock kagent ADK image. The Harness maps each
lifecycle event to a Streamable HTTP MCP endpoint and a tool using one
environment variable in `Harness.spec.env`.

```yaml
env:
  - name: KAGENT_LIFECYCLE_MCP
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
credentials apply to an origin. Set the Harness annotations
`lifecycle.agent.dev/hooks: v1` and `lifecycle.agent.dev/egress-policy` to the
stock `EgressPolicy` name so clients that configure Agents can attach the grant
when hooks are enabled. Lifecycle actions stay outside the model's tool catalog.

| Event | MCP arguments | Result |
| --- | --- | --- |
| `firstPrompt` | `query`, the first prompt's text | A `structuredContent` object with an `items` array of text snippets, inserted as quoted context |
| `successfulTurn` | `turn_id`, `input_text`, and `output_text` | Any successful MCP tool result |

`successfulTurn` runs in `Cleanup` after the kagent task store commits the
completed task state and before task settlement permits Actor suspension. ADK
executes bound subagents synchronously inside the parent A2A Task, cancels them
with the Task, and runs upstream subagent cleanup in `Cleanup` before
settlement. The endpoint relies on the shared Actor-to-principal resolver to
establish the Session owner, check the Agent's `lifecycle.agent.dev/events`
annotation, and verify that `turn_id` completed in the Session. The client
supplies no owner, Session, or bank selector. Lifecycle MCP calls carry the
active invocation trace and keep request and response text out of lifecycle
spans. Normal turns continue when the endpoint is unavailable.
