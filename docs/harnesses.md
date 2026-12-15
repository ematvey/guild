# Guild Harness authoring

A Guild **Harness** is a container image that implements the `guild.harness.v1.HarnessService` gRPC service. Guild Runtime creates one Substrate Actor per Thread or subagent, runs the Harness image in that Actor, and drives it over `atenet-router`. A **Profile** binds a Harness to a model route, system prompt, tool policy, egress profile, lifecycle hooks, and subagent limits. See [docs/v0.9/02-harness-grpc-protocol.md](v0.9/02-harness-grpc-protocol.md) for the full protocol and [docs/v0.9/03-subagents-profiles-hooks.md](v0.9/03-subagents-profiles-hooks.md) for the database schema and APIs.

The protocol definition is [`proto/guild/harness/v1/harness.proto`](../proto/guild/harness/v1/harness.proto). Generated Go stubs live in `server/pkg/harnesspb`.

## Current reference images

These images are in the repository and match the current gRPC contract:

| Directory | Build | Runtime | Capabilities reported by code |
| --- | --- | --- | --- |
| [`harnesses/general`](../harnesses/general/Dockerfile) | `docker build -f harnesses/general/Dockerfile -t "$image" .` from the repository root | Builds `server/cmd/guild-harness-general`. Debian bookworm image with bash, git, Python, and common CLI tools for the sandbox. | Thinking yes; compaction yes (`/compact`); steering yes; approvals yes; `ask_user` yes; subagents yes; protocol `openai_chat`. |
| [`harnesses/prime-v2`](../harnesses/prime-v2/Dockerfile) | `docker build -f harnesses/prime-v2/Dockerfile -t "$image" .` from the repository root | Builds `server/cmd/guild-harness-prime` and bundles `prime-agent` v0.10.7. The shim starts `prime-agent` on loopback A2A and routes model/MCP traffic through loopback proxies. | Thinking no; compaction yes (`/compact`); steering no; approvals no; `ask_user` no; subagents no; protocols `openai_chat`, `openai_responses`, `anthropic_messages`. |

The server seeds built-in Harness rows at startup. `GUILD_HARNESS_GENERAL_IMAGE` creates the `general` Harness. `GUILD_HARNESS_PRIME_IMAGE` creates the `prime-v2` Harness. Both values must be digest-pinned images (`@sha256:...`).

### Legacy kagent/A2A images

`harnesses/adk` and `harnesses/prime` implement the old kagent A2A contract. They pin kagent 1.0.1 sources and old `A2A-Extensions` metadata. The server does not seed them, and the Helm chart does not reference them. They are not compatible with `guild.harness.v1.HarnessService`. Use them only as historical references.

## Register a Harness

Control Center manages Harnesses through the admin routes in `server/pkg/runtime/http.go`:

- `GET /api/v1/org/harnesses`
- `POST /api/v1/org/harnesses`
- `GET /api/v1/org/harnesses/{id}`
- `PUT /api/v1/org/harnesses/{id}`
- `DELETE /api/v1/org/harnesses/{id}`

A Harness row stores `slug`, `label`, `description`, `image_ref`, `capabilities`, `default_cpu_millicores`, `default_memory_bytes`, `snapshot_fidelity`, `wakeup_probe_port`, `wakeup_probe_path`, `worker_pool`, `idle_timeout_seconds`, `default_env`, `builtin`, and `enabled`.

`image_ref` must include a digest (`@sha256:...`). Mutable tags fail validation. `snapshot_fidelity` accepts `none`, `volumes` (default), `disk`, or `memory`. The wakeup probe defaults to port `8081` and path `/readyz`.

## Required runtime contract

- **Listeners.** Serve `guild.harness.v1.HarnessService` over HTTP/2 cleartext (h2c) on port `80`. Serve HTTP `GET /readyz` on port `8081`. The `/readyz` handler must return `200 OK` as soon as the gRPC listener accepts connections, before `ConfigureSession` is called. The `general` image reads `GUILD_HARNESS_GRPC_ADDR`, `GUILD_HARNESS_HEALTH_ADDR`, `GUILD_HARNESS_DATA_DIR`, and `GUILD_HARNESS_WORKSPACE_DIR`.
- **RPCs.** Implement `GetCapabilities`, `ConfigureSession`, `RunTurn`, and `ResumeStream`. `ConfigureSession` must be idempotent and must preserve persisted `/data` state across restarts, snapshot restores, and Profile edits.
- **Capabilities.** Advertise only what the image actually implements: `supports_thinking`, `supports_compaction` with `compaction_command`, `supports_steering`, `supports_approvals`, `supports_ask_user`, `supports_subagents`, `context_window_tokens`, and `supported_protocols`. Guild Runtime hides or disables features that the image does not advertise.
- **Stream sequencing and replay.** Emit `ServerFrame.seq` as a strictly monotonic per-turn sequence starting at `1`. Journal frames and checkpoints under `/data` so `StartTurn.resume_after_seq` and `ResumeStream` replay exactly-once without repeating tool calls. Write an in-progress turn checkpoint before invoking models or tools so a crash fails closed instead of replaying side effects.
- **Dynamic per-turn instructions.** `StartTurn.turn_instructions` applies only to that Turn. Replace every `{{GUILD_INSTRUCTIONS}}` token in the base system prompt with the turn instructions. If the token is absent, append the instructions to the system prompt for that Turn only. Never mutate shared configuration or inject instructions as a user message. When turn instructions are empty, remove the token and collapse blank lines.
- **Steps, thinking, and tools.** Emit `StepCommit` before a tool round so pre-tool commentary and thinking become a collapsible work step. Emit `ThinkingDelta` only when `supports_thinking` is true. Emit `ToolCallStarted` and `ToolCallCompleted` with stable `call_id` values.
- **Approvals and questions.** When `supports_approvals` is true, emit `ApprovalRequest` and pause until `ApprovalDecision`. Honor `modified_args_json` when provided. When `supports_ask_user` is true, emit `AskUserRequest` and wait for `AskUserResponse`. When `supports_steering` is true, apply `SteerTurn` at the next safe step boundary. On `CancelTurn`, stop active work and emit `TurnCompleted{status: CANCELLED}` within `grace_period_ms`.
- **Subagents.** In-container subagents and background processes are prohibited. Disable them (for example, `RLM_MAX_DEPTH=0` in Prime v2) and use `SpawnSubagentRequest`, `SteerSubagentRequest`, and `CancelSubagentRequest` when `supports_subagents` is true.
- **Compaction.** `CompactSession` must perform real compaction persisted under `/data`. Emit `CompactionCompleted{compacted: true}` only after compaction succeeds and persists. Emit an updated `ContextOccupancy` after compaction.
- **Context occupancy and usage.** Emit `ContextOccupancy` with the last completed LLM request's input plus output tokens, the context limit, and the model name. Emit `UsageReport` for usage accounting. Do not report cumulative turn totals as context occupancy.
- **State under `/data`.** Store session state, compaction state, workspace files, and turn journals under `/data`. The `general` image writes `session.json` and `turns/` under `/data`. Prime v2 writes Prime state under `/data/prime` and turn logs under `/data/turns`.
- **Egress identity.** Send `Authorization: placeholder` on outbound requests to `guild-gateway` (`/v1/*`, `/mcp`) and Guild internal callbacks. Substrate `atenet-egress` replaces the placeholder with a short-lived ES256 `ActorJWT`. The `general` image uses `GUILD_HARNESS_AUTH_HEADER` (default `placeholder`). Do not put real credentials in the image or in environment variables.
- **Tracing.** Propagate incoming W3C `traceparent` and `tracestate` from gRPC metadata to outbound model, MCP, and hosted-file requests.

## Verification

1. Build the image and record its digest. Push it to a registry reachable by the Substrate WorkerPool.
2. Create or update the Harness row in Control Center with the digest-pinned `image_ref`. Check that `GetCapabilities` fills `capabilities`.
3. Create a Profile that uses the Harness, then start a new Thread and send a Turn.
4. Verify streaming text, terminal output, and continuation in the same Session after reconnect and Actor suspension.
5. Exercise only the capabilities that the Harness advertises. Test dynamic instructions with a Project `AGENTS.md` or a Skill, and confirm that instructions do not leak to another Thread and that no raw `{{GUILD_INSTRUCTIONS}}` token reaches the model.
6. For compaction, verify that `compacted: true` appears only after a real persisted compaction and that the next model request uses the reduced context.
7. For approvals and questions, test both allow and deny outcomes and confirm that unattended Runs deny calls that require a human decision.
