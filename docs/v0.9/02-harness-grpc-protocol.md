# Guild v0.9 Harness gRPC Protocol Specification

## 1. Overview and Design Goals

In Guild v0.9, `guild-server` communicates directly with workload containers running inside Substrate Actors over a first-class, strongly typed gRPC protocol: **`guild.harness.v1.HarnessService`**.

This replaces the v0.8 kagent A2A v1 transport, ad-hoc `A2A-Extensions` JSON metadata URI keys, and Kubernetes Harness annotations (`guild.dev/thinking`, `guild.dev/compaction-command`, `lifecycle.agent.dev/hooks`) with a single protobuf contract that:

1. **Preserves 100% of Guild v0.8 execution capabilities**: streaming visible text, pre-tool commentary/step separation, streaming model thinking, runtime turn phases, dynamic per-turn system instructions (`{{GUILD_INSTRUCTIONS}}`), last-request context occupancy, cumulative usage telemetry, verified manual compaction, exact-call HITL approvals, interactive `ask_user` prompts, and Actor-authenticated hosted Thread files.
2. **Adds native v0.9 capabilities**: mid-turn steering (`SteerTurn`), Guild-orchestrated thread-scoped subagents (`SpawnSubagentRequest`, `SteerSubagentRequest`, `CancelSubagentRequest`, `SubagentUpdate`), and exact-once cursor-based stream reconnection (`ServerFrame.seq` + `resume_after_seq` / `ResumeStream`).
3. **Eliminates kagent and in-harness lifecycle hooks**: harnesses contain zero kagent SDK code and zero memory/lifecycle hook logic. Guild Runtime executes swappable MCP lifecycle hooks (such as Hindsight recall and retention) at verified turn boundaries and injects recalled context through `StartTurn.turn_instructions`.

---

## 2. Transport, Endpoints, and Operational Contract

Every v0.9 Harness container running inside a Substrate Actor MUST satisfy the following runtime contract:

| Concern | Contract |
| --- | --- |
| **gRPC endpoint** | Serves `guild.harness.v1.HarnessService` over **HTTP/2 cleartext (h2c) on port `80`** (`0.0.0.0:80`). Substrate's `atenet-router` routes `guild-server` traffic to port `80` and wakes suspended Actors transparently. |
| **Readiness probe** | Serves HTTP **`GET /readyz` on port `8081`** (`0.0.0.0:8081`) for Substrate's `wakeup_probe`. Returns `200 OK` with JSON `{"ready": true, "harness_id": "...", "configured": false\|true}` as soon as the `:80` h2c listener is accepting connections. Must return `200` *before* `ConfigureSession` is called so Substrate completes wakeup and allows `guild-server` to send `ConfigureSession`. |
| **Ingress trust** | Only `guild-server` can reach the Actor's `:80` endpoint via Substrate `atenet-router` (authenticated end-to-end with mTLS via Kubernetes `podCertificate` + `ClusterTrustBundle`). Harnesses do not expose public ingress. |
| **Egress identity** | Outbound calls from the Actor to `guild-gateway` (`/v1/*`, `/mcp`) and `guild-server` hosted-files endpoints send the non-secret header `Authorization: actor`. Substrate's egress proxy replaces it with a short-lived ES256 `ActorJWT` minted by `ate-idp-server` and verified directly by `guild-gateway` and `guild-server`. |
| **Durable state** | All session state that must survive Actor suspension and snapshot restore (conversation transcript, compaction summaries, workspace files, turn journal) MUST be written under **`/data`** (e.g., `/data/session.sqlite`, `/data/turns/`, `/data/workspace/`). |
| **Subagent isolation** | In-container background processes and nested in-container subagents are **prohibited**. Actor suspension snapshots `/data` and stops the container once active work settles. Every Harness MUST disable internal background tasks/subagents (e.g., `RLM_MAX_DEPTH=0`, `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`, `CLAUDE_CODE_DISABLE_AUTO_MEMORY=1`) and delegate subagent execution through `SpawnSubagentRequest`. |
| **Trace propagation** | Every gRPC RPC carries W3C `traceparent` and `tracestate` in incoming gRPC metadata. Harnesses MUST extract the incoming span context and propagate it to all outbound HTTP requests (`/v1/*`, `/mcp`, hosted-file fetches/uploads). |
| **Keepalive** | Server configures HTTP/2 gRPC keepalive (`Time: 30s`, `Timeout: 10s`, `PermitWithoutStream: true`) to keep long-running LLM/tool streams alive across `atenet-router`. |

---

## 3. Capability Parity Matrix (v0.8 A2A to v0.9 gRPC)

| Capability | Guild v0.8 (kagent A2A) | Guild v0.9 (`guild.harness.v1`) |
| --- | --- | --- |
| Capability discovery | K8s Harness labels & annotations + A2A AgentCard | `GetCapabilities` RPC (`CapabilitiesResponse`) |
| Session bootstrap | Compiled kagent CRD revision mounted as config file | Idempotent `ConfigureSession` RPC (re-applied on cold start / restore) |
| Visible text streaming | `TaskArtifactUpdateEvent` text parts | `ServerFrame.text_delta` (`TextDelta`) |
| Streaming thinking | `guild.dev/thinking` label + `extensions/thinking/v1` part metadata | `CapabilitiesResponse.supports_thinking` + `ServerFrame.thinking_delta` |
| Pre-tool commentary split | Heuristic separation across artifact updates | Explicit `ServerFrame.step_commit` before each tool round |
| Tool call telemetry | ADK tool parts / A2A artifacts | `ServerFrame.tool_call_started` & `tool_call_completed` |
| Turn phases | `TaskStatusUpdateEvent` metadata `guild.dev/phase` | `ServerFrame.phase_changed` (`TurnPhase` enum) |
| Dynamic per-turn instructions | `extensions/turn-instructions/v1` + `{{GUILD_INSTRUCTIONS}}` | `StartTurn.turn_instructions` + `{{GUILD_INSTRUCTIONS}}` (includes Guild hook memory recall) |
| HITL tool approvals | `kagent.dev/extensions/hitl/v1` task pause | `ServerFrame.approval_request` ↔ `ClientFrame.approval_decision` |
| Interactive `ask_user` | HITL question pause | `ServerFrame.ask_user_request` ↔ `ClientFrame.ask_user_response` |
| Context occupancy | `extensions/context-occupancy/v1` metadata | `ServerFrame.context_occupancy` (`ContextOccupancy`) |
| Usage accounting | `kagent.dev/extensions/usage/v1` metadata | `ServerFrame.usage_report` (`UsageReport`) |
| Manual compaction | `guild.dev/compaction-command` + `extensions/manual-compaction/v1` | `CapabilitiesResponse.supports_compaction` + `ClientFrame.compact_session` → `ServerFrame.compaction_completed` |
| Hosted Thread files | A2A raw media parts + Actor-authenticated URLs | `StartTurn.attachments` (inline or hosted URL) + `ServerFrame.artifact_emitted` |
| Mid-turn steering | *Not supported* | `ClientFrame.steer_turn` (`SteerTurn`) |
| Native subagents | *Not supported* (blocked by container suspension) | `SpawnSubagentRequest` / `SubagentSpawned` / `SubagentUpdate` / `SteerSubagentRequest` / `CancelSubagentRequest` |
| Stream reconnection | A2A task snapshot polling | Monotonic `ServerFrame.seq` + `StartTurn.resume_after_seq` + `ResumeStream` |

---

## 4. Complete Protobuf Specification (`proto/guild/harness/v1/harness.proto`)

Drop this file directly into `proto/guild/harness/v1/harness.proto`:

```protobuf
syntax = "proto3";

package guild.harness.v1;

option go_package = "guild.dev/server/pkg/harnesspb;harnesspb";

import "google/protobuf/timestamp.proto";

// HarnessService is served over HTTP/2 cleartext (h2c) on port 80 inside
// every Substrate Actor managed by Guild Runtime.
service HarnessService {
  // GetCapabilities returns static and runtime capabilities advertised by this
  // harness image. Guild Runtime caches this response on the Harness record and
  // re-verifies it on session bootstrap when image digests change.
  rpc GetCapabilities(GetCapabilitiesRequest) returns (CapabilitiesResponse);

  // ConfigureSession initializes or refreshes the Actor's runtime configuration
  // (system prompt template, model route, gateway endpoints, MCP bindings, and
  // policy hints). MUST be idempotent and MUST preserve persisted /data session
  // state when re-applied after Actor restart, snapshot restore, or profile edit.
  rpc ConfigureSession(ConfigureSessionRequest) returns (ConfigureSessionResponse);

  // RunTurn executes a single Turn over a bidirectional stream.
  // The first ClientFrame MUST be either StartTurn or CompactSession.
  // Reconnecting to an in-flight or recently completed Turn uses StartTurn with
  // the same turn_id and resume_after_seq > 0.
  rpc RunTurn(stream ClientFrame) returns (stream ServerFrame);

  // ResumeStream replays all ServerFrames with seq > after_seq for an active or
  // settled Turn and tails live frames until TurnCompleted. Use this for
  // read-only recovery or inspection when no bidirectional control frames are
  // required; use RunTurn(StartTurn{resume_after_seq}) when full control
  // (approvals, steering, cancellation, subagent updates) is needed.
  rpc ResumeStream(ResumeStreamRequest) returns (stream ServerFrame);
}

// ============================================================================
// 1. Capabilities
// ============================================================================

message GetCapabilitiesRequest {}

message CapabilitiesResponse {
  // Stable harness identifier (e.g., "guild-general", "guild-prime-v2", "claude-code").
  string harness_id = 1;
  // Semantic version or build revision of the harness binary.
  string harness_version = 2;

  // True when the harness streams native model thinking via ThinkingDelta.
  bool supports_thinking = 3;
  // True when the harness executes real, persisted session context compaction.
  bool supports_compaction = 4;
  // Verified headless compaction command shown in Work UI (e.g., "/compact").
  // Empty when supports_compaction is false.
  string compaction_command = 5;
  // True when the harness honors SteerTurn frames mid-turn.
  bool supports_steering = 6;
  // True when the harness pauses on ApprovalRequest and resumes on ApprovalDecision.
  bool supports_approvals = 7;
  // True when the harness pauses on AskUserRequest and resumes on AskUserResponse.
  bool supports_ask_user = 8;
  // True when the harness can emit SpawnSubagentRequest and consume SubagentUpdate.
  bool supports_subagents = 9;

  // Default model context window in tokens reported by the harness if known,
  // or 0 when supplied dynamically by Guild Runtime via ConfigureSession.
  int32 context_window_tokens = 10;

  // Supported gateway LLM protocols (e.g., "openai_chat", "openai_responses",
  // "anthropic_messages").
  repeated string supported_protocols = 11;
}

// ============================================================================
// 2. Session Configuration
// ============================================================================

enum ModelProtocol {
  MODEL_PROTOCOL_UNSPECIFIED = 0;
  MODEL_PROTOCOL_OPENAI_CHAT = 1;
  MODEL_PROTOCOL_OPENAI_RESPONSES = 2;
  MODEL_PROTOCOL_ANTHROPIC_MESSAGES = 3;
}

message McpServerConfig {
  // Stable server name shown in ToolCallStarted.server_name (e.g., "guild-gateway",
  // "guild-thread", "guild-machine", "guild-apps").
  string name = 1;
  // Streamable HTTP MCP endpoint URL reachable via Substrate egress.
  string url = 2;
  // Non-secret headers to include on every MCP request (e.g., "Authorization": "actor").
  map<string, string> headers = 3;
  // Optional list of canonical tool names that MUST trigger ApprovalRequest before
  // invocation even if the upstream server does not gate them.
  repeated string approval_required_tools = 4;
  // Optional client-side allowlist hint (gateway remains the authoritative enforcer).
  repeated string allowed_tools = 5;
}

message SubagentPolicyHint {
  bool enabled = 1;
  // Maximum nesting depth permitted by the Profile (e.g., 2).
  int32 max_depth = 2;
  // Current Actor's depth (0 for top-level Thread, 1 for direct child, etc.).
  int32 current_depth = 3;
  // Maximum concurrent child subagents allowed at once.
  int32 max_concurrent = 4;
  // Profile slugs that this Actor may pass in SpawnSubagentRequest.profile_override.
  repeated string allowed_profiles = 5;
}

message ConfigureSessionRequest {
  // Public Guild runtime session identifier (stored on chats.runtime_session_id).
  string session_id = 1;
  // Owning Thread (chat) UUID.
  string thread_id = 2;
  // Owning Organization UUID.
  string org_id = 3;
  // Profile slug bound to this Actor (for observability and prompt metadata).
  string profile_slug = 4;

  // Base system prompt template. May contain the {{GUILD_INSTRUCTIONS}} placeholder.
  // MUST NOT be mutated across turns.
  string base_system_prompt = 5;

  // Public model alias configured in guild-gateway (e.g., "claude-sonnet-4", "gpt-5").
  string model_route = 6;
  // Base URL for guild-gateway LLM endpoints (e.g., "http://guild-gateway.guild.svc/v1").
  string gateway_base_url = 7;
  // Preferred LLM wire protocol for this model route.
  ModelProtocol model_protocol = 8;

  // Authoritative context window limit from guild-gateway's model_routes.context_window.
  // 0 means unknown (Guild hides the context meter when 0).
  int32 max_context_tokens = 9;

  // MCP servers available to this session (typically guild-gateway /mcp plus
  // optional Guild internal MCPs for thread history, machine tools, or apps).
  repeated McpServerConfig mcp_servers = 10;

  // Base URL for Actor-authenticated Thread file downloads and output uploads
  // (e.g., "http://guild-gateway.guild.svc/internal/hosted-files").
  string hosted_files_base_url = 11;

  // Advisory subagent limits so the harness exposes or hides subagent tools
  // appropriately. Guild Runtime enforces all limits authoritatively.
  SubagentPolicyHint subagent_policy = 12;

  // Non-secret runtime metadata and configuration flags (e.g., timezone, locale).
  map<string, string> metadata = 13;
}

message ConfigureSessionResponse {
  bool ok = 1;
  // True if existing persisted session history was found under /data for session_id.
  bool resumed_existing_state = 2;
  // Effective capabilities after applying session configuration.
  CapabilitiesResponse capabilities = 3;
}

// ============================================================================
// 3. Turn Execution (Client -> Harness)
// ============================================================================

enum AttachmentModality {
  ATTACHMENT_MODALITY_UNSPECIFIED = 0;
  ATTACHMENT_MODALITY_TEXT = 1;
  ATTACHMENT_MODALITY_IMAGE = 2;
  ATTACHMENT_MODALITY_AUDIO = 3;
  ATTACHMENT_MODALITY_PDF = 4;
  ATTACHMENT_MODALITY_BINARY = 5;
}

message Attachment {
  string attachment_id = 1;
  string filename = 2;
  string content_type = 3;
  int64 size_bytes = 4;
  AttachmentModality modality = 5;
  // Optional bounded inline bytes (used for small images or text excerpts).
  bytes inline_data = 6;
  // Actor-authenticated download URL served via guild-gateway / hosted-files.
  // Send Authorization: actor when fetching.
  string download_url = 7;
  // Optional bounded text excerpt pre-extracted by Guild for model context.
  string text_excerpt = 8;
}

message StartTurn {
  // Globally unique idempotency key (= turn_commands.id in Guild Postgres).
  string turn_id = 1;
  // Client/Member message UUID persisted in thread_events.
  string message_id = 2;
  // Member's prompt text.
  string user_text = 3;
  // Attachments supplied on this Turn.
  repeated Attachment attachments = 4;

  // Dynamic per-turn system instructions replacing {{GUILD_INSTRUCTIONS}} for
  // this Turn only. Contains active Skills, OpenUI guidance, paired Project
  // AGENTS.md, and recalled memory blocks from Guild's MCP lifecycle hooks.
  string turn_instructions = 5;

  // When > 0, indicates a reconnect to an already-started turn_id. The harness
  // MUST NOT start a duplicate execution; it replays all ServerFrames with
  // seq > resume_after_seq and then continues streaming live frames.
  uint64 resume_after_seq = 6;

  // True for unattended Routines, async background subagents, and headless
  // client_credentials runs where interactive human approval/questions cannot
  // block indefinitely.
  bool unattended = 7;

  // Upload URL for this Turn's agent-generated output files (Actor-authenticated).
  string upload_url = 8;

  // Additional per-turn non-secret metadata (e.g., project name, routine id).
  map<string, string> metadata = 9;
}

message SteerTurn {
  // Idempotency key for this steering directive.
  string steer_id = 1;
  // Guidance injected at the next safe step boundary.
  string text = 2;
  // Optional attachments accompanying the steer message.
  repeated Attachment attachments = 3;
}

message CancelTurn {
  string reason = 1;
  // Cooperative shutdown budget in milliseconds before Guild Runtime falls back
  // to Substrate Actor termination. Default: 5000.
  int32 grace_period_ms = 2;
}

message ApprovalDecision {
  string approval_id = 1;
  bool approved = 2;
  // Human-readable reason (e.g., static policy denial, judge verdict, or member note).
  string reason = 3;
  // Optional replacement JSON arguments object if the approver edited parameters.
  // Empty string means execute with the original requested arguments unchanged.
  string modified_args_json = 4;
}

message AnswerList {
  repeated string values = 1;
}

message AskUserResponse {
  string question_id = 1;
  // Map of question key/index to selected or entered answer strings.
  map<string, AnswerList> answers = 2;
  // True if the Member dismissed or cancelled the question prompt.
  bool dismissed = 3;
}

message SubagentSpawned {
  // Correlates to SpawnSubagentRequest.request_id.
  string request_id = 1;
  // True if Guild Runtime accepted and scheduled the child subagent.
  bool accepted = 2;
  // Assigned subagent_runs.id when accepted == true.
  string subagent_run_id = 3;
  // Linked child Thread UUID for transcript inspection when accepted == true.
  string child_chat_id = 4;
  // Populated when accepted == false (e.g., max_depth exceeded, profile forbidden).
  string error_message = 5;
}

enum SubagentStatus {
  SUBAGENT_STATUS_UNSPECIFIED = 0;
  SUBAGENT_STATUS_RUNNING = 1;
  SUBAGENT_STATUS_WAITING_APPROVAL = 2;
  SUBAGENT_STATUS_COMPLETED = 3;
  SUBAGENT_STATUS_FAILED = 4;
  SUBAGENT_STATUS_CANCELLED = 5;
  SUBAGENT_STATUS_TIMED_OUT = 6;
}

message SubagentUpdate {
  string subagent_run_id = 1;
  string role = 2;
  SubagentStatus status = 3;
  // True when this update is the final terminal outcome for subagent_run_id.
  bool terminal = 4;
  // Short progress note (non-terminal) or structured summary (terminal).
  string summary = 5;
  // Full final assistant reply text when status == COMPLETED.
  string final_output = 6;
  // Error description when status is FAILED, CANCELLED, or TIMED_OUT.
  string error_message = 7;
  // Output artifacts produced by the child subagent (accessible to the parent Thread).
  repeated ArtifactRef artifacts = 8;
  // Aggregated token usage of the child subagent run.
  UsageReport usage = 9;
}

message CompactSession {
  // Globally unique turn/command idempotency key.
  string turn_id = 1;
  // Optional instruction hint (e.g., focus areas to preserve in summary).
  string instructions = 2;
  // Exact compaction command string when forwarding to a CLI harness (e.g., "/compact").
  string command = 3;
  // When > 0, reconnect and replay compaction frames after this sequence number.
  uint64 resume_after_seq = 4;
}

message ClientFrame {
  oneof frame {
    StartTurn start_turn = 1;
    SteerTurn steer_turn = 2;
    CancelTurn cancel_turn = 3;
    ApprovalDecision approval_decision = 4;
    AskUserResponse ask_user_response = 5;
    SubagentSpawned subagent_spawned = 6;
    SubagentUpdate subagent_update = 7;
    CompactSession compact_session = 8;
  }
}

// ============================================================================
// 4. Turn Execution (Harness -> Client)
// ============================================================================

enum TurnPhase {
  TURN_PHASE_UNSPECIFIED = 0;
  TURN_PHASE_STARTING = 1;
  TURN_PHASE_RECALLING_MEMORY = 2;
  TURN_PHASE_WORKING = 3;
  TURN_PHASE_WAITING_APPROVAL = 4;
  TURN_PHASE_WAITING_USER = 5;
  TURN_PHASE_WAITING_SUBAGENTS = 6;
  TURN_PHASE_COMPACTING = 7;
}

message PhaseChanged {
  TurnPhase phase = 1;
  // Optional human-readable status detail for UI display.
  string detail = 2;
}

message TextDelta {
  // Stable part identifier within the current Turn (resets or increments after StepCommit).
  string part_id = 1;
  string delta = 2;
}

message ThinkingDelta {
  string part_id = 1;
  string delta = 2;
}

// StepCommit closes the current pre-tool commentary/thinking step so Guild
// Runtime persists it as a collapsible work-step assistant_message event before
// tool calls execute, keeping only post-tool text as the final visible answer.
message StepCommit {
  string step_id = 1;
  // Optional reason: "before_tools", "after_steer", "checkpoint".
  string reason = 2;
}

message ToolCallStarted {
  string call_id = 1;
  string tool_name = 2;
  string server_name = 3;
  // Canonical JSON arguments string.
  string arguments_json = 4;
}

message ArtifactRef {
  string artifact_id = 1;
  string filename = 2;
  string content_type = 3;
  int64 size_bytes = 4;
  // Hosted file / attachment ID returned by Guild's upload endpoint, if staged.
  string attachment_id = 5;
  string download_url = 6;
}

message ToolCallCompleted {
  string call_id = 1;
  bool is_error = 2;
  // Bounded human/model-readable summary of the tool result.
  string result_summary = 3;
  repeated ArtifactRef artifacts = 4;
  int64 duration_ms = 5;
}

message ApprovalRequest {
  string approval_id = 1;
  string call_id = 2;
  string tool_name = 3;
  string server_name = 4;
  // Exact canonical JSON arguments that will be dispatched if approved.
  string arguments_json = 5;
  // Why approval is requested (e.g., "write_tool", "shell_exec", "always_ask").
  string reason = 6;
}

message QuestionOption {
  string label = 1;
  string description = 2;
}

message QuestionItem {
  // Key returned in AskUserResponse.answers.
  string key = 1;
  string header = 2;
  string prompt = 3;
  bool multi_select = 4;
  repeated QuestionOption options = 5;
}

message AskUserRequest {
  string question_id = 1;
  repeated QuestionItem questions = 2;
}

enum SubagentMode {
  SUBAGENT_MODE_UNSPECIFIED = 0;
  // Parent harness blocks waiting for SubagentUpdate(terminal=true).
  SUBAGENT_MODE_SYNC = 1;
  // Parent harness continues immediately; updates arrive asynchronously.
  SUBAGENT_MODE_ASYNC = 2;
}

message SpawnSubagentRequest {
  // Harness-generated idempotency key unique within this Turn.
  string request_id = 1;
  // Short descriptive role shown in the Work subagent tree (e.g., "Codebase Researcher").
  string role = 2;
  // Task prompt for the child subagent's initial Turn.
  string prompt = 3;
  SubagentMode mode = 4;
  // Optional Profile slug override (must be permitted by parent subagent_policy).
  string profile_override = 5;
  // Optional model alias override (must exist in guild-gateway).
  string model_override = 6;
  // Optional tool allowlist narrowing (strictly intersected with parent policy).
  repeated string tool_allowlist = 7;
  // Optional execution timeout in seconds (capped by Profile policy).
  int32 timeout_seconds = 8;
}

message SteerSubagentRequest {
  string subagent_run_id = 1;
  string steer_id = 2;
  string text = 3;
}

message CancelSubagentRequest {
  string subagent_run_id = 1;
  string reason = 2;
}

// ContextOccupancy reports the LAST completed LLM request's context occupancy
// (never cumulative turn totals).
message ContextOccupancy {
  // Public session_id from ConfigureSessionRequest.
  string session_id = 1;
  // Last LLM request input_tokens + output_tokens (including reasoning output).
  int32 occupied_tokens = 2;
  // Active model context window limit (> 0 to display the meter).
  int32 context_limit = 3;
  string model = 4;
}

// UsageReport carries per-LLM-call or turn-delta token usage for usage_events.
message UsageReport {
  int64 input_tokens = 1;
  int64 output_tokens = 2;
  int64 cached_tokens = 3;
  int64 reasoning_tokens = 4;
  string model = 5;
  // Optional estimated cost in micro-USD (1 USD = 1_000_000 micros).
  int64 cost_micros = 6;
}

message ArtifactEmitted {
  ArtifactRef artifact = 1;
}

message CompactionCompleted {
  // True ONLY after context compaction actually succeeded and persisted under /data.
  bool compacted = 1;
  string summary = 2;
  int32 tokens_before = 3;
  int32 tokens_after = 4;
  // Populated when compacted == false (e.g., "no conversation history to compact").
  string reason = 5;
}

enum TurnStatus {
  TURN_STATUS_UNSPECIFIED = 0;
  TURN_STATUS_COMPLETED = 1;
  TURN_STATUS_CANCELLED = 2;
  TURN_STATUS_FAILED = 3;
}

message TurnCompleted {
  TurnStatus status = 1;
  // Final visible assistant text (post-last-StepCommit).
  string final_text = 2;
  // Machine-readable error code when status == FAILED (e.g., "model_error", "context_exceeded").
  string error_code = 3;
  string error_message = 4;
}

message ServerFrame {
  // Strictly monotonic per-turn sequence number starting at 1.
  // Used for exact-once deduplication and cursor-based replay on reconnect.
  uint64 seq = 1;
  string turn_id = 2;
  google.protobuf.Timestamp emitted_at = 3;

  oneof event {
    PhaseChanged phase_changed = 10;
    TextDelta text_delta = 11;
    ThinkingDelta thinking_delta = 12;
    StepCommit step_commit = 13;
    ToolCallStarted tool_call_started = 14;
    ToolCallCompleted tool_call_completed = 15;
    ApprovalRequest approval_request = 16;
    AskUserRequest ask_user_request = 17;
    SpawnSubagentRequest spawn_subagent_request = 18;
    SteerSubagentRequest steer_subagent_request = 19;
    CancelSubagentRequest cancel_subagent_request = 20;
    ContextOccupancy context_occupancy = 21;
    UsageReport usage_report = 22;
    ArtifactEmitted artifact_emitted = 23;
    CompactionCompleted compaction_completed = 24;
    TurnCompleted turn_completed = 25;
  }
}

// ============================================================================
// 5. Read-Only Stream Recovery
// ============================================================================

message ResumeStreamRequest {
  string session_id = 1;
  string turn_id = 2;
  // Replay every ServerFrame with seq > after_seq. Pass 0 to replay from start.
  uint64 after_seq = 3;
}
```

---

## 5. Protocol Semantics, Reconnection, and Edge Cases

### 5.1 Session Bootstrap and Cold-Restore (`ConfigureSession`)

1. Whenever `guild-server` connects to a newly created Substrate Actor, or receives gRPC status `FAILED_PRECONDITION` with detail `session_not_configured` (which happens after an Actor wakes from a Substrate snapshot or container restart), `guild-server` invokes `ConfigureSession` before calling `RunTurn`.
2. `ConfigureSession` MUST be strictly **idempotent**:
   - Calling it on an already-configured Actor with updated `model_route`, `mcp_servers`, or `base_system_prompt` updates live bindings for subsequent turns without disturbing `/data` history.
   - Calling it after a cold restore reloads persisted conversation state from `/data` for `session_id` and returns `resumed_existing_state: true`.
   - If the Actor's `/data` directory is empty for an existing Thread that already has `thread_events`, Guild Runtime detects `resumed_existing_state: false` on a non-empty Thread and persists the one-time `"Session was restored from transcript"` event (per ADR 0004), exposing `thread_history` / `thread_search` MCP tools so the agent can inspect prior messages on demand.

### 5.2 Exact-Once Sequencing and Stream Reconnection

Network drops between `guild-server` and Substrate Actors occur routinely during `guild-server` rolling deployments, leader failovers, or `atenet-router` idle connection recycling. The protocol guarantees **zero lost events and zero duplicate executions**:

1. **Per-Turn Sequence Journal**:
   - Every `ServerFrame` emitted during a Turn receives a strictly monotonic `uint64 seq` starting at `1`.
   - The Harness appends every frame (or coalesced text/thinking delta segments plus every structural event) to a durable per-turn journal under `/data/turns/<turn_id>.log` (retaining at least the last 32 turns on disk) before sending on the gRPC stream.
   - `guild-server` persists its durable watermark in `turn_commands.last_harness_seq` alongside every committed `thread_events` row (and retains live delta watermarks in memory for active streaming).
2. **Never Cancel on Stream EOF**:
   - When the `RunTurn` gRPC stream drops with `EOF`, `Unavailable`, or `Canceled` from transport teardown, the Harness **MUST continue executing the Turn** and buffering `ServerFrame`s into its turn journal.
   - Only an explicit `ClientFrame.cancel_turn` stops execution.
3. **Bidirectional Reattachment (`RunTurn` + `resume_after_seq`)**:
   - `guild-server` reconnects with exponential backoff (`100ms → 2s`), re-applies `ConfigureSession` if needed, opens `RunTurn`, and sends `StartTurn{turn_id: <same>, resume_after_seq: <last_seq>}` (or `CompactSession{turn_id: <same>, resume_after_seq: <last_seq>}`).
   - Because `turn_id` already exists in the Harness's turn registry, the Harness **never starts a second execution**. Instead it:
     1. Replays all journaled `ServerFrame`s with `seq > resume_after_seq` in order.
     2. Re-emits any currently unresolved `ApprovalRequest` or `AskUserRequest` if its `seq > resume_after_seq` (or waits for the matching `ApprovalDecision` / `AskUserResponse` if `guild-server` already received the request before disconnecting).
     3. Attaches the new `RunTurn` stream as the active control channel for subsequent live frames, `SteerTurn`, `CancelTurn`, `ApprovalDecision`, `AskUserResponse`, and `SubagentUpdate`.
   - If the Turn already emitted `TurnCompleted`, the Harness replays frames with `seq > resume_after_seq` (ensuring `TurnCompleted` is delivered) and closes the stream with `OK`.
4. **Read-Only Recovery (`ResumeStream`)**:
   - Used by recovery sweepers after a `guild-server` crash to check whether a lingering `running` `turn_commands` row already settled while the server was down, without attaching a write/control stream. If the Turn is still running and needs interactive control, the sweeper upgrades to `RunTurn` with `resume_after_seq`.

```mermaid
sequenceDiagram
    participant GS as guild-server (Runtime)
    participant Router as Substrate atenet-router
    participant H as Harness (:80 h2c)

    GS->>Router: ConfigureSession(session_id, model_route, mcp_servers)
    Router->>H: ConfigureSession
    H-->>GS: ConfigureSessionResponse(ok=true)

    GS->>H: RunTurn -> StartTurn(turn_id="T1", resume_after_seq=0)
    H-->>GS: ServerFrame(seq=1, PhaseChanged(WORKING))
    H-->>GS: ServerFrame(seq=2, TextDelta("Checking..."))
    H-->>GS: ServerFrame(seq=3, StepCommit)
    H-->>GS: ServerFrame(seq=4, ToolCallStarted("c1"))
    Note over GS,Router: guild-server pod restarts / stream drops
    Note over H: Harness keeps running tool c1, journals seq=5,6,7

    GS->>H: RunTurn -> StartTurn(turn_id="T1", resume_after_seq=4)
    H-->>GS: ServerFrame(seq=5, ToolCallCompleted("c1"))
    H-->>GS: ServerFrame(seq=6, TextDelta("Done!"))
    H-->>GS: ServerFrame(seq=7, TurnCompleted(COMPLETED))
```

### 5.3 Dynamic Per-Turn Instructions (`{{GUILD_INSTRUCTIONS}}`)

- `StartTurn.turn_instructions` is scoped strictly to the single Turn. Harnesses MUST NEVER overwrite the stored `base_system_prompt` or leak instructions across concurrent or subsequent Turns.
- When `base_system_prompt` contains `{{GUILD_INSTRUCTIONS}}`, replace every occurrence with `turn_instructions`. When `turn_instructions` is empty, replace the placeholder with `""` and collapse redundant blank lines so the literal placeholder never reaches the model.
- When `base_system_prompt` does not contain `{{GUILD_INSTRUCTIONS}}` and `turn_instructions` is non-empty, append `turn_instructions` to the system prompt for that Turn only. Never inject dynamic instructions as a user message.
- Guild Runtime uses `turn_instructions` to deliver:
  - Active automatic Skills for the Turn.
  - OpenUI generation instructions (when Apps/OpenUI is enabled).
  - Bound paired-Machine Project `AGENTS.md` instructions.
  - Recalled memory context returned by Guild's `on_session_start` / `before_turn` MCP lifecycle hooks (clearly framed in quoted private/published sections).

### 5.4 Pre-Tool Commentary and Thinking Projection

- When the model streams commentary text or thinking prior to invoking a tool round, the Harness streams `TextDelta` / `ThinkingDelta` and emits `StepCommit` immediately before emitting the round's `ToolCallStarted` frame(s).
- Guild Runtime commits the accumulated pre-tool text and thinking as a collapsible work-step `assistant_message` in `thread_events` and clears the live visible answer buffer. Text streamed after the final tool round (with no subsequent `StepCommit`) becomes the final visible answer outside the collapsed work summary.
- When `CapabilitiesResponse.supports_thinking == false`, Guild Runtime suppresses thinking UI projection; reasoning token counts still flow via `UsageReport.reasoning_tokens`.
- Harnesses MUST strip provider-incompatible assistant thinking blocks when replaying prior turns to upstream LLM APIs that reject reasoning payloads in message history.

### 5.5 HITL Approvals, `AskUser`, Steering, and Cancellation

- **Approvals**: On any tool marked in `McpServerConfig.approval_required_tools`, or any tool call where `guild-gateway` signals an approval gate, the Harness emits `PhaseChanged(WAITING_APPROVAL)` followed by `ApprovalRequest` and pauses that tool invocation until `ApprovalDecision` arrives.
  - Guild Runtime runs static `ExecPolicy` forbids first, then the `approve_for_me` model judge (reusing `approvals.go`), then surfaces an interactive card to the Member (or auto-denies in unattended mode).
  - If `ApprovalDecision.approved == false`, the Harness returns a structured tool-denied result to the model (`ToolCallCompleted{is_error: true}`) with `reason` so the model can adjust its plan.
  - If `ApprovalDecision.modified_args_json` is non-empty, the Harness dispatches the tool with those exact modified arguments (or fails the tool call if argument modification is unsupported).
- **`AskUser`**: The Harness emits `PhaseChanged(WAITING_USER)` + `AskUserRequest` and blocks until `AskUserResponse` arrives, returning the Member's structured answers (or dismissal notice) as the tool result.
- **Steering (`SteerTurn`)**: When `supports_steering == true`, receiving `SteerTurn` queues the directive and injects it into the model conversation at the next safe step boundary (after the active LLM response or in-flight tool batch completes), emitting `StepCommit(reason="after_steer")` and `PhaseChanged(WORKING)`.
- **Cooperative Cancellation (`CancelTurn`)**: On receiving `CancelTurn`, the Harness immediately cancels active LLM HTTP requests, aborts in-flight tool calls, emits `CancelSubagentRequest` for any active child subagents (Guild Runtime also cascades unconditionally), flushes completed tool results, and emits `TurnCompleted{status: CANCELLED}` within `grace_period_ms` (default 5,000 ms). If the deadline expires without `TurnCompleted`, Guild Runtime invokes Substrate Actor termination and settles the Turn as `CANCELLED`.

### 5.6 Manual Compaction and Context Occupancy

- **Manual Compaction**: Guild exposes `/compact` and the Work UI compaction button only when `CapabilitiesResponse.supports_compaction == true`. Guild sends `ClientFrame.compact_session` (as the opening frame of a `RunTurn` stream). The Harness emits `PhaseChanged(COMPACTING)`, performs real compaction persisted under `/data`, emits an updated `ContextOccupancy`, emits `CompactionCompleted`, and finishes with `TurnCompleted`. Guild records a durable Thread compaction event **only** when `CompactionCompleted.compacted == true`.
- **Context Occupancy**: Emitted after every completed LLM call and after compaction. `occupied_tokens` is always the **last single LLM request's** `input_tokens + output_tokens` (including reasoning output tokens when reported separately)—never cumulative turn totals. Guild displays the context meter only when `occupied_tokens >= 0 && context_limit > 0`.

---

## 6. Reference and Ecosystem Harnesses

| Harness | Milestone | Implementation | Thinking | Compaction | Steering | Approvals & `ask_user` | Subagents |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **Primary General (`harnesses/general`)** | M1 (M3 build) | Native Go binary on `guild.harness.v1` | Yes | Yes (`/compact`) | Yes | Yes | Yes |
| **Prime v2 (`harnesses/prime-v2`)** | M1 (M3 build) | Thin Go gRPC shim over `prime-agent` | No* | Yes (`/compact`) | Partial** | Yes | Yes |
| **Claude Code (`harnesses/claude-code`)** | M2 (M6 build) | Go gRPC wrapper over headless `claude` | Yes | Yes (`/compact`) | Yes | Yes | Yes |
| **Codex (`harnesses/codex`)** | M2 (M6 build) | Go gRPC wrapper over headless `codex` | Yes | Yes (`/compact`) | Yes | Yes | Yes |

\* `prime-agent` v0.10.x does not emit thinking tokens over its local stream; `supports_thinking` flips to `true` once upstream exposes reasoning deltas.  
\** Prime v2 queues `SteerTurn` for injection on the next step boundary via its loopback prompt controller where supported, or advertises `supports_steering: false` until verified.

### 6.1 Primary General Harness (`harnesses/general`)

The Primary General Harness is Guild's default, zero-kagent, native runtime written in Go for minimal cold-start latency (<150 ms) and tiny container footprint:

- **Direct `guild-gateway` LLM client**: Native adapters for `MODEL_PROTOCOL_OPENAI_CHAT` (`/v1/chat/completions`), `MODEL_PROTOCOL_OPENAI_RESPONSES` (`/v1/responses`), and `MODEL_PROTOCOL_ANTHROPIC_MESSAGES` (`/v1/messages`), extracting streaming text deltas, native reasoning/thinking deltas, exact per-request `ContextOccupancy`, and `UsageReport`.
- **Direct Streamable HTTP MCP client**: Connects to every server listed in `ConfigureSessionRequest.mcp_servers` (including `guild-gateway`'s `/mcp`, plus Guild's `thread_history`/`thread_search`, Machine MCP, and App tools), sending `Authorization: actor` and propagating W3C `traceparent`.
- **Session persistence under `/data`**: SQLite WAL store at `/data/session.sqlite` storing message history, compacted summary checkpoints, and `/data/turns/<turn_id>.log` frame journals for exact-once `seq` replay across restarts and Substrate snapshots.
- **Built-in Harness tools**:
  - `ask_user` → emits `AskUserRequest` and blocks for `AskUserResponse`.
  - `spawn_subagent`, `steer_subagent`, `cancel_subagent` → exposed whenever `SubagentPolicyHint.enabled && current_depth < max_depth`, translating directly to `SpawnSubagentRequest` / `SteerSubagentRequest` / `CancelSubagentRequest` and returning `SubagentSpawned` / `SubagentUpdate` payloads to the model.
  - Local sandbox tools (scoped under `/data/workspace`, obeying `approval_required_tools` for writes/commands) and hosted-file download/upload helpers using `Authorization: actor`.
- **Verified manual compaction**: Summarizes active message history via a dedicated call to `guild-gateway`'s configured `model_route`, persists a compaction boundary row in `/data/session.sqlite`, recalculates `ContextOccupancy`, and emits `CompactionCompleted{compacted: true}`.

### 6.2 Prime v2 Harness (`harnesses/prime-v2`)

A slim Go gRPC shim wrapping `prime-agent` with **zero kagent imports** (deleting all `github.com/kagent-dev/kagent/*`, A2A server/client code, and `lifecycle.go` from the v0.8 shim):

- Serves `guild.harness.v1.HarnessService` on `:80` h2c and `/readyz` on `:8081`.
- Supervises `prime-agent` on localhost with strict stateless/containment environment variables:
  - `RLM_GLOBAL_HARNESS_STATE_DIR=/dev/null` (prevents cross-session global state leakage)
  - `RLM_MAX_DEPTH=0` (disables in-container nested subagents; subagent tools route through Guild's `SpawnSubagentRequest`)
- Reuses the proven loopback model-proxy patterns from `harnesses/prime/shim/model_context.go` and `harnesses/prime/shim/model_trace.go`:
  - Rewrites system messages in outbound OpenAI Chat Completions, OpenAI Responses, and Anthropic Messages bodies to apply per-turn `{{GUILD_INSTRUCTIONS}}` substitution without touching user messages.
  - Parses streaming and non-streaming usage chunks to emit authoritative last-request `ContextOccupancy` and cumulative `UsageReport`.
  - Records OTel `gen_ai` spans linked to incoming gRPC `traceparent`.
- Forwards `CompactSession` (`/compact`) unchanged to `prime-agent` and emits `CompactionCompleted{compacted: true}` only upon explicit compaction confirmation.

### 6.3 Claude Code and Codex Harnesses (Milestone 2 / M6)

Both ecosystem harnesses plug into the exact same `HarnessService` contract on `:80` h2c via a thin Go gRPC adapter:

- Mandatory environment isolation:
  - `CLAUDE_CODE_DISABLE_AUTO_MEMORY=1` (memory is owned by Guild's swappable MCP lifecycle hooks, never local filesystem memory)
  - `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1` (prevents orphaned background processes across Substrate suspension)
  - Session state directories (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, workspace) symlinked/pinned under `/data` so Substrate snapshots preserve active session transcripts.
- All LLM traffic points to `guild-gateway` (`/v1`), and all MCP tools point to `guild-gateway` (`/mcp`) with `Authorization: actor`, so Keycloak RBAC, per-user OAuth, spend limits, audit logging, and approval policies apply identically across every Harness.
