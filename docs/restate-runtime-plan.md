# Guild Restate Runtime & Substrate Sandbox Plan

> **Branch:** `feat/restate-runtime` (from `origin/develop` at `d6268aa7`)
> **Status:** Locked architectural and implementation plan — ready for M0

---

## 1. Goals & Architectural Principles

Guild replaces Substrate-hosted BiDi gRPC harnesses (`guild.harness.v1.HarnessService`, `guild-harness-general`, `guild-harness-prime`, and `server/pkg/runtime`) with a **Restate-hosted Go agentic runtime** using **Agent Substrate strictly as a lazy, isolated execution sandbox**.

### Core Principles

1. **One native agentic loop in Go on Restate:** BYO harness container images are retired. Guild runs one Go agentic loop (`server/pkg/agentloop` + `server/pkg/restateexec`) backed by Restate 1.7 (`github.com/restatedev/sdk-go` v1.x).
2. **Substrate is purely a sandbox:** Substrate gVisor Actors run a minimal, rarely-changed Go sandbox daemon (`cmd/guild-sandboxd`, ~600 LOC) exposing file and shell operations over `atenet-router`. Non-sandbox turns never provision an Actor.
3. **Two-entity Restate model (`ChatSession` VO + `TurnWorkflow` Workflow):**
   - `ChatSession` (Virtual Object, keyed by `chat_id`) holds hot working session state (`context_messages`, `pending_queue`, `pending_steers`, `sandbox_actor_id`, `active_turn_id`) and executes **only millisecond-fast state mutations** (never LLM calls, tool calls, or HITL waits).
   - `TurnWorkflow` (Workflow, keyed by `turn_id`) owns the long-running, suspendable multi-step agentic loop for interactive turns, headless runs, routine runs, and subagents.
4. **Restate K/V for hot working context; PostgreSQL as durable read/history/query replica:**
   - `ChatSession` K/V keeps the active compacted model context (text + S3 attachment/artifact refs, never raw binary blobs) so turns and steps require **zero Postgres reads** in the steady state.
   - Completed steps, tool calls/results, HITL events, usage, runs, and terminal outcomes commit to PostgreSQL (`thread_events`, `agent_runs`, `usage_events`, `subagent_runs`, `dispatch_approvals`) so initial UI loads, `thread_list`, Activity, search, analytics, and existing `LISTEN`/`NOTIFY` contracts remain authoritative.
   - If `ChatSession` K/V is empty (existing threads or disaster recovery), it cold-hydrates once from PostgreSQL `thread_events`.
5. **Out-of-band ephemeral token streaming (no Postgres needed for live tokens):** Restate journals completed steps; live token/thinking deltas stream out-of-band from `restate.Run("llm-step")` via a `LivePublisher` interface directly to `guild-server` `pkg/hub` (~40ms batched), automatically sending an accumulated `snapshot` frame on stream reconnect so clients never see tail-only fragments.
6. **Zero database migrations for cutover:** The entire cutover runs against the existing PostgreSQL schema (`0055_turn_commands.sql` through `0174_*`). Retired tables and columns remain untouched during cutover and are tracked in the **Post-Cutover Cleanup Ledger (§11)** for safe, separate deletion later.
7. **Air-gapped sandboxes & single policy enforcement point:** Sandboxes never call `guild-gateway` or `guild-server` callbacks. The Restate worker calls `guild-gateway` directly over signed internal HMAC auth (`pkg/gateway.StampCallerHeaders`), eliminating `ActorJWT` LLM/MCP plumbing and multi-layer MCP tool-policy duplication.
8. **Zero Era 1 regressions:** Immutable versioned worker deployments in Kubernetes (no `force`-overwriting mutable URLs), bounded `restate.Run` retry policies with explicit `TerminalError` classification, and `always-replay` Testcontainers verification in CI.

---

## 2. Target System Architecture

```mermaid
flowchart LR
    subgraph Clients["Clients & Identity"]
        UI["Work Web / Desktop / Control Center"]
        Ext["External MCP / Headless API"]
        IdP["Upstream IdP (OIDC / SAML / SCIM)"]
    end

    subgraph GuildNS["Namespace: guild"]
        GS["guild-server (:8080)\nHTTP API, WebSocket Hub (pkg/hub + liveBuffers),\nPaired Machine Link, S3, Profiles, Routines"]
        RS["Restate Server (:8080 ingress / :9070 admin)\nDurable Journals, K/V State, Promises, Timers, Scopes"]
        GW["guild-worker (:9080, versioned revisions)\nChatSession VO, TurnWorkflow, agentloop"]
        GG["guild-gateway (:8081)\nCredential Vault, LLM Proxy, MCP Router,\nOAuth 2.1, Usage & Audit"]
        PG[("PostgreSQL\nDurable Read/History/Query Store\n& LISTEN/NOTIFY")]
        S3[("S3 Object Storage\nAttachments & Tool Artifacts")]
    end

    subgraph SubNS["Namespace: ate-system (Agent Substrate v1.0.0)"]
        API["ate-api-server (:443)\nActor & Egress Lifecycle"]
        RTR["atenet-router (:443)\nh2c gRPC Ingress"]
        EGR["atenet-egress\nDefault Air-Gapped (+ Optional Profile HTTPS)"]
        subgraph Pool["WorkerPool (gVisor)"]
            SBX["Lazy Sandbox Actor (thread-uuid / sub-uuid)\nguild-sandboxd (:80 h2c gRPC, :8081 /readyz)\n/data durable volume + /data/.idem"]
        end
    end

    UI <-->|"WS ServerFrames + HTTP"| GS
    Ext -->|"OIDC / API Key"| GS
    Ext -->|"OIDC"| GG
    GS <--> PG
    GS <--> S3

    GS -->|"Restate Ingress (Submit/Steer/Stop/Approve)"| RS
    RS <-->|"Durable Invocations"| GW

    GW -->|"Completed steps, runs, approvals"| PG
    GW <-->|"Hydrate/stage attachments & artifacts"| S3
    GW -->|"Signed Internal HMAC (/v1/* LLM + /mcp)"| GG
    GW -->|"Internal RPC (Machine dispatch / Guild tools / LivePublisher)"| GS

    GW -->|"SPIFFE mTLS (lazy Create/Resume/Suspend/Delete)"| API
    GW <-->|"SPIFFE mTLS + ate-target-actor (SandboxService gRPC)"| RTR
    RTR <-->|"h2c :80"| SBX
    SBX -.->|"Optional Profile-allowed external HTTPS only"| EGR

    GG <--> PG
```

---

## 3. Restate Entities & State Model

### 3.1 `ChatSession` Virtual Object (key = `chat_id`)

**Role:** Single-writer coordinator and hot working-context store for one Thread (user thread, routine run thread, or child subagent thread).

**Hard invariant:** Every exclusive handler completes in milliseconds. `ChatSession` **never** calls LLMs, tools, Substrate APIs synchronously in hot handlers, or awaits promises/awakeables. All calls from `ChatSession` to `TurnWorkflow` are **one-way `WorkflowSend`** (non-blocking).

#### K/V State Keys
| Key | Type | Notes |
| --- | --- | --- |
| `hydrated` | `bool` | Whether `context_messages` has been loaded from PG `thread_events` at least once. |
| `context_messages` | `[]ModelMessage` | Active compacted LLM window. Text + structured tool calls/results (summaries ≤64 KiB) + S3 attachment/artifact IDs. **No raw base64/binary blobs.** |
| `context_occupancy` | `ContextOccupancy` | `{tokens, context_limit, model, updated_at}` for the context meter. |
| `active_turn_id` | `string` | Empty when idle. |
| `active_invocation_id` | `string` | Restate invocation ID of active `TurnWorkflow` (for fallback `CancelInvocation`). |
| `stopping_turn_id` | `string` | Non-empty while a graceful Stop is in progress on `active_turn_id`. |
| `compacting` | `bool` | True while a manual compaction workflow holds `active_turn_id`. |
| `pending_queue` | `[]QueuedTurn` | Inspectable, removable FIFO queue (`{message_id, user_text, attachment_ids, mode, profile_override, unattended, created_at}`). |
| `pending_steers` | `[]SteerInput` | Steers + async subagent deliveries waiting for the active turn's next step boundary. |
| `seen_message_ids` | `map[string]SeenEntry` | Bounded ring (e.g., last 64 message IDs) for idempotent `Submit` / `stop_and_send` / `EnqueueSteer`. |
| `sandbox` | `SandboxRef` | `{actor_name, actor_uid, template_hash, egress_hash, activity_seq, ephemeral}` — empty until first sandbox tool call. |

#### Handlers
| Handler | Mode | Behavior |
| --- | --- | --- |
| `Submit(cmd)` | Exclusive | Idempotency check on `cmd.MessageID`. Hydrates context from PG if `!hydrated`. If idle, starts `TurnWorkflow[turn_id].Run(...)` via `WorkflowSend` and records `active_turn_id` + `active_invocation_id`. If busy: `queue` appends to `pending_queue`; `stop_and_send` places `cmd` at front of `pending_queue` and initiates Stage 1 Stop on the existing `active_turn_id` only. |
| `WithdrawQueued(message_id)` | Exclusive | Removes matching item from `pending_queue` and mirrors removal to PG / `guild_turn_queue`. |
| `EnqueueSteer(req)` | Exclusive | Verifies `active_turn_id == req.TurnID` (or active turn exists), dedupes by `steer_id`, appends to `pending_steers`, persists `user_message` to PG. |
| `DrainSteers(turn_id)` | Exclusive | Called by `TurnWorkflow` at each step boundary. Returns `{steers, stop_requested}` and clears `pending_steers`. |
| `RequestStop(req)` | Exclusive | Marks `stopping_turn_id = active_turn_id`, fires `TurnWorkflow[target].SignalStop()` (`WorkflowSend`), emits ephemeral `turn_stop:<target>` abort, schedules 5s `ForceCancelTurn(target)`. |
| `ForceCancelTurn(target_turn_id)` | Exclusive | Delayed fallback (5s). No-op if `active_turn_id != target_turn_id`. Otherwise calls `restate.CancelInvocation(ctx, active_invocation_id)` and schedules `FinalizeCancelledTurn(target_turn_id)` (+5s) to guarantee escape. |
| `FinalizeCancelledTurn(target_turn_id)` | Exclusive | Safety net if invocation was killed without cleanup: clears `active_turn_id`, marks PG run cancelled, dispatches next `pending_queue[0]`. |
| `CommitTurnResult(res)` | Exclusive | Called by `TurnWorkflow` before exit. If `res.Status == "completed"` and `len(pending_steers) > 0`, drains steers and returns `{settled: false, steers}` so the turn runs one more step (eliminates end-of-turn steer race). Otherwise commits `context_messages`, `context_occupancy`, and `sandbox` ref, clears `active_turn_id`/`stopping_turn_id`, schedules delayed `SuspendIdleSandbox(activity_seq)`, and pops/dispatches `pending_queue[0]` if present. |
| `StartCompaction(req)` | Exclusive | Rejects with `409 Conflict` if `active_turn_id != ""`. Sets `active_turn_id = req.TurnID`, `compacting = true`, fires `TurnWorkflow[req.TurnID].RunCompaction(...)` via `WorkflowSend`. |
| `ApplyCompaction(res)` | Exclusive | Replaces `context_messages` & `context_occupancy`, clears `active_turn_id` & `compacting`, dispatches `pending_queue[0]` if queued while compacting. |
| `DeliverSubagentResult(res)` | Exclusive | Called by a finished async child `TurnWorkflow`. Marks `delivered_at` in PG. If parent `active_turn_id != ""`, appends to `pending_steers`; if idle, enqueues a `subagent_result` wakeup turn and dispatches `TurnWorkflow`. |
| `RecordSandboxActivity(ref)` | Exclusive | Updates `sandbox` ref and increments `activity_seq` when `TurnWorkflow` lazily provisions a Substrate Actor. |
| `SuspendIdleSandbox(expected_seq)` | Exclusive | Delayed send after `idle_timeout`. No-op if `active_turn_id != ""` or `sandbox.activity_seq != expected_seq` or `sandbox.ephemeral`. Suspends the Substrate Actor via `restate.Run("suspend-actor")`. |
| `GetState()` | Shared | Instant read-only snapshot of `active_turn_id`, `compacting`, `pending_queue`, `context_occupancy`, `sandbox`. |

---

### 3.2 `TurnWorkflow` Workflow (key = `turn_id`)

**Role:** Executes one complete Turn (interactive chat, headless run, routine run, or child subagent) or one manual compaction job.

#### Handlers
| Handler | Mode | Behavior |
| --- | --- | --- |
| `Run(input)` | Workflow `Run` (exclusive, once per `turn_id`) | Runs the full agentic loop (below). |
| `ResolveApproval(req)` | Shared (`WorkflowSharedContext`) | Resolves `restate.Promise[ApprovalDecision](ctx, "approval:"+req.CallID)`. |
| `AnswerQuestion(req)` | Shared (`WorkflowSharedContext`) | Resolves `restate.Promise[AskUserResponse](ctx, "question:"+req.QuestionID)`. |
| `SignalStop(req)` | Shared (`WorkflowSharedContext`) | Resolves `restate.Promise[StopSignal](ctx, "stop")`. |
| `GetStatus()` | Shared (`WorkflowSharedContext`) | Returns current phase/turn metadata for headless inspection. |

*(Manual compaction uses a sibling `CompactWorkflow` keyed by `compact_turn_id` so `TurnWorkflow.Run` stays strictly one-responsibility.)*

#### `TurnWorkflow.Run` Loop Structure
```
1. Admit & setup:
   - Emit live phase "starting".
   - If session has recall hooks (`on_session_start` / `before_turn`):
     emit phase "recalling_memory" -> restate.Run("recall-hooks", bounded timeout, 32 KiB budget, fail-closed respected).
   - Assemble dynamic per-turn system prompt (Profile base prompt + Skills + OpenUI + Project AGENTS.md + recalled memory).
   - Append user message (+ attachment metadata) to local `messages` slice.
   - Persist initial `user_message` / `agent_runs` start row to PG if not already persisted at HTTP admission.

2. Step loop:
   a. Check `ChatSession[chat_id].DrainSteers(turn_id)`:
      - If `stop_requested`: break to cancellation settlement.
      - Append any `steers` to `messages`.
   b. Proactive auto-compaction check:
      - If `lastContextTokens >= contextLimit - reserveTokens`:
        emit phase "compacting" -> `restate.Run("auto-compact")` -> persist `compaction` event to PG -> trim local `messages`.
   c. Emit phase "working" -> `restate.Run("llm-step-N", retryPolicy)` :
      - Hydrate image/document bytes from S3 as needed (kept out of Restate K/V).
      - Stream SSE from `guild-gateway` (`/v1/*` with internal HMAC headers + `X-Guild-Run-Id`).
      - Push batched `guild_live_frame` deltas (~40ms) out-of-band; emit `live_reset` on step attempt start so retries never garble UI text.
      - Respect ephemeral `turn_stop:<turn_id>` abort channel: if triggered mid-stream, stop reading and return `LLMStepResult{Text: partial, Interrupted: true}` as a normal journaled value.
      - On provider context-overflow error, return `LLMStepResult{Overflow: true}` (typed field, never string-matched from `TerminalError`).
   d. Handle `LLMStepResult`:
      - If `Overflow` and not yet retried: run one aggressive `restate.Run("overflow-compact")`, persist to PG, retry step.
      - If `Interrupted`: persist `AssistantMessage{interrupted: true}` to PG, break to cancellation settlement.
      - Persist completed step (`StepCommit` commentary/thinking + `ToolCallStarted` rows + incremental usage) to PG (`restate.Run("pg-step-N")`).
      - Append assistant message to local `messages`.
      - If no tool calls:
        call `ChatSession[chat_id].CommitTurnResult(turn_id, messages, occupancy, status="completed")`:
        - If `{settled: false, steers}`: append `steers` and continue loop!
        - Else: break to post-turn hooks (`after_turn` async) and return `TurnResult`.
   e. Execute tool calls (in model order, or parallel `restate.Wait` for safe read-only / multi-subagent batches):
      - Policy & approval check (single enforcement point: Profile allowlist/denylist, `always_ask`, `exec_policy_base.rules`, Thread approval mode, unattended AI judge / auto-deny):
        - If human approval required:
          persist `approval_request` to PG -> `restate.WaitFirst(ctx, restate.Promise("approval:"+callID), stopPromise, restate.After(timeout))` -> persist `approval_decision` + `dispatch_approvals` receipt to PG.
      - Dispatch by tool kind:
        - `ask_user`: persist `question_request` -> `restate.WaitFirst(ctx, restate.Promise("question:"+qID), stopPromise, restate.After(timeout))` -> persist `question_answer`.
        - External MCP tool: `restate.Run("mcp-tool-...", noAutoRetryOnWrite)` -> direct internal HMAC call to `guild-gateway /mcp`.
        - Guild internal tool (`thread_history`, `thread_search`, Apps, Skills): `restate.Run("guild-tool-...")`.
        - Paired-Machine tool (`project_*`): verify machine online & static exec policy -> create `restate.Awakeable[ToolResult]` -> `restate.Run("dispatch-machine-tool")` sends `tool_dispatch` over `LiveHub` -> `restate.WaitFirst(ctx, awakeable, stopPromise, restate.After(timeout))`.
        - Sandbox tool (`bash`, `read_file`, `write_file`, `edit_file`, `list_files`, `search_files`, `upload_file`):
          lazily ensure Substrate Actor (recording binding on `ChatSession` if persistent, or local if ephemeral) -> `restate.Run("sandbox-tool-...")` calling `SandboxService` over `atenet-router` with `idempotency_key = turn_id:step:call_id`.
        - Native subagent (`spawn_subagent`):
          reserve quota in PG -> launch child `TurnWorkflow[child_turn_id]` (`RequestFuture` + `restate.Wait` raced with `stopPromise` & `restate.After(childTimeout)` for `sync`; `WorkflowSend` for `async`).
      - Spill outputs >64 KiB to S3 (`tool_artifacts`), persist `ToolCallCompleted` to PG, append tool results to `messages`.

3. Settlement & Cancellation Cleanup (Saga block on `stop` or cancellation `TerminalError`):
   - Cancel any active child subagent invocations (`SignalStop` + `restate.CancelInvocation`).
   - If `ephemeral_sandbox`: destroy child/override Substrate Actor (`restate.Run("delete-ephemeral-actor")`).
   - Persist terminal `agent_runs` + `thread_events` + `usage_events` atomically in PG.
   - Call `ChatSession[chat_id].CommitTurnResult(...)` (idempotent by `turn_id`).
   - If async child subagent: call `ChatSession[parent_chat_id].DeliverSubagentResult(...)`.
   - Fire `after_turn` / `on_subagent_complete` hooks asynchronously.
```

### 3.3 `RoutineScheduler` Virtual Object & `RoutineRunWorkflow` (Full One-Off Rewrite)

Routines move onto Restate in the same cutover, retiring `server/pkg/routines/scheduler.go` (1,654 LOC) without deleting any existing PostgreSQL routine data or rows:

- **`RoutineScheduler` Virtual Object (key = `routine_id`)** — *millisecond-fast handlers only*:
  - K/V state: `generation` (`uint64`), `schedule` (cron), `timezone`, `enabled`, `paused`, `consecutive_failures`, `next_run_at`.
  - `SyncSchedule(cfg)` *(exclusive)*: increments `generation` (invalidating superseded delayed ticks), updates schedule/pause state and `agent_routines.next_run_at` in PG, and—if `enabled && !paused`—schedules the next `Tick(generation)` via `ObjectSend(...).Send(gen, restate.WithDelay(delay))`.
  - `Tick(expected_generation)` *(exclusive)*: returns immediately if `expected_generation != generation` or `!enabled` or `paused`. Schedules the following `Tick(generation)` immediately, then dispatches **`RoutineRunWorkflow[occurrence_id].Run({scheduled: true})`** via one-way `WorkflowSend` (idempotent key `routine:<id>:<scheduled_for>`).
  - `RunNow(occurrence_id)` *(exclusive)*: immediately dispatches **`RoutineRunWorkflow[occurrence_id].Run({scheduled: false})`** via one-way `WorkflowSend`.
  - `RecordOutcome(occurrence_id, scheduled, succeeded, errText)` *(exclusive)*: on `scheduled` runs, resets `consecutive_failures = 0` on success or increments on failure; at `>= 3`, sets `paused = true`, increments `generation`, and updates `agent_routines` (`paused = true`, `auto_paused_at = now()`) in PG.
- **`RoutineRunWorkflow` Workflow (key = `occurrence_id`)**:
  - Verifies the Routine owner's current live roles against the resolved Routine Profile's `allowed_roles`.
  - Creates the internal run Thread (`chats.type = 'routine'`, `internal = true`, `parent_chat_id = delivery_chat_id`) and `routine_occurrences` row in PG.
  - Invokes `TurnWorkflow[turn_id].Run(unattended: true, ephemeral_sandbox: true)` raced against `restate.After(15 * time.Minute)` (cancelling `TurnWorkflow` cleanly on timeout).
  - On success: moves delivered attachments into `delivery_chat_id`, posts one assistant message to `delivery_chat_id`, commits `routine_occurrences`, notifies `OnTurnEnded` (Web Push). On failure/timeout: posts one failure notice in `delivery_chat_id`.
  - Reports terminal outcome back to `RoutineScheduler[routine_id].RecordOutcome(...)`.
- **Bootstrap on startup (zero migration):** On `guild-server` boot, seed `RoutineScheduler[id].SyncSchedule(...)` (idempotent) for all existing `agent_routines WHERE enabled = true AND paused = false` in PostgreSQL.

### 3.4 Deadlock-Free Call Graph Verification

| Caller | Callee | Call Mode | Blocks Caller? | Cycle Possible? |
| --- | --- | --- | --- | --- |
| `guild-server` HTTP | `ChatSession[chat_id]` | Exclusive / Shared RPC | Yes (~1ms) | No |
| `guild-server` HTTP | `TurnWorkflow[turn_id]` (`ResolveApproval`/`AnswerQuestion`) | Shared RPC | Yes (~1ms) | No |
| `ChatSession[chat_id]` | `TurnWorkflow[turn_id]` (`Run`, `SignalStop`) | **One-way `WorkflowSend`** | **No** | **No** |
| `TurnWorkflow[turn_id]` | `ChatSession[chat_id]` (`DrainSteers`, `CommitTurnResult`, `RecordSandboxActivity`) | Exclusive RPC | Yes (~1ms) | No (`ChatSession` never awaits `TurnWorkflow`) |
| `TurnWorkflow[parent]` | `TurnWorkflow[child]` | `RequestFuture` (sync) or `WorkflowSend` (async) | Sync only | No (strict depth DAG: `child.depth = parent.depth + 1 <= max_depth`) |
| `TurnWorkflow[child]` | `ChatSession[parent]` (`DeliverSubagentResult`) | Exclusive RPC / `ObjectSend` | Fast / No | No (`ChatSession[parent]` never awaits `TurnWorkflow[child]`) |
| `RoutineScheduler[routine_id]` | `RoutineRunWorkflow[occ_id]` | **One-way `WorkflowSend`** | **No** | **No** |
| `RoutineRunWorkflow[occ_id]` | `TurnWorkflow[turn_id]` | `RequestFuture` (raced with 15m timer) | Yes | No (`TurnWorkflow` never calls `RoutineRunWorkflow`) |
| `RoutineRunWorkflow[occ_id]` | `RoutineScheduler[routine_id]` (`RecordOutcome`) | Exclusive RPC / `ObjectSend` | Fast / No | No (`RoutineScheduler` never awaits `RoutineRunWorkflow`) |

---

## 4. Substrate Sandbox Daemon (`cmd/guild-sandboxd`)

Substrate keeps what it is great at—gVisor isolation, warm `WorkerPool` scheduling, `/data` durable volumes, idle snapshots, and default-deny egress—while shedding all LLM, MCP, session, and turn logic.

### 4.1 `proto/guild/sandbox/v1/sandbox.proto`

A tiny unary/server-streaming gRPC service served over h2c on `:80` (with `/readyz` on `:8081`):

```protobuf
service SandboxService {
  rpc Exec(ExecRequest) returns (ExecResponse);          // idempotency_key, command, workdir, timeout_seconds, env
  rpc CancelExec(CancelExecRequest) returns (CancelExecResponse);
  rpc ReadFile(ReadFileRequest) returns (ReadFileResponse);
  rpc WriteFile(WriteFileRequest) returns (WriteFileResponse);
  rpc EditFile(EditFileRequest) returns (EditFileResponse);
  rpc ListFiles(ListFilesRequest) returns (ListFilesResponse);
  rpc SearchFiles(SearchFilesRequest) returns (SearchFilesResponse);
  rpc StageFile(StageFileRequest) returns (StageFileResponse);       // write S3 attachment bytes into /data/workspace/attachments/
  rpc ReadArtifact(ReadArtifactRequest) returns (ReadArtifactResponse); // read agent-created file bytes for S3 upload
}
```

### 4.2 Sandbox Properties

- **Idempotent command execution:** `Exec` accepts `idempotency_key` (`turn_id:step:call_id`). Before spawning `bash`, `guild-sandboxd` writes a sentinel under `/data/.idem/<key>.started` and caches the bounded exit code + stdout/stderr in `/data/.idem/<key>.done`. If `restate.Run("sandbox-tool")` retries after a worker crash:
  - `.done` exists → returns cached result without re-running the command.
  - `.started` exists without `.done` (sandbox died mid-command) → fails closed (`command_interrupted_by_sandbox_restart`) instead of double-executing side effects.
- **Lazy provisioning:** Threads without sandbox tool calls never create a Substrate Actor. First sandbox tool call provisions (or resumes) the Thread's Actor via `server/pkg/substrate`, caches `sandbox` ref on `ChatSession`, and stages any current-turn attachments needed in `/data/workspace`.
- **Default air-gapped egress:** `BuildSandboxEgressPolicy` creates a default-deny egress policy with **zero `guild-gateway` or `guild-server` rules** (unless a Profile explicitly adds external HTTPS/TLS allowlist domains for `pip`/`git`/`curl`). No `ActorJWT` is minted or injected for LLM or MCP traffic.
- **Idle suspension:** Driven by `ChatSession`'s durable delayed send `SuspendIdleSandbox(expected_activity_seq)` after `profile.idle_timeout_seconds`—no in-memory `idleTimers` map in `guild-server`.

---

## 5. Live Streaming & WebSocket Integration

Guild's live-state contract ([docs/domain/005-live-state.md](domain/005-live-state.md)) remains intact with **zero client wire-protocol breakage** and **zero Postgres involvement for ephemeral token streaming**:

1. **Durable step & state updates** (`thread_events`, `turn_commands`/`queue`, `chat_status`, `subagent_tree`, `context_usage`, `compaction`, `agent_runs`, `routines`) commit to PostgreSQL at completed step boundaries and flow through existing `LISTEN`/`NOTIFY` channels → `pkg/hub.NotifyHub`.
2. **Ephemeral token streaming (`live_frame`) via `LivePublisher` (Postgres-free, self-healing):**
   - Restate does not support native HTTP/gRPC response streaming out of a handler; per Restate's own AI harness pattern (`onChunk`), individual tokens are not journaled—only completed LLM responses are journaled atomically.
   - Inside `restate.Run("llm-step-N")`, `guild-worker` batches streaming `delta` / `thinking_delta` / `phase` chunks (~40ms) and pushes them directly to `guild-server`'s `pkg/hub` over a persistent internal HTTP/2 or gRPC stream (or direct in-process call in single-binary tests), carrying a monotonic `chunk_seq` per `(turn_id, step)`.
   - `pkg/hub` owns volatile `liveBuffers[chat_id]` in RAM and clears it on `guild_thread_committed` or `live_reset`.
   - **Automatic prefix self-heal on reconnect:** `guild-worker` already holds `accumulatedText` and `accumulatedThinking` in memory for the active `restate.Run("llm-step-N")`. Whenever the worker's stream to `guild-server` reconnects (e.g., after a `guild-server` pod restart) or `guild-server` reports `need_snapshot` (received `chunk_seq > 1` with no active buffer for `(turn_id, step)`), `guild-worker` automatically sends one `{kind: "snapshot", turn_id, step, seq, text, thinking}` frame. `pkg/hub` hydrates `liveBuffers[chat_id]` and calls `OnLiveReset` so connected clients immediately see the complete prefix + live tail—never a tail-only fragment.
   - **Worker retry reset:** On mid-stream `restate.Run` retry, `chunk_seq = 1` emits `live_reset` before token 1 so `pkg/hub` clears stale partial text cleanly.
   - `LivePublisher` stays a narrow Go interface so multi-replica pub/sub (e.g., NATS/Redis) can be plugged in later without touching `ChatSession` or `TurnWorkflow`.
3. **Headless Run SSE (`GET /api/v1/runs/:id/events`):** Subscribes to the same `LivePublisher` / `pkg/hub` live feed + PostgreSQL `thread_events` for `Last-Event-ID` replay of committed steps.

---

## 5.1 Zero-Migration PostgreSQL Compatibility

The entire Restate + Substrate Sandbox cutover runs with **zero database migrations** against the current schema (`0055_turn_commands.sql` through `0174_repair_legacy_routine_chat_links.sql`):

| Table | How the Restate runtime uses it (zero DDL changes) |
| --- | --- |
| `turn_commands` | Uses existing `id`, `chat_id`, `status` (`pending`/`submitted`/`running`/`completed`/`failed`/`cancelled`), `invocation_id`, `runtime_run_id`, `stop_requested`, `profile_id`, `subagent_run_id`, `kind`, and `payload JSONB`. `last_harness_seq` stays at `DEFAULT 0`. |
| `thread_events` | Unchanged append-only log of completed steps, tool calls/results, approvals, questions, and `compaction` anchors (also used for cold-hydrating `ChatSession` K/V). |
| `chats` | Uses existing `profile_id`, `parent_chat_id`, `subagent_run_id`, `type`, `internal`, and nullable `active_actor_uid` / `active_actor_name` (NULL when no sandbox Actor is provisioned). |
| `subagent_runs` | Uses all existing columns (nullable `actor_uid` / `actor_name`) and existing `trg_subagent_runs_notify` trigger. |
| `agent_runs`, `usage_events`, `dispatch_approvals`, `agent_routines`, `routine_occurrences` | All runtime-neutral columns (`profile_id`, `runtime_run_id`, `subagent_run_id`, nullable `actor_uid`) already exist. |
| `harnesses` & `profiles` | `profiles.harness_id` is `NOT NULL REFERENCES harnesses(id) ON DELETE RESTRICT`. Keep `harnesses` untouched and point the built-in `general` row at `GUILD_SANDBOX_IMAGE` (reusing its sizing/idle-timeout columns as sandbox defaults). |
| `actor_bindings` | Left untouched in Postgres (unused by air-gapped sandboxes); marked for post-cutover cleanup in §11. |

---

## 6. Gateway, Profiles & UI Simplification

1. **`guild-gateway` direct internal auth:**
   - `guild-worker` calls `guild-gateway` `/v1/*` and `/mcp` using `gateway.StampCallerHeaders` (signed HMAC with live `CallerIdentity`: `OrgID`, `UserID`, `Email`, `Role`, `Teams`, `Roles`, `IsBot`) plus `X-Guild-Run-Id`.
   - `guild-gateway` keeps its existing OIDC JWT + API Key paths for external direct `/mcp` and `/v1/*` clients, its credential vault, single-winning-connection isolation, usage accounting, and audit logs.
   - `actor_bindings` and `ate-idp-server` JWKS verification are no longer on the hot path for LLM/MCP tool execution (eliminating the 30-second actor revocation cache window on hosted runs).
2. **Single MCP tool policy enforcement:**
   - Profile `tool_allowlist`, `tool_denylist`, `approval_required_tools`, and `integrations` are evaluated once in `pkg/agentloop` + enforced authoritatively in `guild-gateway`—no 3-layer synchronization across an in-sandbox MCP bridge.
3. **Profiles & Harnesses cleanup (zero-migration, no Harnesses UI in Control Center):**
   - Control Center has **no Harnesses configuration or sandbox image picker**. The sandbox container image is a single deployment-level setting (`GUILD_SANDBOX_IMAGE`).
   - Profiles own model route, system prompt, MCP tool policy, egress profile, lifecycle hooks, subagent policy, `allowed_roles`, and `available_in_work` (plus optional sandbox sizing overrides if needed later).
   - **Zero-migration backing:** Keep the `harnesses` table untouched and auto-seed/update the built-in `general` row with `GUILD_SANDBOX_IMAGE` at startup so existing `profiles.harness_id NOT NULL` rows remain valid without a migration. Remove the Control Center Harnesses tab/section (`controlcenter/src/runtime/HarnessesSection.tsx`) and mark `/api/v1/org/harnesses` + `harnesses` WS frames for deprecation cooldown in §11.

---

## 7. Operational Guardrails & Kubernetes Deployment

1. **Immutable Worker Versioning (preventing Era 1's `RT0016`):**
   - Never run `restate deployments register --force` against a single mutable URL in dev/prod Kubernetes.
   - Deploy Restate with the **Restate Kubernetes Operator** (`RestateCluster` + `RestateDeployment` for `guild-worker`), which creates immutable per-revision Services so in-flight `TurnWorkflow`s finish draining on their starting binary while new turns land on the latest revision.
   - Keep `guild-server` (HTTP/WebSocket Hub, paired Machines) as a normal Deployment decoupled from `guild-worker`'s versioned drain lifecycle.
   - Document the Restate Kubernetes Operator installation, `RestateCluster`/`RestateDeployment` configuration, and upgrade/draining behavior in `docs/deploy-nuances.md` and `deploy/kubernetes/README.md`.
2. **Restate K/V, Journal Hygiene & Cleanup Policy:**
   - Never journal secrets (LLM keys, OAuth tokens, gateway HMAC keys) in `restate.Run` inputs/outputs—re-resolve credentials inside `restate.Run`.
   - Never store raw attachment/image bytes in `ChatSession` K/V—store S3 IDs + bounded text excerpts only.
   - Set Restate `inactivity_timeout` appropriately for long LLM/tool steps (e.g., 5–10m).
   - **Aggressive retention & VO eviction (PG is the permanent store):**
     - `TurnWorkflow`, `CompactWorkflow`, `RoutineRunWorkflow`: `WithWorkflowRetention(1 * time.Hour)` and `WithJournalRetention(1 * time.Hour)`.
     - `ChatSession`, `RoutineScheduler`: `WithIdempotencyRetention(1 * time.Hour)` and `WithJournalRetention(1 * time.Hour)`.
     - `ChatSession` K/V eviction: ephemeral subagent & routine-run sessions call `restate.ClearAll(ctx)` immediately upon settlement; user threads schedule a delayed `EvictColdState(expected_activity_seq)` after **24 hours** idle (`restate.ClearAll(ctx)` when idle, transparently re-hydrating from Postgres `thread_events` on next message).
     - `RoutineScheduler` K/V clears via `restate.ClearAll(ctx)` when a routine is deleted.
     - Mirror retention defaults in `RestateCluster` (M4).
3. **Bounded Retries & Flow Control:**
   - Explicit `restate.WithMaxRetryAttempts(3)` on LLM `restate.Run` calls (transient 429/5xx only); 4xx, policy denials, and permanent tool errors return `restate.ToTerminalError(...)`.
   - Write-class MCP tools default to `WithMaxRetryAttempts(1)` (fail closed rather than double-mutate).
   - Use Restate 1.7 Scopes / Limit Keys per `org_id` / `user_id` for multi-tenant concurrency fairness.
4. **Testing Strategy (preventing Era 1's `#[ignore]` gap):**
   - Fast unit tests for `pkg/agentloop` (LLM client, compaction, tool policy, schema validation, prompt assembly) with pure Go mocks.
   - Integration & **always-replay** tests using `github.com/restatedev/sdk-go/testing` (Testcontainers) with `RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT=0m`, paired with `server/pkg/substrate/subtest` (in-memory fake Substrate running real `guild-sandboxd` in-process!).
   - Every handler logic change must pass the always-replay suite in `./scripts/check.sh` and CI.

---

## 8. Codebase Impact: Keep, Extract, Replace, Delete

| Path | Action | Notes |
| --- | --- | --- |
| `server/pkg/substrate/` (+ `subtest`) | **Keep & simplify** | Keep `ate-api-server` & `atenet-router` SPIFFE mTLS client, `ActorTemplate`, `Actor`, `EgressPolicy`, `subtest`. Swap `HarnessService` dial helper for `SandboxService`; drop `actorjwt.go` from hosted-run hot path if unused. |
| `server/cmd/guild-sandboxd/` + `proto/guild/sandbox/v1/` | **New (~800 LOC)** | Extract `sandbox_tools.go` from `guild-harness-general` into a minimal gRPC sandbox daemon with `/data/.idem/` idempotency cache; build `harnesses/sandbox/Dockerfile`. |
| `server/pkg/agentloop/` | **New (~2.5–3k LOC)** | Extract and clean up reusable pieces from `guild-harness-general` (`llm.go`, `compaction.go`, `mcp_bridge.go`, `schema_validate.go`) + dynamic prompt assembly + tool policy/approval evaluation. |
| `server/pkg/restateexec/` | **New (~2.5–3.5k LOC)** | `ChatSession` VO, `TurnWorkflow` + `CompactWorkflow`, `TurnRuntime` adapter implementing `threads.TurnRuntime`, Restate ingress client, always-replay Testcontainers suite. |
| `server/cmd/guild-worker/` | **New (~200 LOC)** | Stateless Restate worker binary serving `:9080` (versioned by Restate Operator). |
| `server/pkg/hub/` | **Small update** | Own volatile `liveBuffers` fed by `guild_live_frame` NOTIFY / `LivePublisher` + clear on `guild_thread_committed`/`live_reset`. |
| `server/pkg/threads/`, `pkg/gateway/`, `pkg/machines/`, `pkg/apps/`, `pkg/skills/` | **Keep** | `threads.TurnRuntime` interface stays the boundary; `gateway` adds/tightens internal HMAC enforcement for hosted `/v1/*` and `/mcp`. |
| `server/pkg/runtime/` (28.7k LOC) | **Retire** | Move Profiles store + Headless Run HTTP routes into focused packages (`pkg/profiles`, `pkg/runs` or slim `pkg/runtime/http.go`); delete `runtime.go` (5.4k), `subagents.go` (1.9k), `recovery_hitl.go` (538), `runtime_test.go` (15.3k). |
| `server/cmd/guild-harness-general/` (13.5k LOC) | **Delete** | Logic extracted into `pkg/agentloop` + `cmd/guild-sandboxd`. |
| `server/cmd/guild-harness-prime/` (5.2k LOC) | **Delete** | Retired along with BYO harnesses. |
| `proto/guild/harness/v1/` & `server/pkg/harnesspb/` | **Delete** | Replaced by minimal `proto/guild/sandbox/v1/`. |
| `harnesses/general`, `prime-v2`, `adk`, `prime` | **Delete** | Replaced by single `harnesses/sandbox/Dockerfile`. |
| `server/pkg/routines/scheduler.go` (50 KB) | **Replace in M2/M3** | Replaced in full by `RoutineScheduler` VO + `RoutineRunWorkflow`; keep existing PG `agent_routines` / `routine_occurrences` data intact and track retired lease/polling columns in §11. |

**Net expected reduction:** ~51.5k LOC execution/harness surface → ~8–10k LOC (including comprehensive always-replay tests).

---

## 9. Phased Implementation Plan

### M0 — Sandbox Protocol & `guild-sandboxd`
- Define `proto/guild/sandbox/v1/sandbox.proto` and generate Go stubs (`server/pkg/sandboxpb`).
- Extract `sandbox_tools.go` into `server/cmd/guild-sandboxd` with `/data/.idem/` idempotency cache, `CancelExec`, `StageFile`, `ReadArtifact`, and `/readyz`.
- Update `server/pkg/substrate` (`SandboxClient` over `atenet-router`, default air-gapped `BuildSandboxEgressPolicy`, `subtest` harness running `guild-sandboxd` in-memory).
- Build `harnesses/sandbox/Dockerfile`.
- **Gate:** `go test -race ./pkg/substrate/... ./cmd/guild-sandboxd/...` verifying idempotent `Exec`, crash fail-closed, `CancelExec`, file ops, and lazy Actor resume.

### M1 — Pure Go `pkg/agentloop` (Restate-Independent Core)
- Extract LLM streaming client (OpenAI/Anthropic via `guild-gateway`), compactor (proactive + overflow + manual), MCP Streamable HTTP client (`call_tool` deferred discovery + schema validation), tool dispatcher interface, and dynamic prompt/hook assembly from `guild-harness-general` and `pkg/runtime/hooks.go`.
- Ensure `guild-gateway` enforces signed internal HMAC + `X-Guild-Run-Id` usage attribution cleanly for worker calls.
- **Gate:** Pure `go test -race ./pkg/agentloop/... ./pkg/gateway/...` with zero Docker/K8s dependencies.

### M2 — Restate `ChatSession`, `TurnWorkflow`, `CompactWorkflow`, & `RoutineScheduler`
- Add `github.com/restatedev/sdk-go` v1.x and `github.com/restatedev/sdk-go/testing`.
- Implement `ChatSession` VO (`Submit`, `WithdrawQueued`, `EnqueueSteer`, `DrainSteers`, `RequestStop`, `ForceCancelTurn`, `FinalizeCancelledTurn`, `CommitTurnResult`, `StartCompaction`, `ApplyCompaction`, `DeliverSubagentResult`, `RecordSandboxActivity`, `SuspendIdleSandbox`, `GetState`) with cold-hydration from PG `thread_events`.
- Implement `TurnWorkflow` (LLM step loop, `LivePublisher` streaming + `live_reset`, HITL `approval`/`question` promises, two-stage Stop, sync/async subagents, lazy Substrate sandbox calls, paired-Machine awakeables, lifecycle hooks) and `CompactWorkflow`.
- Implement `RoutineScheduler` VO + `RoutineRunWorkflow` (cron `Tick` with generation fencing, `RunNow`, 15m deadline via `restate.After`, delivery commit + attachment move, 3-failure auto-pause, startup bootstrap of existing PG `agent_routines`).
- Implement `cmd/guild-worker`.
- **Gate:** Testcontainers always-replay suite (`RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT=0m`) covering: multi-step turns, mid-turn steering (including end-of-turn race), queue/remove/`stop_and_send` idempotency, two-stage Stop preserving partial text, HITL approval/question survival across worker restart, sync & async subagents + cascading cancel, proactive/overflow/manual compaction, lazy sandbox + idle suspension, and scheduled/manual routines + 3-failure auto-pause + generation supersession.

### M3 — `guild-server` Wiring & `pkg/hub` Live Buffer Migration
- Move volatile `liveBuffers` into `pkg/hub` fed by `LivePublisher` + cleared on `guild_thread_committed`/`live_reset`.
- Implement `threads.TurnRuntime` adapter over Restate ingress (`ChatSession` / `TurnWorkflow` / `CompactWorkflow`).
- Wire Profiles CRUD, Headless Run API (`/api/v1/runs*`), Thread Steer/Subagent routes, and Routine CRUD/RunNow HTTP routes to Restate (`RoutineScheduler` VO), retiring `pkg/routines/scheduler.go` polling loop.
- **Gate:** Full `pkg/threads`, `pkg/hub`, `pkg/routines`, and browser E2E suite passing against Restate Testcontainers + `subtest`.

### M4 — Retire Legacy v0.9 Harness & Runtime Code
- Delete `server/cmd/guild-harness-general`, `server/cmd/guild-harness-prime`, `proto/guild/harness/v1`, `server/pkg/harnesspb`, legacy `harnesses/*`, `server/pkg/routines/scheduler.go`, and retired `server/pkg/runtime` orchestration files (`runtime.go`, `subagents.go`, `recovery_hitl.go`).
- Clean up `TODO.md`, `docs/domain/003-execution.md`, `docs/domain/005-live-state.md`, `docs/harnesses.md`, `docs/v0.9/` (mark superseded), and `scripts/coherence/` domain model.
- Update Helm chart (`deploy/kubernetes/guild/`) for Restate Kubernetes Operator resources (`RestateCluster` + `RestateDeployment` for `guild-worker`) + `GUILD_SANDBOX_IMAGE`, and document Restate Operator installation and operation in `docs/deploy-nuances.md` and `deploy/kubernetes/README.md`.
- **Gate:** `./scripts/check.sh`, `node protocol/check.mjs`, `python3 scripts/check-identifiers.py`, `python3 scripts/coherence/check.py check`, Helm lint/template render, and dev-cluster smoke tests.

---

## 10. Locked Decisions

- **No BYO harness images:** Single deployment-level `GUILD_SANDBOX_IMAGE` with no Harnesses UI/configuration in Control Center (zero-migration via existing built-in `general` row).
- **Routines:** Full one-off rewrite onto `RoutineScheduler` VO + `RoutineRunWorkflow` in M2/M3 without deleting old PostgreSQL data (old tables/columns tracked in §11).
- **Zero-migration cutover:** Runs against the existing PostgreSQL schema (`0055_turn_commands.sql` through `0174_*`); all retired schema/wire items tracked in §11 for post-cutover cleanup.
- **Restate on Kubernetes:** Deploy via the **Restate Kubernetes Operator** (`RestateCluster` + `RestateDeployment`), documented in `docs/deploy-nuances.md` and `deploy/kubernetes/README.md`.
- **Live streaming (`LivePublisher`):** Direct internal push from `guild-worker` → `guild-server` `pkg/hub` (~40ms batched, zero Postgres, zero Restate Raft writes), with **automatic `snapshot` emission on stream reconnect** (plus `need_snapshot` fallback) so clients never see tail-only fragments across `guild-server` restarts.

---

## 11. Post-Cutover Cleanup Ledger (Marked for Deletion — Do NOT Drop During Cutover)

Everything below is intentionally left untouched in PostgreSQL / wire contracts during the zero-migration cutover so rollback remains safe. Remove in a dedicated follow-up cleanup PR + migration once the Restate runtime is verified in production.

### PostgreSQL Tables & Triggers Marked for Future Deletion
| Artifact | Defined In | Why Retained Now | Cleanup Action |
| --- | --- | --- | --- |
| `actor_bindings` table + `trg_actor_bindings_revoked_notify` trigger + `guild_notify_actor_binding_revoked()` | `0164`, `0168`, `0169` | Zero-migration cutover; air-gapped sandboxes no longer mint/verify `ActorJWT` for LLM/MCP. | Drop table, trigger, function, and `pkg/gateway` `actor_bindings` lookup / `pkg/substrate/actorjwt.go` (confirm no other caller uses Substrate `ActorJWT`). |
| `harnesses` table + `profiles.harness_id` FK (`NOT NULL REFERENCES harnesses(id)`) | `0164` | Existing `profiles` rows reference the built-in `general` row. | Either migrate sizing columns (`cpu_millicores`, `memory_bytes`, `snapshot_fidelity`, `worker_pool`, `idle_timeout_seconds`) onto `profiles` and drop `harnesses`, OR rename to `sandbox_environments` if custom tool images are kept. |

### PostgreSQL Columns Marked for Future Deletion
| Table | Columns | Defined In | Why Unused After Cutover |
| --- | --- | --- | --- |
| `routine_occurrences` | `claimed_by`, `lease_until`, `execution_deadline_at`, `kagent_task_id` | `0158`, `0170` | Replaced by `RoutineScheduler` VO + `RoutineRunWorkflow` (`restate.After` deadline). |
| `agent_routines` | `kagent_schedule_id`, `retired_native_schedule_id` | `0147` / `0158` | Legacy kagent native schedule refs. |
| `turn_commands` | `last_harness_seq`, `kagent_task_id` | `0146`, `0164` | Replaced by Restate workflow journal (no gRPC `ServerFrame.seq` replay). |
| `chats` | `kagent_agent`, `kagent_session_id` | `0146` | Legacy kagent session bindings. |
| `dispatch_approvals` | `actor_uid` | `0164` | Sandboxes no longer call gateway/internal approval checks directly (verify paired-machine flow doesn't need it). |
| `agent_runs` | Legacy `kagent_*` compatibility columns (if any remain) | `0160`, `0164` | Replaced by `profile_id` + `runtime_run_id`. |

### Wire Protocol & UI Surfaces Marked for Cooldown / Deletion
| Surface | Location | Rule |
| --- | --- | --- |
| Legacy `kagent_*` fields in REST schema | `protocol/rest.schema.json` | Follow `protocol/deprecations.json` cooldown before removal. |
| `harnesses` / `admin_harnesses` WS frames & `/api/v1/org/harnesses` CRUD | `protocol/socket.schema.json`, `packages/wire/`, `controlcenter/src/runtime/HarnessesSection.tsx` | Deprecate via `protocol/deprecations.json` if retiring the Harnesses UI completely (Decision #3). |
| `guild-gateway` `ActorJWT` verifier (`jwks.go`, `actor_jwt_test.go`) | `server/pkg/gateway/` | Remove after confirming no external or legacy Actor caller relies on `ate-idp-server` JWTs. |
| `docs/v0.9/*` & `docs/harnesses.md` | `docs/` | Mark superseded during M4; remove or archive after prod cutover. |
