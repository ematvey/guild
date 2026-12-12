# Prime v2 Harness (`guild-harness-prime`)

Prime v2 runs `prime-agent` v0.10.7 inside a Guild v0.9 Substrate Actor behind a
native Go gRPC shim (`server/cmd/guild-harness-prime`) implementing
`guild.harness.v1.HarnessService` with zero `kagent` dependencies and zero
in-harness lifecycle hooks.

## Runtime Contract

- **gRPC (h2c)**: `:80` (`GUILD_HARNESS_GRPC_ADDR`) serving `guild.harness.v1.HarnessService`.
- **Readiness probe**: `:8081` (`GUILD_HARNESS_HEALTH_ADDR`) serving `GET /readyz`.
- **State isolation**:
  - `RLM_GLOBAL_HARNESS_STATE_DIR=/dev/null` prevents cross-session state leakage.
  - `RLM_MAX_DEPTH=0` disables uncoordinated in-container recursion (Guild
    orchestrates subagents externally via dedicated Actors).
  - Persistent Prime state and per-turn frame journals are written under `/data/prime` and `/data/turns`.
- **Loopback proxies**:
  - Model proxy forwards OpenAI Chat/Responses and Anthropic Messages requests to
    `guild-gateway` with `Authorization: placeholder`, W3C `traceparent`/`tracestate`
    propagation, per-turn `{{GUILD_INSTRUCTIONS}}` substitution, and per-call
    `UsageReport` + `ContextOccupancy` telemetry.
  - MCP proxy forwards non-approval-gated HTTP MCP endpoints with configured headers
    and `Authorization: placeholder`. Approval-gated MCP servers are skipped cleanly.

## Build

Build from the repository root:

```sh
image=registry.example.com/platform/guild-harness-prime:0.10.7-v2
docker build -f harnesses/prime-v2/Dockerfile -t "$image" .
docker push "$image"
```
