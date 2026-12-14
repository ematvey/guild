# Legacy ADK kagent overlay

`harnesses/adk` is a legacy image for the old kagent A2A contract. It is not compatible with the current `guild.harness.v1.HarnessService` gRPC contract. The server does not seed this image as a Harness, and the Helm chart does not reference it. See [docs/harnesses.md](../../docs/harnesses.md) for the current authoring contract.

Build the image with `./harnesses/adk/build.sh <kagent-checkout> <image>`. The build pins kagent 1.0.1 source revision `558e3d761d8ed2b0d23bfef1867a9d1915210121` and replaces the ADK binary in the upstream Go harness image. The patch adds Guild A2A extensions (dynamic per-turn system instructions, manual compaction, session context occupancy, and streaming thinking) and old lifecycle hooks.

## Old A2A extensions

The overlay implements these legacy A2A extensions and emits `guild.dev/phase` metadata (`recalling_memory` and `working`):

- **Dynamic per-turn instructions** (`https://guild.dev/extensions/turn-instructions/v1`): replaces `{{GUILD_INSTRUCTIONS}}` in the AgentTemplate instruction per Turn or appends turn instructions to `SystemInstruction` without mutating shared agent state.
- **Manual compaction** (`https://guild.dev/extensions/manual-compaction/v1`): uses `GUILD_COMPACTION_COMMAND` (for example, `/compact`) and `metadata.annotations["guild.dev/compaction-command"]`. Compacts active Session events into an ADK `EventCompaction` record and emits confirmation metadata.
- **Context occupancy** (`https://guild.dev/extensions/context-occupancy/v1`): uses `GUILD_MODEL_CONTEXT_WINDOW` to publish the context limit, last completed LLM request tokens, and public `session_id` on Artifact and terminal Task metadata.
- **Streaming thinking** (`https://guild.dev/extensions/thinking/v1`): uses `metadata.labels["guild.dev/thinking"]: "true"` to stream thinking parts across OpenAI Chat Completions, OpenAI Responses, Anthropic Messages, and Gemini.

The standalone contract package in `harnesses/adk/guildext/` can be tested with `cd harnesses/adk/guildext && go test -v ./...`.

## Old lifecycle hooks

This image maps `KAGENT_LIFECYCLE_MCP` JSON to `firstPrompt` and `successfulTurn` Streamable HTTP MCP calls. The old kagent controller compiles and starts this Harness. The current Guild runtime runs lifecycle hooks itself and does not use this in-harness mechanism.
