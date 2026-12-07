# Optional Guild ADK harness

Build the image with `./harnesses/adk/build.sh <kagent-checkout> <image>`.
The build pins the kagent 1.0.1 source revision and replaces the ADK binary in
the upstream Go harness image. This overlay carries provider reasoning and
public reasoning summary tracing for the OpenAI-compatible model clients,
plus optional lifecycle calls. The stock kagent controller compiles and starts
the Harness.

Set the Harness workload image to the built image. To enable lifecycle calls,
configure `GUILD_HINDSIGHT_MCP_URL` with the installation's streamable HTTP
MCP endpoint on agentgateway, and attach the corresponding stock
`EgressPolicy` to the opted-in kagent Agent. The policy grants the endpoint
origin and replaces the request's Authorization marker with its Actor JWT.
The endpoint uses a separate origin from gateway routes that use delegated
Member credentials, because egress credentials apply to an origin.

The lifecycle client calls `recall` with the first prompt's query and
`retain` with the task ID and text of a completed turn. It leaves the tools
out of the model's catalog. The endpoint resolves the Actor's Agent and
Session, checks the Agent's `guild.dev/hooks` annotation, and enforces the
Session owner's bank scope. The client supplies no owner, Session, or bank
selector.

Recall is inserted into the first turn as quoted context. Normal A2A turns
continue if MCP is unavailable. Lifecycle MCP requests carry the active
invocation trace context and do not put recalled facts or retention payloads
in the lifecycle spans.
