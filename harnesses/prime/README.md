# Prime Agent harness

This optional kagent BYO Harness runs Prime Agent inside a Substrate Actor. A
small Go shim consumes the compiled kagent configuration, serves kagent's A2A
runtime contract, and forwards turns to Prime Agent's loopback JSON-RPC
endpoint. It uses the stock kagent task store and controller. Prime Agent
state is stored under `/data/prime`.

Build the image from the repository root and push it to a registry visible to
atelet. The image uses the official [Prime Agent v0.10.7 release][prime] and
verifies its Linux archive against the pinned SHA-256. The archive's license
and third-party notices remain in the image. The shim is built against the
kagent v1.0.1 source commit.

```sh
image=registry.example.com/platform/prime-harness:0.10.7-kagent1.0.1
docker build -f harnesses/prime/Dockerfile -t "$image" harnesses
docker push "$image"
docker inspect --format '{{index .RepoDigests 0}}' "$image"
```

Set the printed digest, worker pool, and snapshot location in
[example.yaml](example.yaml). Apply the Harness to the kagent namespace.
Select it explicitly when provisioning an Agent and supply an installation
ModelConfig that routes through the shared Gateway.

The shim maps the Agent instructions, model, directory skills, and compatible
MCP bindings. It skips remote MCP bindings that require approval, declare a
tool allowlist, or use legacy SSE transport. Prime supports ordinary streamed
turns. In `--mode a2a`, Prime keeps the A2A Task `WORKING` while spawned RLM
subagents are active and settles only after they finish; the shim forwards
`CancelTask` (including on early stream cancellation) so active subagents stop
when a Task is cancelled. Set `RLM_MAX_DEPTH=0` in `Harness.spec.env` to
disable in-container subagents instead.

Prime also implements the Guild A2A extensions
([wire contracts](../../docs/harnesses.md#guild-a2a-extension-wire-contracts)):

- **Dynamic per-Turn instructions** (`https://guild.dev/extensions/turn-instructions/v1`):
  substitutes `{{GUILD_INSTRUCTIONS}}` (or appends to the system prompt) in
  outbound OpenAI Chat Completions, OpenAI Responses, and Anthropic Messages
  requests for that Turn only, without altering user messages.
- **Manual compaction** (`https://guild.dev/extensions/manual-compaction/v1`):
  configure `GUILD_COMPACTION_COMMAND` (for example, `/compact`) and annotate
  the Harness with `guild.dev/compaction-command`. The shim forwards the exact
  command unchanged to `prime-agent` without prompt enrichment and emits
  structured confirmation metadata only when compaction is confirmed.
- **Context occupancy** (`https://guild.dev/extensions/context-occupancy/v1`):
  observes the last completed LLM request's input + output tokens across
  streaming and non-streaming provider responses and reports `session_id`,
  `occupied_tokens`, `context_limit` (from `GUILD_MODEL_CONTEXT_WINDOW` or
  explicit `PRIME_CONTEXT_WINDOW`), and `model`.
- **Runtime turn phases** (`guild.dev/phase`):
  emits `recalling_memory` before first-prompt memory recall and `working` once
  recall completes.
- **Thinking (`guild.dev/thinking: "false"`):**
  `prime-agent` v0.10.7 does not emit thinking parts over its A2A endpoint, so
  the Prime shim does not advertise `https://guild.dev/extensions/thinking/v1`
  and [example.yaml](example.yaml) labels the Harness `guild.dev/thinking: "false"`.

Set `KAGENT_LIFECYCLE_MCP` on the Harness using the [same event mapping as
ADK](../adk/README.md#optional-adk-harness-with-lifecycle-hooks). Attach the
corresponding egress policy to each Agent. It replaces the outbound
Authorization marker with an Actor JWT on each lifecycle endpoint. Set the
Harness annotations `lifecycle.agent.dev/hooks: v1` and
`lifecycle.agent.dev/egress-policy` to the stock `EgressPolicy` name so clients
that configure Agents can attach the grant when hooks are enabled.

Prime checks kagent's Session task history before recalling on the first
prompt. It adds the returned facts as quoted system context to the outbound
model requests for that turn. OpenAI Completions, OpenAI Responses, and
Anthropic Messages support this injection. Both A2A histories retain the
original user message. Prime invokes `successfulTurn` in `Cleanup` after the
kagent task store commits the completed task state and before task settlement
permits Actor suspension. Both hooks follow the active invocation trace and the
turn can continue if an MCP action fails.

[prime]: https://github.com/PrimeIntellect-ai/prime-agent/releases/tag/v0.10.7
