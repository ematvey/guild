# Guild v0.9 Implementation Plan and Cutover Checklist

## 1. Execution Strategy and Parallelization Map

Guild v0.9 replaces kagent (~18.9k LOC in `server/pkg/kagent`), `actor-identity-resolver`, and `AgentGateway` with direct Substrate Actor management, the typed `guild.harness.v1` gRPC protocol, direct ES256 `ActorJWT` verification in `guild-gateway`, Postgres-backed stateless Profiles, swappable MCP Lifecycle Hooks, and Thread-scoped Native Subagents.

The work is structured into **7 sequential/parallel milestones (M0–M6)** designed for parallel execution by independent contributors or coding agents:

```mermaid
flowchart LR
    M0["M0: Proto & Substrate SDK"]
    M1["M1: Gateway ActorJWT & Bots"]
    M2["M2: Guild Runtime, Profiles & Hooks"]
    M3["M3: General & Prime v2 Harnesses"]
    M4["M4: Subagents & Headless API"]
    M5["M5: Live Cluster Cutover"]
    M6["M6: Claude Code & Codex Harnesses"]

    M0 --> M1
    M0 --> M2
    M0 --> M3
    M1 --> M4
    M2 --> M4
    M3 --> M4
    M4 --> M5
    M3 --> M6
    M5 --> M6
```

### Shared Verification Discipline

Every milestone MUST satisfy the following gates before merging into `v0.9`:

1. **Repo verification gate**: `./scripts/check.sh` passes cleanly (Go build/unit/race tests, linter, frontend typecheck/build, and `python3 scripts/check-identifiers.py`).
2. **Cluster-free integration testing**: M0 ships an in-process mock Substrate + mock `HarnessService` gRPC server (`server/pkg/substrate/subtest`) so M1–M4 exercise full streaming, reconnects, approvals, compaction, hooks, and subagents in `go test -race` without needing Kubernetes.
3. **Browser E2E verification**: UI-touching milestones (M2, M4) run `./scripts/e2e-browser.sh` in Chromium against the mock Substrate backend.
4. **Live cluster smoke verification**: M5 runs the full end-to-end smoke matrix on the target Kubernetes deployment stack before removing legacy `kagent` and `AgentGateway` workloads.

---

## 2. Milestones

### Milestone 0 — Protobuf Contract and Substrate Client SDK

**Parallelizable?** Prerequisite foundation (single fast track; unlocks M1, M2, and M3 immediately).

**Deliverables:**
- `proto/guild/harness/v1/harness.proto`: Exact protobuf IDL from [02-harness-grpc-protocol.md](02-harness-grpc-protocol.md).
- `scripts/gen-proto.sh` (or `buf.yaml` + `buf.gen.yaml`): Deterministic code generation producing:
  - Go gRPC/protobuf stubs in `server/pkg/harnesspb/`
  - Python gRPC/protobuf stubs in `harnesses/py-sdk/guild_harness_pb/`
- `server/pkg/substrate/`:
  - `client.go`: Substrate API client managing `Actor` create/get/delete/list and querying `WorkerPool` / `EgressPolicy` metadata.
  - `dialer.go`: gRPC h2c dialer routing through Substrate `atenet-router`, supporting Kubernetes `podCertificate` + `ClusterTrustBundle` mTLS rotation, HTTP/2 keepalive (`30s` / `10s`), and W3C `traceparent` metadata propagation.
  - `subtest/mock.go`: In-memory mock Substrate controller + programmable mock `HarnessService` server supporting scripted deltas, thinking, approvals, `ask_user`, subagent spawn requests, compaction, simulated mid-stream drops, and `resume_after_seq` replay.
- `server/pkg/harnesspb/conformance/`: Reusable Go conformance test suite verifying any `HarnessService` implementation against the protocol spec.

**Acceptance Criteria:**
- `scripts/gen-proto.sh` is deterministic (`git diff` clean on re-run).
- `subtest` exercises all 4 RPCs (`GetCapabilities`, `ConfigureSession`, `RunTurn`, `ResumeStream`) over real loopback h2c gRPC connections.
- Simulated stream drop mid-turn reconnects via `StartTurn(resume_after_seq)` with zero missed or duplicate `ServerFrame`s.

**Test Gate:**
- `go test -race ./server/pkg/harnesspb/... ./server/pkg/substrate/...`
- `./scripts/check.sh`

---

### Milestone 1 — `guild-gateway` Direct `ActorJWT` Verification and Autonomous Workloads

**Parallelizable?** Runs in parallel with M2 and M3 after M0.

**Deliverables:**
- `server/pkg/gateway/actor_jwt.go`:
  - Direct ES256 JWKS verifier fetching `ate-idp-server` signing keys (`ATE_IDP_JWKS_URL`, with automatic unknown-`kid` refresh).
  - Strict claim checks: `alg == "ES256"`, `iss` matches configured Substrate IDP issuer, `aud` matches `guild-gateway`'s expected audience, `sub` carries the required `actor/` prefix (`actor/<actor_id>`), valid `exp`/`nbf`.
  - Authoritative Postgres lookup against `actor_bindings` (`WHERE actor_id = $1 AND revoked_at IS NULL`) to resolve `CallerIdentity` (`OrgID`, `UserID`, `Email`, `Role`, `Teams`, `Roles`, `IsBot`) and optional narrowed `tool_allowlist`.
  - Updates `actor_bindings.last_seen_at` asynchronously (throttled).
- `server/pkg/gateway/mcp_router.go` & `server/pkg/gateway/policy.go`:
  - Intersect `actor_bindings.tool_allowlist` (when non-null) with the caller's resolved tools so narrowed subagents can never invoke tools outside their grant.
  - Enforce `CallerIdentity.IsBot` rules for Keycloak `client_credentials` JWTs on `/mcp`, `/mcp/{slug}`, and `/v1/*`:
    - Deny all `MemberAuth` personal connections.
    - Permit `SharedConnectionRow` tiers ONLY when `allow_autonomous == true` AND Keycloak roles match `EffectiveSharedRoles` (or `audience_mode == "org"`).
  - Replace `/internal/actor-mcp` legacy `ActorResolver` callback with direct `ActorJWT` verification on standard `/mcp` and `/v1/*` routes (so Actors call the exact same endpoints as direct clients).
- `server/pkg/threads/attachments.go`:
  - Update hosted-file download/upload `ActorAuthenticator` to use the same direct ES256 `ActorJWT` verifier + `actor_bindings` lookup (eliminating any calls to `actor-identity-resolver`).

**Acceptance Criteria:**
- Valid ES256 `ActorJWT` with active `actor_bindings` resolves the originating human or bot principal and enforces their exact Keycloak RBAC + personal OAuth connections.
- Invalid signature, wrong `aud`, missing `actor/` `sub` prefix, expired token, or revoked `actor_bindings` (`revoked_at IS NOT NULL`) is rejected with `401 Unauthorized`.
- Subagent `actor_bindings` with `tool_allowlist = ["github.get_issue"]` blocks `github.create_issue` with `403 Forbidden` even when the parent Member has write access.
- Keycloak `client_credentials` JWT (`IsBot == true`) succeeds on `allow_autonomous = true` connections with matching role and fails on `allow_autonomous = false` or `MemberAuth` connections.

**Test Gate:**
- `go test -race ./server/pkg/gateway/... ./server/pkg/threads/...`
- `./scripts/check.sh`

---

### Milestone 2 — Guild Runtime (`server/pkg/runtime`), Migration `0164`, Stateless Profiles, Lifecycle Hooks, and Deleting `server/pkg/kagent`

**Parallelizable?** Runs in parallel with M1 and M3 after M0.

**Deliverables:**
- **Migration `0164`**:
  - `server/migrations/0164_v09_substrate_runtime.sql` (exact DDL from [03-subagents-profiles-hooks.md](03-subagents-profiles-hooks.md#5-database-migration-servermigrations0164_v09_substrate_runtimesql)) registered in `server/migrations/embed.go`.
- **Stateless Profiles & Harnesses CRUD**:
  - `server/pkg/runtime/profiles_store.go` & `profiles_http.go`: CRUD for `harnesses` (validating `@sha256:` digest pin) and `profiles` (enforcing single `is_default_thread` / `is_default_routine` per org), plus Member `GET /api/v1/profiles`.
- **Core `TurnRuntime` (`server/pkg/runtime/`)**:
  - `runtime.go`: Implements `threads.TurnRuntime` (`Submit`, `Stop`, `StopAndSend`, `RecordApproval`, `ResolveApproval`, `AnswerQuestion`, `Compact`, `CompactionStatus`, `CompactionAvailable`, `SyncTitle`, `LiveBuffers`).
  - `actor_manager.go`: Thread-to-Actor binding (`thr-<uuid>`), `actor_bindings` lifecycle, cold-start/restore `ConfigureSession` orchestration, and `"Session was restored from transcript"` event emission when a replacement Actor is provisioned for a non-empty Thread.
  - `turn_stream.go`: Bidirectional `RunTurn` loop projecting `PhaseChanged`, `TextDelta`, `ThinkingDelta`, `StepCommit` (pre-tool commentary separation), `ToolCallStarted`/`Completed`, `ContextOccupancy`, `UsageReport` (to `usage_events`), `ArtifactEmitted`, `CompactionCompleted`, and `TurnCompleted` into `thread_events` and Guild Hub WebSocket frames; durable `last_harness_seq` checkpointing and automatic reconnect via `StartTurn.resume_after_seq` / `ResumeStream`.
  - `approvals.go`: Migrated from `server/pkg/kagent/approvals.go` — evaluates static `ExecPolicy` forbids, `approve_for_me` model judge, interactive Member cards, and unattended auto-deny, writing to `dispatch_approvals`.
  - `title.go`: Migrated from `server/pkg/kagent/title.go` — generates Thread titles via `guild-gateway` model alias.
  - `hooks.go`: Generic MCP Lifecycle Hook runner executing `on_session_start`, `before_turn`, `after_turn` (with durable retry & deterministic `turn:<turn_id>` document ID), `on_subagent_complete`, and `on_session_end`, supporting `timeout_ms`, `fail_open`, and templated `principal_headers` + `arguments_template` (Hindsight works out of the box with zero custom Guild or Harness code).
- **Routines Update**:
  - `server/pkg/routines/`: Target `profile_id` and `runtime_turn_id` instead of `kagent_agent` / `kagent_task_id`.
- **Control Center & Work UI (`web/`)**:
  - Control Center **Harnesses** tab (image digest, worker pool, resource limits, snapshot fidelity, capability probe).
  - Control Center **Profiles** tab (harness, `guild-gateway` model route, system prompt, MCP policy, egress profile, lifecycle hooks JSON/form editor, subagent policy, work/routine defaults).
  - Work Thread Profile selector replacing legacy kagent Agent picker.
- **Complete Removal of kagent**:
  - Delete `server/pkg/kagent/` (8 files, ~18,876 LOC), remove `KAGENT_*` config variables from `server/pkg/config/`, remove kagent wiring from `server/cmd/guild-server/`.

**Acceptance Criteria:**
- Zero references to `server/pkg/kagent` or kagent Go modules remain in `server/`.
- All existing Thread capabilities pass against the mock Substrate/Harness server: streaming text & thinking, pre-tool commentary separation, `{{GUILD_INSTRUCTIONS}}` substitution (including Skills, OpenUI, Project `AGENTS.md`, and Hindsight recalled memory), HITL approval allow/deny/judge/unattended, `ask_user`, verified manual compaction (confirmed vs rejected), context occupancy meter, mid-turn reconnect with zero duplicate events, and `after_turn` hook retention only after commit.
- Control Center creates/edits Harnesses and Profiles and reflects them immediately in Work.

**Test Gate:**
- `go test -race ./server/pkg/runtime/... ./server/pkg/threads/... ./server/pkg/routines/...`
- `./scripts/check.sh`
- `./scripts/e2e-browser.sh` (Chromium E2E covering Profile selection, streaming Turn, approval card, compaction, and Control Center Profile/Harness CRUD)

---

### Milestone 3 — Reference Harnesses (`harnesses/general` and `harnesses/prime-v2`)

**Parallelizable?** Runs in parallel with M1 and M2 after M0.

**Deliverables:**
- **Primary General Harness (`harnesses/general/`)**:
  - Native Go binary implementing `guild.harness.v1.HarnessService` on `:80` h2c and `GET /readyz` on `:8081`.
  - LLM client adapters for OpenAI Chat Completions, OpenAI Responses, and Anthropic Messages via `guild-gateway` `/v1/*` with `Authorization: actor`.
  - Streamable HTTP MCP client connecting to `ConfigureSessionRequest.mcp_servers`.
  - SQLite WAL session persistence under `/data/session.sqlite` and turn replay journal under `/data/turns/`.
  - Full support for `ThinkingDelta`, `StepCommit`, `ApprovalRequest`/`ApprovalDecision` (including `modified_args_json`), `AskUserRequest`/`AskUserResponse`, `SteerTurn`, verified `CompactSession`, `ContextOccupancy`, `UsageReport`, hosted-file fetch/upload, and native subagent tools (`spawn_subagent`, `steer_subagent`, `cancel_subagent`).
  - Multi-arch `Dockerfile` (distroless/minimal non-root image) + build script outputting digest-pinned image reference.
- **Prime v2 Harness (`harnesses/prime-v2/`)**:
  - Clean Go gRPC shim wrapping `prime-agent` with **zero kagent imports** (reusing loopback `model_context.go` and `model_trace.go` proxy patterns for per-turn `{{GUILD_INSTRUCTIONS}}`, last-request `ContextOccupancy`, `UsageReport`, and OTel `gen_ai` spans).
  - Enforces `RLM_GLOBAL_HARNESS_STATE_DIR=/dev/null` and `RLM_MAX_DEPTH=0`.
  - Bridges verified `/compact` compaction and Guild subagent tools onto `guild.harness.v1`.
  - Multi-arch `Dockerfile` + build script.
- **Retirement**: Mark `harnesses/adk/` and legacy A2A `harnesses/prime/` deprecated for removal upon M5 completion.

**Acceptance Criteria:**
- Both `harnesses/general` and `harnesses/prime-v2` pass the M0 `server/pkg/harnesspb/conformance` suite against real containerized builds (including container kill + restart verifying `/data` session continuity and `ConfigureSession` idempotency).
- Neither binary imports `github.com/kagent-dev/kagent` or implements any in-harness memory lifecycle hooks.

**Test Gate:**
- `go test -race ./harnesses/general/... ./harnesses/prime-v2/...`
- Conformance suite run against built containers for both harnesses
- `./scripts/check.sh`

---

### Milestone 4 — Thread-Scoped Native Subagents and Headless Run API

**Dependencies:** Requires M1 (`actor_bindings` allowlist narrowing + `IsBot`), M2 (`server/pkg/runtime`), and M3 (reference harnesses emitting subagent requests).

**Deliverables:**
- **Subagent Orchestrator (`server/pkg/runtime/subagents.go`)**:
  - Handles `SpawnSubagentRequest`, `SteerSubagentRequest`, and `CancelSubagentRequest` on active parent `RunTurn` streams.
  - Enforces `subagent_policy` (`enabled`, `max_depth`, `max_concurrent`, `max_total_per_turn`, `allowed_profiles`, `tool_allowlist` intersection, timeout bounds).
  - Provisions ephemeral Substrate Actors (`sub-<uuid>`, `snapshot_fidelity = "none"`), child `chats` (`type = 'subagent'`), and `actor_bindings` inheriting the parent's originating principal.
  - Implements `SYNC` blocking delivery, `ASYNC` live stream delivery, and deduplicated idle-parent wakeup via `turn_commands(kind='subagent_result')`.
  - Implements recursive cascading cancellation on `CancelSubagent` and on parent `Stop` / `StopAndSend` / failure.
  - Runs `on_subagent_complete` hooks, revokes `actor_bindings`, and destroys child Actors cleanly (with a background reaper for crash recovery).
  - Member HTTP routes: `GET /api/v1/threads/{id}/subagents`, `POST /api/v1/threads/{id}/subagents/{run_id}/steer`, `POST /api/v1/threads/{id}/subagents/{run_id}/cancel`.
- **Hub Live Projection & Work UI (`server/pkg/hub/`, `web/`)**:
  - WebSocket frames `subagent_started`, `subagent_progress`, `subagent_delta`, `subagent_completed` plus `guild_subagent_runs` Postgres `NOTIFY` fan-out.
  - Inline collapsible Subagent Tree inside the parent Thread timeline showing live roles, depth, status badges, and elapsed duration.
  - Click-to-inspect Child Subagent drawer streaming the child's thinking, tool calls, and transcript in real time with Member **Steer** and **Stop** controls.
- **Headless Run API (`server/pkg/runtime/headless_http.go`)**:
  - `POST /api/v1/runs` (JSON + SSE streaming), `GET /api/v1/runs/{id}`, `GET /api/v1/runs/{id}/events` (`Last-Event-ID` cursor replay), `POST /api/v1/runs/{id}/steer`, `POST /api/v1/runs/{id}/cancel`.
  - Authenticated with Keycloak human OIDC JWT or `client_credentials` workload JWT (`IsBot` propagated to `actor_bindings`; `unattended = true` enforced for bots).
  - Thin optional A2A HTTP/JSON-RPC adapter at `/a2a/v1/profiles/{slug}`.

**Acceptance Criteria:**
- Parallel `SYNC` fan-out of 3 subagents completes and returns all 3 outputs to the parent Turn.
- `ASYNC` subagent completing after the parent Turn settles wakes the parent Thread exactly once (verified across simulated `guild-server` restart).
- Stopping the parent Thread cancels depth-1 and depth-2 active subagents, revokes their `actor_bindings`, and destroys all child Substrate Actors.
- Headless `client_credentials` run executes a Profile end-to-end, succeeds on `allow_autonomous = true` tools, and is blocked from `MemberAuth` and `allow_autonomous = false` tools.

**Test Gate:**
- `go test -race ./server/pkg/runtime/... ./server/pkg/hub/...`
- `./scripts/check.sh`
- `./scripts/e2e-browser.sh` (Chromium E2E verifying live Subagent Tree, Child Subagent inspection drawer, Steer, and cascading Stop)

---

### Milestone 5 — Live Cluster Cutover (Production Stack Migration)

**Dependencies:** M1–M4 merged and green on `v0.9`.

**Infrastructure & Cutover Steps (executed on the target Kubernetes deployment stack):**

1. **Substrate WorkerPool & Namespace Access**:
   - Provision `WorkerPool/guild-default` sized for `harnesses/general` and `harnesses/prime-v2` workloads with `/data` snapshot storage configured.
   - Label `namespace/guild` with `ate.dev/api-access=true` so `guild-server` can reconcile Substrate Actors and route through `atenet-router`.
2. **mTLS & Identity Wiring**:
   - Mount Kubernetes `podCertificate` and `ClusterTrustBundle` volumes on `guild-server` for mTLS to Substrate control/data planes.
   - Configure `guild-gateway` and `guild-server` with `ATE_IDP_JWKS_URL` and expected `ActorJWT` audience.
   - Apply Kubernetes `NetworkPolicy` permitting Substrate Worker egress to `guild-gateway` and `guild-server` hosted-files on `targetPort: 8443` while blocking arbitrary cluster lateral traffic.
3. **Publish & Deploy v0.9**:
   - Build and push digest-pinned `harnesses/general@sha256:...` and `harnesses/prime-v2@sha256:...` images.
   - Deploy `guild-gateway` and `guild-server` v0.9, applying migration `0164_v09_substrate_runtime.sql`.
   - Seed `general` and `prime-v2` Harnesses, default Thread/Routine Profiles, and Hindsight MCP Lifecycle Hooks (`on_session_start` + `after_turn`) via Control Center.
4. **Live Cutover Smoke Matrix (All 12 Checks Must Pass)**:
   1. New Thread on General Profile: streaming text + thinking + pre-tool commentary split + `UsageReport` + `ContextOccupancy` meter.
   2. `guild-gateway` shared tool call + Member personal OAuth tool call authenticated via ES256 `ActorJWT` (verify audit log attribution).
   3. Exact-call HITL approval (both allow and deny) + `ask_user` interactive prompt.
   4. Hosted Thread file attachment download + Agent output file upload.
   5. Dynamic per-turn instructions (`{{GUILD_INSTRUCTIONS}}`): bind Project `AGENTS.md` + activate Skill and verify model observes instructions without cross-Thread leakage.
   6. Manual `/compact`: confirm `compacted: true`, durable Thread compaction event, and context meter drop.
   7. Actor suspension & cold resume: allow Actor idle suspension, send follow-up Turn, verify `/data` continuity and seamless `ConfigureSession` recovery.
   8. Mid-turn `guild-server` pod restart: confirm automatic reconnect via `resume_after_seq` with zero lost or duplicated events.
   9. Hindsight MCP Lifecycle Hooks: verify first-prompt recall (`recalling_memory` phase) and post-commit retention in Member private bank, plus fail-open continuation when Hindsight is unreachable.
   10. Thread-scoped Native Subagents: parallel `SYNC` + `ASYNC` spawn, live Work subagent drawer inspection, mid-flight `SteerSubagent`, idle-parent wakeup, and parent Stop cascading cancel + child Actor destruction.
   11. Unattended Routine occurrence: confirm scheduled execution and automatic denial of approval-required tools.
   12. Headless `POST /api/v1/runs` via Keycloak `client_credentials` JWT: confirm SSE streaming and `allow_autonomous` RBAC enforcement.
5. **Decommission Legacy Infrastructure**:
   - Delete **`kagent`** controller deployment, CRDs, webhooks, RBAC, and namespace.
   - Delete **`actor-identity-resolver`** deployment and service.
   - Delete **`AgentGateway`** deployment, CRDs, and routes (all external and Actor LLM/MCP traffic now served solely by `guild-gateway`).
   - Remove deprecated `harnesses/adk/` and legacy `harnesses/prime/` directories from the repository.

**Test Gate:**
- 12/12 live smoke checks passing.
- `kubectl get pods -A` confirms zero `kagent`, `actor-identity-resolver`, or `agentgateway` pods remain.
- Langfuse / OpenTelemetry confirms single unified trace spanning `guild-server` → Harness → `guild-gateway` → upstream LLM/MCP.

---

### Milestone 6 — Ecosystem Harnesses (Claude Code and Codex)

**Dependencies:** M3 (conformance suite) and M5 (live Substrate stack).

**Deliverables:**
- `harnesses/claude-code/`: Go gRPC adapter wrapping headless `claude` CLI on `:80` h2c + `:8081/readyz`, configured with `CLAUDE_CODE_DISABLE_AUTO_MEMORY=1`, `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`, `ANTHROPIC_BASE_URL` pointing to `guild-gateway`, and `/data` session persistence.
- `harnesses/codex/`: Go gRPC adapter wrapping headless `codex` CLI on `:80` h2c + `:8081/readyz`, configured with `OPENAI_BASE_URL` pointing to `guild-gateway`, MCP routing through `guild-gateway`, and `/data` session persistence.
- Digest-pinned multi-arch builds registered in Control Center Harnesses.

**Acceptance Criteria:**
- Both harnesses pass the full `server/pkg/harnesspb/conformance` suite and live smoke checks (streaming, thinking, `/compact`, approvals, subagent delegation, Actor suspension/resume).

**Test Gate:**
- Conformance suite green + live Thread verification on both Harnesses + `./scripts/check.sh`.

---

## 3. Risk Register and Operational Mitigations

| Risk | Impact | Mitigation |
| --- | --- | --- |
| **`atenet-router` drops idle gRPC streams during long LLM calls** | Interrupted UI streaming or duplicate tool execution | Enable 30s HTTP/2 keepalive PINGs; Harness never cancels on EOF and journals every `ServerFrame` by monotonic `seq`; `guild-server` auto-reconnects with `StartTurn(resume_after_seq)` for exact-once replay. |
| **Actor cold-start latency feels slow on first prompt** | Sluggish Thread startup | Keep `harnesses/general` as a small static Go binary (<150 ms startup), return `200` on `:8081/readyz` immediately on socket bind, size `WorkerPool/guild-default` warm capacity, and display `starting` / `recalling_memory` phases cleanly. |
| **Runaway subagent recursion or token spend** | Quota exhaustion or cluster Actor pressure | Hard-cap `max_depth <= 3`, `max_concurrent`, `max_total_per_turn`, and `max_timeout_seconds` in Guild Runtime; enforce `model_routes.monthly_spend_limit_usd` in `guild-gateway`; unconditionally cascade-cancel descendants on parent stop; run background orphan-Actor reaper. |
| **External MCP lifecycle hook (Hindsight) slow or down** | Blocked Member Turns | Enforce strict `timeout_ms` (default 4,000 ms) and `fail_open: true` on memory recall hooks; execute `after_turn` retention asynchronously with durable idempotent retry (`turn:<turn_id>`). |
| **`guild-server` rolling restart during active Turns** | Orphaned `running` `turn_commands` | Active `turn_commands` carry `runtime_turn_id` and `last_harness_seq`; new replica's startup sweeper calls `ResumeStream` / `RunTurn(resume_after_seq)` to reconcile or settle every in-flight Turn cleanly. |
| **Stale `ActorJWT` reuse after subagent finishes** | Unauthorized post-completion tool calls | `guild-gateway` checks `actor_bindings.revoked_at IS NULL` on every request; Guild Runtime sets `revoked_at = now()` immediately on child settlement before Actor teardown completes. |
