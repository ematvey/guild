# Prime v2 Harness (`guild-harness-prime`)

Prime v2 runs `prime-agent` v0.10.7 inside a Guild v0.9 Substrate Actor behind a native Go gRPC shim (`server/cmd/guild-harness-prime`) that implements `guild.harness.v1.HarnessService`. The image has no kagent dependencies and no in-harness lifecycle hooks.

## Runtime contract

- **gRPC (h2c)**: `:80` (`GUILD_HARNESS_GRPC_ADDR`) serves `guild.harness.v1.HarnessService`.
- **Readiness probe**: `:8081` (`GUILD_HARNESS_HEALTH_ADDR`) serves `GET /readyz`.
- **State isolation**:
  - `RLM_GLOBAL_HARNESS_STATE_DIR=/dev/null` prevents cross-session state leakage.
  - `RLM_MAX_DEPTH=0` disables uncoordinated in-container recursion. Guild orchestrates subagents externally through dedicated Actors.
  - Persistent Prime state and per-turn frame journals live under `/data/prime` and `/data/turns`.
- **Loopback A2A backend**: the shim starts `prime-agent --mode a2a` on localhost and talks to it over a loopback A2A client. This is an internal process boundary, not the Guild runtime contract.
- **Loopback proxies**:
  - The model proxy forwards OpenAI Chat Completions, OpenAI Responses, and Anthropic Messages requests to `guild-gateway` with `Authorization: placeholder`, W3C `traceparent`/`tracestate` propagation, per-turn `{{GUILD_INSTRUCTIONS}}` substitution, and per-call `UsageReport` plus `ContextOccupancy` telemetry.
  - The MCP proxy forwards non-approval-gated HTTP MCP endpoints with configured headers and `Authorization: placeholder`. It skips approval-gated MCP servers.
- **Capabilities**: the shim reports `supports_thinking: false`, `supports_compaction: true` with command `/compact`, `supports_steering: false`, `supports_approvals: false`, `supports_ask_user: false`, and `supports_subagents: false`. It advertises `openai_chat`, `openai_responses`, and `anthropic_messages`.

## Build

Build from the repository root:

```sh
image=registry.example.com/platform/guild-harness-prime:0.10.7-v2
docker build -f harnesses/prime-v2/Dockerfile -t "$image" .
docker push "$image"
```
