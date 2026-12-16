# 003 Execution

Guild admits Member requests, headless API runs, and Routine occurrences, manages durable queues and schedules in PostgreSQL, provisions and reconciles isolated **Substrate Actor** sandboxes directly through `pkg/substrate`, and streams hosted Turns over the `HarnessService` gRPC contract (`RunTurn`, `ConfigureSession`, `CompactSession`, `GetCapabilities`, `ResumeStream`). Execution outcomes project into Threads (`chats`), Runs (`agent_runs` keyed by `org_id`, `chat_id`, `profile_id`, and `actor_uid`), Activity, subagent trees, and Routine history.

## Harnesses and Execution Profiles

Control Center manages two decoupled runtime registries stored in PostgreSQL and pushed live over the Control Center WebSocket:

- **Harnesses (`harnesses`):** Immutable runtime container definitions (built-in `general` and `prime-v2`, plus org-scoped custom harnesses) specifying the container image, default CPU/memory sizing, idle-suspension timeout, enabled flag, and discovered `HarnessService` capabilities (`supports_thinking`, `supports_compaction`, `supports_steering`, `supports_approvals`, `supports_ask_user`, `supports_subagents`, `context_window_tokens`). Org-scoped updates cannot mutate global built-in or other organizations' Harnesses.
- **Profiles (`profiles`):** Org-scoped agent configurations binding a Harness, model route (or blank to inherit the org's default Guild Gateway model route), base system prompt, MCP tool policy (`mode`, `integrations`, `tool_allowlist`, `tool_denylist`, `approval_required_tools`, `include_guild_history_tools`, `include_app_tools`), egress profile, lifecycle hooks (inheriting org defaults when `hooks_config` is `null`), subagent policy (`max_depth`, `max_concurrent`, `max_total_per_turn`, approval routing), `allowed_roles`, and `available_in_work`.
- **Organization defaults:** Control Center designates separate default Thread (`is_default_thread`) and default Routine (`is_default_routine`) Profiles. Guild enforces the resolved Profile's `allowed_roles` on thread creation, interactive Turn submission, headless run submission, and unattended Routine execution against the caller's or owner's current live roles.

## Admitting a Turn, Queue Control, Steering, and Headless Runs

A Member submits a message to a Thread via `POST /api/v1/threads/:id/turns`. Guild validates ownership and Profile authorization and persists a durable `TurnCommand` in PostgreSQL (`turn_commands`) under an idempotent message ID. Submitting the same ID and request material returns the existing admission; reusing the ID with different material fails. Only one hosted Turn runs at a time per Thread.

When a Thread is busy:

- **Queue (`send_mode: "queue"`):** Accepted messages stay visible in FIFO arrival order in `thread_state.queue`. As each active Turn settles, Guild admits the next queued command automatically. Server startup restores pending queues from PostgreSQL.
- **Remove (`DELETE /api/v1/threads/:id/pending/:messageId`):** Withdraws a waiting queued input before placement.
- **Stop and send (`send_mode: "stop_and_send"` or `POST /api/v1/threads/:id/pending/:messageId/stop-and-send`):** Marks the running command for cancellation, cancels only that targeted active Turn and its active subagents, awaits terminal settlement, and dispatches the replacement input once. Deduplicated retries never cancel the replacement Turn.
- **Mid-turn steering (`POST /api/v1/threads/:id/steer`, `POST /api/v1/runs/:id/steer`, `POST /api/v1/subagents/:id/steer`):** Sends a `SteerTurn` frame on the active `RunTurn` stream, journals the steering guidance as a durable `user_message` event in `thread_events`, and broadcasts `guild_thread_committed` to all connected clients.
- **Headless Runs (`POST /api/v1/runs`, `GET /api/v1/runs/:id`, `GET /api/v1/runs/:id/events`, `POST /api/v1/runs/:id/{cancel,steer}`):** Accepts browser sessions, personal API keys, org API keys (mapped to an isolated workload user identity), and upstream OIDC human/workload JWTs. Live SSE streams support `Last-Event-ID` replay, evict lagging subscribers on overflow so clients reconnect and replay, and emit explicit `resync` + reconstructed terminal events when in-memory replay is unavailable.

## Substrate Actor Provisioning, Identity, and Sandbox Isolation

Each hosted Thread or subagent runs inside an isolated **Substrate Actor** sandbox provisioned directly by Guild Runtime via Substrate's gRPC API and dialed over `atenet-router`:

- **Durable Actor binding (`actor_bindings`):** Inside the provisioning callback—before egress activation or Actor resume—Guild persists the Actor's `actor_uid` mapped to `(org_id, user_id, chat_id, profile_id, subagent_run_id, tool_allowlist, tool_denylist)`. Both Guild Gateway and Guild Server verify Substrate ES256 Actor JWTs directly against `actor_bindings` and live `users` roles; user OIDC tokens, LLM provider keys, org connector secrets, and personal credentials never enter the sandbox.
- **Persistent vs. ephemeral Actors:** Ordinary Threads reuse their persistent Substrate Actor across Turns, suspending automatically after the Harness's configured idle timeout. Unattended Routine Turns targeting a different Profile than the delivery Thread's bound Profile and all child subagents run in ephemeral command-scoped Actors whose bindings are revoked and Actors deleted upon settlement.
- **Configuration reconciliation:** Before reusing a Thread's persistent Actor, Runtime compares the template spec, Profile binding, MCP allowlist/denylist, and canonical egress policy hash; any drift tears down and reprovisions the Actor (flushing `on_session_end` hooks first). Transient `GetActor` lookup errors fail the Turn cleanly without revoking or detaching a healthy Actor binding.
- **Pre-stream cancellation:** While a Turn is in pre-stream setup (Actor provisioning, `ConfigureSession`, or recall hooks), `Stop`/`CancelRun` cancels the Turn context immediately without waiting for `CancelGracePeriod` and settles the Turn as `cancelled` without sending `StartTurn`.

## Per-Turn Dynamic Instructions (`{{GUILD_INSTRUCTIONS}}`) and Lifecycle Hooks

Before opening a Turn's `RunTurn` stream, Guild runs configured or inherited org-level MCP lifecycle hooks (`on_session_start` on first turn or restored session, `before_turn` on subsequent turns) and dynamically assembles per-Turn instructions without mutating shared Profile state:

- **Lifecycle hooks:** Recall hooks execute in order with bounded per-hook timeouts and a 32 KiB combined recall text budget; exhausting the recall text budget stops appending text while still executing remaining configured hooks so fail-closed (`fail_open: false`) admission gates are never bypassed. Once recall hooks succeed, Guild atomically persists `hooks_admitted: true` and `memory_context` on `turn_commands.payload` before sending `StartTurn`.
- **Dynamic instruction assembly:** Guild combines Generated UI (`openui`) guidance (when enabled), Skill catalog discovery, paired-Machine Project `AGENTS.md` instructions, and recalled memory context, passing them in `StartTurn.turn_instructions`. Compatible Harnesses substitute `{{GUILD_INSTRUCTIONS}}` strictly within that Turn's context and strip the placeholder when empty.
- **Retain hooks:** After successful settlement (`after_turn`) or Actor replacement (`on_session_end`), Guild asynchronously invokes configured retain hooks.

## Streaming, Checkpointing, Usage Attribution, and Crash Recovery

Guild configures each Actor via idempotent `ConfigureSession` (passing the resolved model route, MCP server entries with propagated `approval_required_tools`, allowlists/denylists, and trace metadata including `x-guild-run-id`) and streams execution over bidirectional `HarnessService.RunTurn`:

- **Live projection & step durability:** Runtime projects `PhaseChanged` (`starting`, `recalling_memory`, `working`, `compacting`), `TextDelta`, and `ThinkingDelta` (gated by Harness `supports_thinking`) into `live_frame` and SSE streams. Pre-tool commentary/thinking (`StepCommit`), `ToolCallStarted`, and `ToolCallCompleted` persist as durable `thread_events` sharing the Turn's durably persisted `turn_num`.
- **Replay cursor safety:** Durable transcript events (`StepCommit`, `ToolCallStarted`, `ToolCallCompleted`, `CompactionCompleted`) and control frames (`ApprovalRequest`, `AskUserRequest`, `SpawnSubagentRequest`) advance `turn_commands.last_harness_seq` only after durable PostgreSQL persistence succeeds (freezing the replay cursor if persistence fails). `UsageReport` persists accumulated usage into `turn_commands.payload.usage` with a separate `usage_seq` deduplication watermark without advancing `last_harness_seq` past uncommitted text or thinking deltas. `TurnCompleted` advances `last_harness_seq` atomically inside the settlement transaction (`thread_events`, `agent_runs`, `usage_events`, and `FinishCommand`), retrying transient database conflicts and leaving the command recoverable if settlement fails.
- **Usage attribution:** `x-guild-run-id` propagates from Runtime through the Harness to Guild Gateway so delayed gateway usage writes bind strictly to the issuing `agent_runs` row and deduplicate against Runtime's fallback accounting without double-counting.
- **Harness & server crash recovery:** Harnesses write a durable in-progress turn checkpoint before invoking models or tools so a harness pod crash mid-turn fails closed (`turn_interrupted_by_restart`) instead of replaying side-effecting tool calls. On Guild Server restart, `Recover` fails orphaned child subagents (destroying their Substrate Actors and delivering failures to recovering parents or enqueueing durable async wakeups for settled parents), reattaches running Turns with `resume_after_seq`, reconciles missed `user_message` events, restores `turn_num` and `memory_context`, replays pending or resolved HITL approvals/questions, resumes queued Threads, and restores idle-suspension timers. A graceful server shutdown cancels local execution without settling active Turns or revoking ephemeral Routine Actors: `turn_commands` stay `running` and the next server resumes them.
- **Session restoration and history access:** When a Thread's persistent Actor is missing or replaced and history already exists, Guild records one durable `"Session was restored from transcript"` event in `thread_events`. Agents read complete durable history across Actor boundaries via `thread_history` and `thread_search` on `/api/v1/internal/guild-tools`.

## Auto-Compaction and Verified Manual Compaction

- **Proactive auto-compaction & overflow recovery:** `guild-harness-general` monitors context occupancy before each model step, automatically compacting conversation history when occupancy reaches the model's reserve threshold and retrying once after aggressive compaction on provider context-overflow errors. Compaction preserves recent turns verbatim (`keepRecentTokens`), splits strictly at safe user/tool-pair boundaries without orphaned tool results, and persists a durable `compaction` event on `CompactionCompleted`.
- **Manual compaction (`POST /api/v1/threads/:id/compact`):** Available (`compaction_available: true`) when the active Harness declares `supports_compaction`. Runtime tracks active compaction per Thread, rejects concurrent compaction attempts with `409 Conflict`, broadcasts live `compacting: true/false` state to connected clients, invokes `HarnessService.CompactSession`, propagates failed or truncated outcomes as errors, persists a durable `compaction` event only when confirmed (`compacted: true`), and updates context occupancy.

## Native Subagents

Profiles may enable native subagent delegation (`SpawnSubagentRequest`) in `sync` or `async` mode:

- **Atomic quota reservation:** Guild reserves `subagent_runs` under a root-chat PostgreSQL advisory lock (`max_depth`, `max_concurrent`, `max_total_per_turn` counted recursively across nested spawns).
- **Inherited isolation & narrowed policy:** Child subagents run in ephemeral Substrate Actors with inherited Machine bindings, pattern-aware narrowed tool allowlists (preserving explicitly qualified `slug:tool` patterns), unioned tool denylists, and `on_session_start` recall hooks.
- **Ledger & delivery:** Child executions project into `agent_runs` and live `subagent_tree` WebSocket frames. Sync children bubble interactive approvals to the parent Thread (when configured) and return terminal `SubagentUpdate` frames to the waiting parent; async children deliver live updates only when acknowledged as consumed by the parent Harness and otherwise commit `delivered_at` and a parent `subagent_result` wakeup Turn atomically via `DeliverAsyncSubagentWakeup`.

## Tools, Paired-Machine Projects, and Approvals

Hosted Actors reach Guild extensions through Guild Gateway and Guild Server internal routes authenticated with dedicated Substrate Actor JWT audiences:

- **Guild Gateway MCP (`/mcp/*`):** Serves curated org Shared Connections and per-user OAuth/personal connections under the Actor's IdP role reach, Profile allowlist/denylist, and server-side `always_ask` enforcement.
- **Paired-Machine Project tools (`/api/v1/internal/machine-tools`):** Exposes `project_status`, `project_read`, `project_write`, `project_edit`, and `project_exec` scoped strictly to the bound Project root on the Thread owner's paired Machine, enforcing `server/assets/exec_policy_base.rules` and exact-call approval claims.
- **Guild Actor tools (`/api/v1/internal/guild-tools`):** Exposes `thread_history`/`thread_search` (gated by `include_guild_history_tools`), App tools (gated by `include_app_tools`), and Skill tools under the Member's live role.
- **Member-filtered personal MCP (`/api/v1/internal/personal-mcp`) & Hosted Thread files (`/api/v1/internal/hosted-files`):** Serves the Member's custom personal MCP servers and Thread attachment listing, streaming, and output uploads.

Interactive `ApprovalRequest` and `AskUserRequest` frames flow directly over `HarnessService.RunTurn`. Approval IDs are namespaced by originating Turn (`runtime:<turnID>:<approvalID>`), evaluated against static exec rules, Thread approval mode (`ask`, `approve_for_me`, `full_access`), and exact-call `dispatch_approvals` receipts derived strictly from authoritative settled PostgreSQL decisions. Unattended runs evaluate `full_access` and `approve_for_me` judge policies and auto-deny calls that still require human confirmation.

## Routines

Routines are Member-owned recurring cron schedules managed through `/api/v1/routines` (`create`, `view`, `edit`, `pause`, `resume`, `run now`, `delete`). Each Routine stores its owner, prompt, optional Profile override, cron expression, timezone, paused state, consecutive failure count, and linked delivery Thread in PostgreSQL.

Guild's durable Routine scheduler claims due occurrences in PostgreSQL using `FOR UPDATE SKIP LOCKED`, verifies the Routine owner's current live roles against the resolved Routine Profile's `allowed_roles`, and dispatches each occurrence once under a stable occurrence ID through Guild Runtime:

- **Run Threads:** Each occurrence runs in its own internal child Thread of the delivery Thread. The Run transcript, prompt and tool steps stay in that run Thread. The Member opens it from Run history; it stays out of the sidebar and Activity.
- **Delivery:** On success the run Thread's final text blocks post as one assistant message into the Routine's linked Guild Thread (or a new Thread when configured). The delivery Thread links to its latest run Thread through `chats.parent_chat_id` and `chats.type = 'routine'`.
- **Failure notice and auto-pause:** A terminal failure records the failed Run and posts one failure notice in the delivery Thread. Three consecutive failed scheduled runs automatically pause the Routine until the Member resumes it.
- **Manual execution:** `POST /api/v1/routines/:id/run` creates an immediate occurrence using the same execution and delivery pipeline.
- **Run Thread relation:** `chats.type` is `user`, `subagent` or `routine`. Routine run chats have `type = 'routine'`, `internal = true` and `parent_chat_id` set to the delivery Thread. Routine run Threads from the agent runtime keep this same relation.
- **Shutdown handoff:** Graceful server shutdown cancels the scheduler lifecycle without stopping the active Turn or settling the occurrence. The occurrence stays `running` with its lease released; the next server's scheduler recovers the same occurrence and resumes the same run Thread.

## Memory and Files

Memory recall and retention run through Profile-configured or org-inherited MCP lifecycle hooks (`on_session_start`, `before_turn`, `after_turn`, `on_session_end`), backed by any configured MCP memory endpoint scoped to the Org, Profile, and Member principal.

A paired Project's working files stay on its Machine. Thread attachments (documents, images, and audio MIME types up to 64 MiB) live in S3-compatible object storage under Thread authorization. Hosted Threads supply current-turn attachments automatically, keep earlier Thread files accessible via `/api/v1/internal/hosted-files`, and provide an upload URL so Agents can deliver output files on any turn, including turns with no input files.
