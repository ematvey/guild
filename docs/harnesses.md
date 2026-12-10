# Guild Harness authoring

A kagent **Harness** defines the runtime and workload image. An **AgentTemplate** defines the system prompt, model, tools, and Skills. A kagent **Agent** pairs the two. kagent compiles an immutable revision and pins a Session to it. Guild admits work, tracks Tasks, and projects the results into the Member's Thread. A new image or Harness setting applies to new Sessions after kagent compiles the revision.

## Choose and build an image

Use an installed stock Harness if it provides the required capabilities. For a custom image, start from one of these examples:

| Example | How to build | What it demonstrates |
| --- | --- | --- |
| [ADK overlay](../harnesses/adk/README.md) | `./harnesses/adk/build.sh /path/to/kagent-checkout "$image"` | Extending the stock Go ADK image at the pinned kagent revision with Guild A2A extensions (dynamic per-Turn system instructions, manual compaction, context occupancy, streaming thinking) plus lifecycle hooks and runtime turn phase updates. The script runs A2A, model, and lifecycle tests and builds the image. |
| [Prime BYO](../harnesses/prime/README.md) | `docker build -f harnesses/prime/Dockerfile -t "$image" harnesses` | Wrapping an existing Agent with a kagent-facing Go shim that implements Guild A2A extensions (dynamic instructions, manual compaction, context occupancy), model request/response proxying, runtime turn phase updates, and lifecycle hooks (`guild.dev/thinking: "false"` because `prime-agent` does not emit thinking over A2A). The image pins the kagent source and validates the Prime release archive. |

Set `image` to a name in a registry reachable by the Substrate Workers. Publish for the Worker architecture, record the registry digest, and pin the workload to it. For BYO, start with the [Prime Harness manifest](../harnesses/prime/example.yaml) and set the workload image, command, WorkerPool, and snapshot location for your installation. Create or update an Agent that references the Harness and an AgentTemplate with a valid ModelConfig. Verify that its compiled revision is ready and send a real Turn through Guild on a fresh Session. [kagent Harness reference](https://kagent.dev/docs/kagent/latest/agents/agent-harness/)

## Required runtime contract

- **Bootstrap.** Consume kagent's compiled configuration when the image is expected to honor the AgentTemplate. Use the stock bootstrap helper where possible. Resolve the model, system instructions, applicable Skills, and supported tool bindings from that configuration. Surface unsupported binding types during integration so an operator can tell which tools the image will expose.
- **Endpoints.** BYO images serve the A2A v1 gRPC workload service at the port supplied in the compiled configuration, normally `80`, and expose HTTP `GET /readyz` on `8081`. A framework with a JSON-RPC endpoint can sit behind a gRPC shim. [kagent BYO contract](https://kagent.dev/docs/kagent/latest/agents/bring-your-own-agent/)
- **Sessions and Tasks.** Route successive messages with the same A2A context ID to the same Session. Emit Task status updates and artifacts with stable IDs and explicit terminal status. Honor cancellation of active work. Verify reconnection and outcome reconciliation through the kagent Task store using the same Task ID. [Guild Task projection](adr/0004-thread-history-and-a2a-projection.md)
- **Subagents and background work.** Actor suspension snapshots `/data` and destroys the container once an A2A Task settles, so no in-container subagent or background process may outlive its Task. Every harness must either keep the A2A Task `WORKING` until all in-container subagents finish and stop them on `CancelTask`, or disable in-container subagents (for example `RLM_MAX_DEPTH=0` on Prime, or `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1` on stock Claude harnesses).
- **State.** Store Session state that must survive suspension under `/data`. Test a suspended Session resuming with its state. Keep Member authorization at the admission boundary. Use Actor identity and scoped egress for approved downstream access. [Execution and identity](domain/003-execution.md)
- **Capability reporting.** Advertise only the A2A extensions and Harness annotations that the image implements. Test each through kagent and Guild. A feature working in a standalone runtime CLI establishes support for that CLI path.

## Optional capabilities

| Capability | What the image or operator exposes | What Guild uses |
| --- | --- | --- |
| **Approval and interactive questions** | Support kagent's `https://kagent.dev/extensions/hitl/v1` with a structured pause and continuation of the same Task. Enforce approval-required tool bindings. | Guild renders supported pauses in a Thread and automatically denies actions that would require a Member decision during unattended Routines. [Approval contract](adr/0007-shared-tool-approvals.md) |
| **Hosted Thread files and media** | Support the configured Actor-authenticated file access path. Consume supported A2A raw media parts with their MIME types. Use scoped Thread file access for other binaries and publish output files via the upload path. | Guild delivers and displays Thread files. Verify media support in both runtime and model. [Thread file contract](adr/0009-actor-authenticated-thread-files.md) |
| **Project tools** | Consume the configured Guild Machine MCP bindings and honor exact-call approval for writes and command execution. | Guild routes calls to the paired Machine for the bound Project. |
| **Dynamic Guild instructions and history** | Support `https://guild.dev/extensions/turn-instructions/v1` and the `{{GUILD_INSTRUCTIONS}}` AgentTemplate placeholder for per-Turn system instructions, plus Guild history tool bindings where configured. | Guild supplies per-Turn automatic Skills and Project instructions through the system-instruction extension without mutating shared AgentTemplate state. [Wire contract](#dynamic-per-turn-system-instructions) · [Runtime decision](adr/0003-kagent-hosted-runtime.md#decision) |
| **Generated UI and Apps** | Preserve OpenUI fences in streamed text and final replies. Use the Agent instructions and the Guild App tool bindings when supplied. | Guild renders OpenUI and manages App publication and permissions. |
| **Lifecycle actions and memory** | An image that implements hooks advertises `lifecycle.agent.dev/hooks: v1` and identifies its EgressPolicy with `lifecycle.agent.dev/egress-policy`. Configure `KAGENT_LIFECYCLE_MCP` for first-prompt recall or successful-turn retention. | Guild attaches the configured egress grant to managed Agents. Uses Actor identity and persists the completed Task before successful-turn retention. [ADK mapping and contract](../harnesses/adk/README.md) · [Scoped memory](adr/0008-scoped-hindsight-memory.md) |
| **Tool activity and streaming thinking** | Emit structured tool activity; Harnesses that stream model thinking set `metadata.labels["guild.dev/thinking"]: "true"`, declare `https://guild.dev/extensions/thinking/v1`, and tag thinking parts with that URI (non-emitting Harnesses set `"false"`). | Guild projects tool activity and pre-tool commentary into collapsible work steps and streams thinking separately from visible answers when `guild.dev/thinking: "true"` is declared. [Wire contract](#streaming-thinking) · [Task projection](adr/0004-thread-history-and-a2a-projection.md) |
| **Runtime turn phases** | Emit `TaskStatusUpdateEvent` metadata `"guild.dev/phase": "recalling_memory"` while running first-prompt memory recall and `"working"` once model execution begins. | Guild pushes live phase updates to the Thread UI (`starting` is silent for 5 s then shows `"Waiting for the agent to start"`, `recalling_memory`, `working`). [Wire contract](#runtime-turn-phases) |
| **Task token usage** | Send kagent's `https://kagent.dev/extensions/usage/v1` metadata with Task-lifetime totals if supported. | Guild reads the reported totals for usage accounting. Use the separate context occupancy extension for the context meter. [kagent usage extension](https://kagent.dev/docs/kagent/latest/reference/a2a-metadata/) |
| **Correlated tracing** | Propagate the incoming trace context through model, tool, and lifecycle calls. Follow deployment settings for payload capture. | Guild connects the Member Run to runtime spans. [Telemetry contract](adr/0010-distributed-execution-telemetry.md) |
| **Automatic compaction** | For the ADK-based `kagent` harness, configure `spec.kagent.compaction` to compact by invocation count or token threshold. Other runtime types own their own automatic compaction. | The harness manages the Session's model context. Guild retains the Thread transcript. [kagent context management](https://kagent.dev/docs/kagent/latest/agents/context-management/) |
| **Manual compaction** | Advertise the verified headless command through `metadata.annotations["guild.dev/compaction-command"]` (for example, `"/compact"`), configure `GUILD_COMPACTION_COMMAND`, and implement `https://guild.dev/extensions/manual-compaction/v1`. | Guild enables manual compaction only when the active Session's Harness carries a recognized annotation. Guild sends the configured command unchanged with extension metadata and records a durable Thread compaction event only when `compacted: true` is confirmed. [Wire contract](#manual-compaction) · [Manual compaction contract](adr/0004-thread-history-and-a2a-projection.md#manual-compaction) |
| **Context occupancy** | Advertise `https://guild.dev/extensions/context-occupancy/v1`, configure `GUILD_MODEL_CONTEXT_WINDOW`, and emit the active Session ID, last-request occupied tokens, context-window limit, and model name. | Guild displays the context meter only when `occupied_tokens >= 0` and `context_limit > 0` for the active Session. The harness updates or resets occupancy after compaction. [Wire contract](#context-occupancy) · [Context occupancy contract](adr/0004-thread-history-and-a2a-projection.md#context-occupancy) |

## Guild A2A extension wire contracts

Guild-compatible Harnesses declare these optional A2A extensions on their AgentCard (`required: false`) and activate them when requested via `A2A-Extensions`. Emission does not require explicit client activation.

> **TODO:** `guild.dev` is a placeholder identifier namespace and not an owned domain. Migrate the `https://guild.dev/extensions/...` URIs, `guild.dev/*` Kubernetes annotations, and Go module paths to an owned namespace before public release.

### Dynamic per-Turn system instructions

- **Extension URI & `Message.Metadata` key:** `https://guild.dev/extensions/turn-instructions/v1`
- **AgentTemplate placeholder:** `{{GUILD_INSTRUCTIONS}}`
- **Inbound metadata value:** either a plain string or an object carrying `"instructions"`:

```json
"https://guild.dev/extensions/turn-instructions/v1": {
  "instructions": "Project instructions and active Skill guidance for this Turn."
}
```

A raw string value under the same key is also accepted:

```json
"https://guild.dev/extensions/turn-instructions/v1": "Project instructions for this Turn."
```

- **Runtime rules:**
  - Scope instructions strictly to the current Turn's invocation context. Never mutate shared AgentTemplate, agent, or process configuration across concurrent Sessions or Threads.
  - When the system prompt contains `{{GUILD_INSTRUCTIONS}}`, replace every occurrence with the Turn's instructions. When no Turn instructions are provided, replace the placeholder with an empty string and collapse redundant blank lines so the literal token never reaches the model.
  - When the system prompt does not contain `{{GUILD_INSTRUCTIONS}}` and Turn instructions are supplied, append them to the system instruction for that Turn only. Never inject dynamic instructions as a user message.

### Manual compaction

- **Harness Kubernetes annotation:** `metadata.annotations["guild.dev/compaction-command"]` (for example, `"/compact"`).
- **Runtime environment variable:** `GUILD_COMPACTION_COMMAND` (must match the advertised annotation value).
- **Extension URI & metadata key:** `https://guild.dev/extensions/manual-compaction/v1`
- **Inbound Turn:** Guild sends the exact configured command string unchanged as the user message text on the active Session (without normal prompt enrichment) along with `Message.Metadata`:

```json
{
  "https://guild.dev/extensions/manual-compaction/v1": {
    "command": "/compact"
  }
}
```

- **Outbound confirmation metadata:** Emitted on both the final Artifact metadata and the terminal `TaskStatusUpdateEvent` metadata (merged into `Task.Metadata` by the A2A task store):

Confirmed compaction:

```json
{
  "https://guild.dev/extensions/manual-compaction/v1": {
    "compacted": true,
    "before_tokens": 18420,
    "after_tokens": 1640,
    "summary": "Optional summary text"
  }
}
```

Not compacted or failed:

```json
{
  "https://guild.dev/extensions/manual-compaction/v1": {
    "compacted": false,
    "reason": "no conversation history to compact"
  }
}
```

- **Runtime rules:**
  - Execute real Session context compaction (the ADK overlay summarizes active events and appends a native ADK `EventCompaction` record honored by subsequent model calls; the Prime shim forwards the command unchanged to `prime-agent` and verifies explicit compaction confirmation).
  - Emit `compacted: true` only after compaction has actually succeeded and been persisted. Guild persists a durable Thread compaction event only when `compacted == true` is confirmed.
  - When `compacted == true`, emit an updated/reset `https://guild.dev/extensions/context-occupancy/v1` payload on the same Artifact and terminal status update.

### Context occupancy

- **Extension URI & metadata key:** `https://guild.dev/extensions/context-occupancy/v1`
- **Runtime environment variable:** `GUILD_MODEL_CONTEXT_WINDOW` (positive integer token count; the Prime shim also falls back to an explicitly configured `PRIME_CONTEXT_WINDOW`).
- **Outbound metadata payload:** Emitted on Artifact metadata after each completed model call and on the terminal `TaskStatusUpdateEvent` metadata (merged into `Task.Metadata`), and updated/reset after compaction:

```json
{
  "https://guild.dev/extensions/context-occupancy/v1": {
    "session_id": "public-session-id",
    "occupied_tokens": 4820,
    "context_limit": 200000,
    "model": "gpt-5"
  }
}
```

- **Runtime rules:**
  - `session_id` is always the public A2A `ContextID` / Session ID (never a private local storage key).
  - `occupied_tokens` is the **last completed LLM request's** input + output tokens (including reasoning output tokens when reported separately). It represents current prompt occupancy, not cumulative Task-lifetime totals (which remain under `https://kagent.dev/extensions/usage/v1`).
  - `context_limit` is omitted (or `0`) when the model context window is not configured. Guild renders the context meter only when `occupied_tokens >= 0` and `context_limit > 0`.

### Streaming thinking

- **Harness Kubernetes label:** `metadata.labels["guild.dev/thinking"]` (`"true"` when the Harness emits thinking parts; `"false"` for non-emitting Harnesses).
- **Extension URI & Part metadata key:** `https://guild.dev/extensions/thinking/v1`
- **Outbound Part metadata:** Emitted on each streaming and finalized thinking `Part` in an A2A `Artifact`:

```json
{
  "text": "Inspecting configuration before editing.",
  "metadata": {
    "https://guild.dev/extensions/thinking/v1": {
      "kind": "thinking"
    }
  }
}
```

- **Runtime rules:**
  - Emit incremental thinking chunks as streaming `TaskArtifactUpdateEvent` updates so Guild can forward `thinking_delta` live frames immediately.
  - Exclude thinking parts from outbound follow-up prompt history when providers reject assistant reasoning content on replay.
  - Guild activates the extension via `A2A-Extensions` and projects thinking parts only when the Harness declares `guild.dev/thinking: "true"` (and suppresses thinking parts from answers on non-emitting Harnesses).

### Runtime turn phases

- **`TaskStatusUpdateEvent.Metadata` key:** `guild.dev/phase`
- **Values:** `"recalling_memory"` (while a first-prompt lifecycle recall hook runs) and `"working"` (when model execution starts). Any `TaskStateWorking` update without an explicit phase key also advances the phase to `"working"`.

## Reference implementations and verification status

- **ADK overlay (`harnesses/adk/`):** Implements all four Guild extensions (`turn-instructions/v1`, `manual-compaction/v1`, `context-occupancy/v1`, `thinking/v1`) and runtime phase reporting (`guild.dev/phase`) in `kagent-v1-adk.patch` (`go/adk/pkg/a2a/guild_extensions.go`, `go/adk/pkg/a2a/metadata.go`, `go/adk/pkg/a2a/executor.go`, `go/adk/pkg/a2a/lifecycle_hooks.go`, `go/adk/pkg/models/openai_adk.go`, `go/adk/pkg/models/openai_responses.go`, `go/adk/pkg/models/anthropic_adk.go`, `go/adk/pkg/agent/agent.go`, `go/adk/cmd/main.go`) alongside the standalone stdlib contract package in `harnesses/adk/guildext/`. Unit and end-to-end ADK runner tests verify placeholder substitution and stripping, concurrent Session isolation, real ADK `EventCompaction` persistence and subsequent-turn prompt reduction, negative compaction outcomes, last-request-only occupancy tracking, and streaming thinking deltas across OpenAI Chat Completions, OpenAI Responses, and Anthropic Messages.
- **Prime BYO shim (`harnesses/prime/shim/`):** Implements `turn-instructions/v1`, `manual-compaction/v1`, `context-occupancy/v1`, and runtime phase reporting (`guild.dev/phase`) in `guild_extensions.go`, `model_context.go`, `model_trace.go`, `translate.go`, `lifecycle.go`, and `main.go` across OpenAI Chat Completions, OpenAI Responses, and Anthropic Messages. Prime is explicitly marked non-emitting for thinking (`guild.dev/thinking: "false"` in `harnesses/prime/example.yaml`) because `prime-agent` v0.10.7 does not expose thinking over its A2A endpoint. Unit and mock-backend A2A tests verify per-Turn system prompt rewriting without mutating user messages, `/compact` forwarding and strict outcome verification, and last-request occupancy extraction for streaming and non-streaming responses.

## Verify through Guild

1. Start a new Thread on the test Agent. Confirm streaming, terminal output, and continuation in the same Session after reconnect and Actor suspension.
2. Stop an active Task and verify its final status. Confirm that any in-container subagents keep the Task running until they finish and stop immediately on cancellation, and check that completed tool actions are accurately reflected in the transcript.
3. Exercise the enabled optional capabilities through their normal Guild entry points. For approval bindings, check both allow and deny outcomes. For files, check current and earlier attachments and an output from a turn with no input files.
4. For dynamic instructions, bind a Project with an `AGENTS.md` or activate a Skill and confirm the model observes per-Turn instructions without leaking them to another concurrent Thread or leaving raw `{{GUILD_INSTRUCTIONS}}` tokens in the prompt.
5. For compaction, confirm the harness actually compacts a multi-turn Session, emits `compacted: true`, and that the next model call uses the reduced context. For the meter, verify a valid reading, reset/update after compaction, and a hidden meter when `GUILD_MODEL_CONTEXT_WINDOW` is unset.
6. Compare the configured image digest with the compiled revision and verify capability changes on a fresh Session. Keep the previous image available when existing Sessions still reference it.
