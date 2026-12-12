# Guild v0.9 Stateless Profiles, Thread-Scoped Subagents, MCP Lifecycle Hooks, and Headless API

## 1. Stateless Execution Profiles and Harnesses

Guild v0.9 replaces kagent's Kubernetes CRDs (`Agent`, `AgentTemplate`, `Harness`, `ModelConfig`) with transactional PostgreSQL tables (**`harnesses`** and **`profiles`**) managed directly in Guild Control Center. Changes take effect immediately on the next Turn or new Thread with zero Kubernetes CRD reconciliation lag and zero controller pods.

### 1.1 Strict Statelessness Principle

A **Profile** is a pure, stateless execution template—never a stateful entity with a persistent home directory or shared `MEMORY.md`:

- **Ephemeral Thread-scoped sandboxes only**: Each top-level Thread binds to its own Substrate Actor (`thr-<uuid>`) whose `/data` volume belongs solely to that Thread. Subagents receive dedicated short-lived Substrate Actors (`sub-<uuid>`) that are destroyed immediately on settlement.
- **No cross-Thread filesystem state**: Profiles never share a mounted workspace, local memory file, or agent home directory across Threads or Members.
- **Cross-Thread knowledge lives in external swappable MCP memory hooks**: Reusable memory (such as Hindsight) is invoked by Guild Runtime via configurable MCP Lifecycle Hooks (Section 3), scoped strictly by verified Org, Profile, and Member identity.

### 1.2 `harnesses` Registry Schema

A Harness defines a digest-pinned container image implementing `guild.harness.v1.HarnessService` (see [02-harness-grpc-protocol.md](02-harness-grpc-protocol.md)), along with Substrate scheduling and snapshot settings:

| Field | Type | Description |
| --- | --- | --- |
| `id` | `UUID` | Primary key. |
| `org_id` | `UUID` | Owning organization (or `NULL` for deployment-wide built-in harnesses). |
| `slug` | `TEXT` | Stable identifier (e.g., `general`, `prime-v2`, `claude-code`, `codex`). |
| `label` | `TEXT` | Human-readable display name in Control Center. |
| `description` | `TEXT` | Operational notes and intended workloads. |
| `image_ref` | `TEXT` | **Digest-pinned** container image reference (`registry.example.com/guild/harness-general@sha256:...`). Mutable tags without `@sha256:` are rejected at validation time. |
| `worker_pool` | `TEXT` | Target Substrate `WorkerPool` name (default `guild-default`). |
| `cpu_millis` | `INTEGER` | Container CPU allocation in millicores (e.g., `1000`). |
| `memory_mb` | `INTEGER` | Container memory allocation in MiB (e.g., `2048`). |
| `ephemeral_storage_mb` | `INTEGER` | `/data` scratch disk budget in MiB (e.g., `4096`). |
| `snapshot_fidelity` | `TEXT` | Substrate suspension policy: `none`, `disk` (default for Threads), or `memory`. Subagent Actors always override to `none`. |
| `idle_timeout_seconds` | `INTEGER` | Idle duration before Substrate suspends the Actor (e.g., `600`). |
| `capabilities_cache` | `JSONB` | Last verified `CapabilitiesResponse` from `GetCapabilities` (`supports_thinking`, `supports_compaction`, `compaction_command`, `supports_steering`, `supports_approvals`, `supports_ask_user`, `supports_subagents`). |
| `default_env` | `JSONB` | Non-secret environment variables injected into the Actor container (e.g., `RLM_GLOBAL_HARNESS_STATE_DIR=/dev/null`, `RLM_MAX_DEPTH=0`). |
| `enabled` | `BOOLEAN` | Whether new Profiles or Threads may select this Harness. |

### 1.3 `profiles` Configuration Schema

A Profile pairs a Harness with a `guild-gateway` model route, system prompt, MCP policy, egress profile, lifecycle hooks, and subagent limits:

| Field | Type | Description |
| --- | --- | --- |
| `id` | `UUID` | Primary key. |
| `org_id` | `UUID` | Owning organization (`NOT NULL`). |
| `slug` | `TEXT` | Unique per org (e.g., `assistant`, `engineering-coder`, `sales-analyst`). |
| `label` | `TEXT` | Display name in Work profile picker and Control Center. |
| `description` | `TEXT` | Summary shown to Members when choosing a Profile. |
| `harness_id` | `UUID` | FK → `harnesses(id)`. |
| `model_route` | `TEXT` | Public model alias configured in `guild-gateway`'s `model_routes` table (e.g., `claude-sonnet-4`, `gpt-5`). |
| `system_prompt` | `TEXT` | Base system prompt. Composed with the org's shared prompt and `{{GUILD_INSTRUCTIONS}}` placeholder before sending in `ConfigureSession`. |
| `mcp_policy` | `JSONB` | Controls which tools and integrations are exposed to this Profile (see schema below). |
| `egress_profile` | `TEXT` | Named Substrate `EgressPolicy` governing outbound network rules (default `guild-gateway-only`). |
| `hooks_config` | `JSONB` | Optional Profile-level MCP lifecycle hooks (overrides or extends org defaults; `null` inherits org defaults, `[]` disables all hooks). |
| `subagent_policy` | `JSONB` | Subagent permissions and guardrails (see schema below). |
| `allowed_roles` | `JSONB` | Optional list of Keycloak roles permitted to invoke this Profile (empty `[]` = all org Members). |
| `available_in_work` | `BOOLEAN` | Whether Members can select this Profile for interactive Threads in Work. |
| `is_default_thread` | `BOOLEAN` | Exactly one Profile per org is the default for new Member Threads. |
| `is_default_routine` | `BOOLEAN` | Exactly one Profile per org is the default for newly created Routines. |

**`mcp_policy` JSONB structure:**
```json
{
  "mode": "all_allowed",
  "integrations": ["github", "linear", "slack"],
  "tool_allowlist": [],
  "tool_denylist": ["github.delete_repository"],
  "include_guild_history_tools": true,
  "include_machine_tools": true,
  "include_app_tools": true
}
```
Note that `mcp_policy` is an **additional narrowing filter** on top of `guild-gateway`'s authoritative Keycloak RBAC, per-user OAuth, and `SharedConnectionRow` ceiling checks. A Profile can never grant access to a tool that the originating Member or bot lacks in `guild-gateway`.

**`subagent_policy` JSONB structure:**
```json
{
  "enabled": true,
  "max_depth": 2,
  "max_concurrent": 4,
  "max_total_per_turn": 12,
  "allowed_profiles": ["assistant", "engineering-coder"],
  "default_model_route": "claude-sonnet-4-mini",
  "default_timeout_seconds": 300,
  "max_timeout_seconds": 900,
  "sync_approval_mode": "bubble_to_parent",
  "async_approval_mode": "judge_or_deny"
}
```

### 1.4 Control Center & Member HTTP APIs

- **Admin Control Center**:
  - `GET / POST /api/v1/admin/harnesses`, `PUT / DELETE /api/v1/admin/harnesses/{id}`, `POST /api/v1/admin/harnesses/{id}/probe` (spawns a short probe Actor or queries an active pool to refresh `capabilities_cache`).
  - `GET / POST /api/v1/admin/profiles`, `PUT / DELETE /api/v1/admin/profiles/{id}`.
- **Member Work UI**:
  - `GET /api/v1/profiles` — returns `available_in_work = true` Profiles filtered by the caller's Keycloak `roles` against `allowed_roles`.

---

## 2. Thread-Scoped Native Subagents

In v0.8, in-container subagents were unsafe because Substrate suspension snapshots `/data` and tears down containers as soon as an A2A Task settles, killing orphaned background processes and bypassing per-task audit and cancellation.

In Guild v0.9, **Guild Runtime orchestrates subagents natively** by spawning a dedicated ephemeral Substrate Actor for each child subagent, inheriting the parent's verified identity with strictly narrowed permissions.

```mermaid
sequenceDiagram
    participant Member as Member (Work UI)
    participant RT as guild-server (Runtime)
    participant PA as Parent Actor (thr-1)
    participant CA as Child Actor (sub-9)
    participant GW as guild-gateway

    PA->>RT: SpawnSubagentRequest(req="r1", role="Codebase Researcher", mode=ASYNC)
    RT->>RT: Validate subagent_policy (depth, concurrency, budget, allowlist)
    RT->>RT: Insert subagent_runs + child chat + actor_bindings(sub-9, same principal, narrowed tools)
    RT->>CA: Create Substrate Actor(sub-9, snapshot_fidelity=none)
    RT-->>PA: SubagentSpawned(req="r1", accepted=true, subagent_run_id="sr-9")
    RT-->>Member: WS live_frame(subagent_started)

    RT->>CA: ConfigureSession + RunTurn(StartTurn)
    CA->>GW: POST /mcp (Authorization: actor -> ActorJWT for sub-9)
    GW->>GW: Verify ES256 ActorJWT + lookup actor_bindings(sub-9) + intersect tool_allowlist
    GW-->>CA: MCP Tool Result
    CA-->>RT: ServerFrame(TextDelta / ToolCall / TurnCompleted)
    RT-->>Member: WS live_frame(subagent_progress / subagent_delta / subagent_completed)

    RT->>RT: Run on_subagent_complete hooks
    RT->>RT: Revoke actor_bindings(sub-9) & Destroy Actor(sub-9)
    alt Parent Turn is still active
        RT->>PA: ClientFrame.SubagentUpdate(terminal=true, final_output=...)
    else Parent Turn already settled (idle Thread)
        RT->>RT: Enqueue deduplicated turn_commands(kind='subagent_result', subagent_run_id='sr-9')
    end
```

### 2.1 End-to-End Subagent Lifecycle

1. **Request Admission**:
   - The parent Harness emits `SpawnSubagentRequest{request_id, role, prompt, mode: SYNC|ASYNC, profile_override, model_override, tool_allowlist, timeout_seconds}` on its active `RunTurn` stream.
   - `request_id` is deduplicated against `UNIQUE (parent_turn_id, request_id)` so reconnected parent streams never spawn duplicate children.
   - Guild Runtime checks the parent Profile's `subagent_policy`:
     - `enabled == true`
     - `parent_depth + 1 <= max_depth` (hard system ceiling: `3`, recommended default: `2`)
     - Active running subagents on `parent_chat_id` `< max_concurrent`
     - Total subagents created during `parent_turn_id` `< max_total_per_turn`
     - If `profile_override` is set: must appear in `allowed_profiles` AND the originating principal must satisfy that Profile's `allowed_roles`.
     - If `tool_allowlist` is set: computed effective allowlist is the **strict set intersection** of parent's effective tools and `tool_allowlist` (a child can never widen privileges).
   - On policy rejection, Guild Runtime immediately responds with `SubagentSpawned{request_id, accepted: false, error_message}` so the parent model can recover without failing the Turn.

2. **Dedicated Ephemeral Substrate Actor & Identity Inheritance**:
   - Guild Runtime inserts:
     1. A `subagent_runs` row (`status = 'spawning'`, `depth = parent_depth + 1`).
     2. A linked child `chats` row (`type = 'subagent'`, `parent_chat_id`, `subagent_run_id`) so every child event is stored in `thread_events` using the exact same projection pipeline as normal Threads.
     3. An `actor_bindings` row for `actor_id = "sub-<uuid>"` copying the **exact originating principal** (`org_id`, `user_id`, `principal_sub`, `principal_email`, `principal_role`, `principal_teams`, `principal_roles`, `is_bot`) plus the narrowed `tool_allowlist` and `subagent_run_id`.
   - Guild Runtime creates an ephemeral Substrate Actor `sub-<uuid>` with `snapshot_fidelity = "none"` (never snapshotted, never retained after settlement).
   - Guild Runtime immediately sends `SubagentSpawned{request_id, accepted: true, subagent_run_id, child_chat_id}` back to the parent Harness.

3. **Live Execution & Work UI Projection**:
   - Guild Runtime runs `ConfigureSession` + `RunTurn` on `sub-<uuid>`, passing `subagent_policy.current_depth = parent_depth + 1` and `model_route = coalesce(model_override, subagent_policy.default_model_route, child_profile.model_route)`.
   - Child `ServerFrame`s are persisted to the child `chats` row's `thread_events` and broadcast to the parent Thread's Member WebSocket subscribers via Guild Hub frames:
     - `subagent_started` (`chat_id`, `subagent_run_id`, `child_chat_id`, `parent_subagent_run_id`, `role`, `mode`, `depth`)
     - `subagent_progress` (`chat_id`, `subagent_run_id`, `status`, `phase`, `active_tool`)
     - `subagent_delta` (sent to clients inspecting `child_chat_id` in the Work subagent drawer)
     - `subagent_completed` (`chat_id`, `subagent_run_id`, `status`, `summary`, `error_message`, `usage`)
   - Members can click any node in the Thread's inline subagent tree to inspect the child's live streaming thinking, tool calls, and full transcript in real time.

4. **Result Delivery (`SYNC`, `ASYNC`, and Idle Parent Wakeup)**:
   - **`SYNC` mode**: The parent Harness pauses in `TURN_PHASE_WAITING_SUBAGENTS` until Guild Runtime sends `ClientFrame.SubagentUpdate{terminal: true, ...}` on the parent's `RunTurn` stream.
   - **`ASYNC` mode (parent still running)**: Guild Runtime delivers optional non-terminal progress updates and the terminal `SubagentUpdate` directly onto the parent's active `RunTurn` stream; the parent Harness injects the result at its next step boundary.
   - **`ASYNC` mode (parent Turn already settled / Thread idle)**: Guild Runtime inserts a durable `turn_commands` row with `kind = 'subagent_result'`, `subagent_run_id = <child_id>`, and structured result payload, guarded by `UNIQUE (chat_id, subagent_run_id) WHERE kind = 'subagent_result' AND subagent_run_id IS NOT NULL`. Normal `TurnRuntime` admission picks up the command and wakes the parent Thread exactly once—even across `guild-server` crashes or restarts.

5. **Steering and Cascading Cancellation**:
   - **Steer**: Either the parent Harness (`SteerSubagentRequest`) or the Member (`POST /api/v1/threads/{id}/subagents/{run_id}/steer`) sends `ClientFrame.SteerTurn` directly into the child Actor's active `RunTurn` stream.
   - **Cancel**: Either the parent Harness (`CancelSubagentRequest`) or the Member (`POST /api/v1/threads/{id}/subagents/{run_id}/cancel`) sends `ClientFrame.CancelTurn` to the child Actor and **recursively cancels every active descendant** (`parent_subagent_run_id` tree).
   - **Parent Turn Stop Cascade**: Whenever a Member calls `Stop` or `StopAndSend` on the parent Thread (or the parent Turn fails/times out), Guild Runtime unconditionally cancels all active `SYNC` and `ASYNC` descendant `subagent_runs` before settling the parent Turn.

6. **Terminal Cleanup & Resource Reclamation**:
   - On any terminal state (`completed`, `failed`, `cancelled`, `timed_out`), Guild Runtime:
     1. Updates `subagent_runs` with terminal status, `final_output`, `result_summary`, `usage_json`, and `finished_at`.
     2. Executes configured `on_subagent_complete` MCP lifecycle hooks.
     3. Marks `actor_bindings.revoked_at = now()` so any in-flight `ActorJWT` for `sub-<uuid>` is immediately rejected by `guild-gateway`.
     4. Destroys the Substrate Actor `sub-<uuid>` asynchronously (with bounded retry in the background reaper so no orphan Actors leak).

7. **Unattended Approval Policy (Routines & Subagents)**:
   - Reuses Guild's existing approval evaluation pipeline (`server/pkg/runtime/approvals.go`, migrated from `kagent/approvals.go`):
     1. Static `ExecPolicy` forbids take absolute precedence (immediate deny).
     2. Under `approve_for_me`, the configured approval-judge model evaluates the canonical tool name and arguments.
     3. When a call still requires human confirmation:
        - For **Routines**, **headless `client_credentials` runs**, and **`ASYNC` subagents** (`async_approval_mode = "judge_or_deny"`): Guild Runtime **automatically denies** the call with reason `"unattended_execution_requires_human_approval"` so unattended work never stalls on an orphaned card.
        - For **`SYNC` subagents** inside an interactive Member Thread: when `sync_approval_mode = "bubble_to_parent"`, Guild Runtime surfaces the approval card inside the parent Thread (badged with the child subagent's role) and routes the Member's allow/deny decision back to the child Actor's `RunTurn` stream.

---

## 3. Swappable MCP Lifecycle Hooks (Decoupled Hindsight Integration)

Guild v0.9 intentionally **does not** invent a heavy custom Memory Provider RPC or hardcode Hindsight into either Guild or Harnesses. Instead, Guild preserves Hindsight's proven **MCP lifecycle hook model**—while moving hook execution out of Harnesses and into **Guild Runtime**.

### 3.1 Why Guild Runtime-Owned MCP Hooks Replace kagent's `KAGENT_LIFECYCLE_MCP`

| Dimension | v0.8 (kagent `KAGENT_LIFECYCLE_MCP`) | v0.9 (Guild Runtime MCP Hooks) |
| --- | --- | --- |
| Harness coupling | Every harness (`adk`, `prime`) had to ship custom `lifecycle.go` hook code | **Zero hook code in any Harness** (`general`, `prime-v2`, `claude-code`, `codex` all work out of the box) |
| Principal verification | Hindsight needed `actor-identity-resolver` + `/verify-completed-task` callback | Guild Runtime already holds the verified principal (`human\|<issuer>\|<sub>`, `org_id`, `user_id`, `teams`) and the exact committed turn boundary—**`actor-identity-resolver` is deleted** |
| Network egress | Every Actor needed egress grants to Hindsight | Hook MCP URLs and credentials stay inside `guild-server`; Actors need zero direct memory egress unless explicit agent tools are enabled |
| Swappability | Coupled to kagent CRD annotations (`lifecycle.agent.dev/hooks`) | Plain JSONB `hooks_config` per org/Profile: swap between `hindsight-mcp`, another memory MCP, custom audit hooks, or `[]` (`none`) instantaneously |

### 3.2 Hook Points and Execution Semantics

| Hook Event | When Guild Runtime Fires It | Effect on Turn / Durability |
| --- | --- | --- |
| `on_session_start` | Before the first Turn of a new Thread (or immediately after a `"Session was restored from transcript"` replacement Actor). | Sets Thread phase to `recalling_memory` (`TURN_PHASE_RECALLING_MEMORY`). Returned text blocks are wrapped as quoted context and injected into `StartTurn.turn_instructions`. |
| `before_turn` | Before every subsequent Turn in the Thread (after the first Turn). | Runs within `timeout_ms`; returned text is appended to `StartTurn.turn_instructions`. |
| `after_turn` | After a Turn's terminal `thread_events` row is **durably committed** to PostgreSQL (`status = COMPLETED`). | Executed asynchronously with durable pending-retention tracking on `turn_commands` so retries reuse the same deterministic document ID (`turn:<turn_id>`), preserving ADR 0008 idempotency. |
| `on_subagent_complete` | After a child `subagent_runs` row settles terminally. | Asynchronous post-settlement hook (e.g., enterprise audit log or optional subagent summary capture). |
| `on_session_end` | When a Thread is archived/deleted or its Actor is permanently retired. | Asynchronous cleanup/flush notification. |

### 3.3 Hook Configuration Schema (`hooks_config` JSONB)

Organizations configure default hooks in Control Center (`orgs` / org KV `default_hooks_config`), and individual Profiles can inherit (`hooks_config IS NULL`), override, or disable (`hooks_config = '[]'`) them.

```json
[
  {
    "id": "hindsight-recall",
    "event": "on_session_start",
    "mcp_url": "http://hindsight-mcp.memory.svc.cluster.local:8080/mcp",
    "tool_name": "recall_memory",
    "timeout_ms": 4000,
    "fail_open": true,
    "inject_as_instructions": true,
    "principal_headers": {
      "X-Guild-Principal": "{{principal.canonical_id}}",
      "X-Guild-Org-ID": "{{principal.org_id}}",
      "X-Guild-User-ID": "{{principal.user_id}}",
      "X-Guild-Teams": "{{principal.teams_csv}}",
      "X-Guild-Profile": "{{profile.slug}}"
    },
    "arguments_template": {
      "private_bank": "org:{{principal.org_id}}:profile:{{profile.slug}}:user:{{principal.user_id}}",
      "published_bank": "org:{{principal.org_id}}:profile:{{profile.slug}}:published",
      "query": "{{turn.user_text}}",
      "max_tokens": 2000
    }
  },
  {
    "id": "hindsight-retain",
    "event": "after_turn",
    "mcp_url": "http://hindsight-mcp.memory.svc.cluster.local:8080/mcp",
    "tool_name": "retain_turn",
    "timeout_ms": 8000,
    "fail_open": true,
    "principal_headers": {
      "X-Guild-Principal": "{{principal.canonical_id}}",
      "X-Guild-Org-ID": "{{principal.org_id}}",
      "X-Guild-User-ID": "{{principal.user_id}}",
      "X-Guild-Profile": "{{profile.slug}}"
    },
    "arguments_template": {
      "bank": "org:{{principal.org_id}}:profile:{{profile.slug}}:user:{{principal.user_id}}",
      "document_id": "turn:{{turn.id}}",
      "thread_id": "{{thread.id}}",
      "user_message": "{{turn.user_text_bounded}}",
      "assistant_reply": "{{turn.final_text_bounded}}"
    }
  }
]
```

**Operational rules:**
- **Fail-open isolation**: When `fail_open: true` (recommended for memory hooks), a timeout, connection error, or malformed MCP response logs a structured warning and treats the hook output as empty so Member Turns never fail because an auxiliary memory service is unavailable. When one bank (e.g., private) fails and the other (published) succeeds, valid sections are still injected.
- **Fail-closed option**: Compliance or DLP hooks may set `fail_open: false` on `before_turn` to block Turn admission if the hook rejects or times out.
- **Explicit agent memory tools (optional)**: If an org also wants agents to call explicit memory tools (`memory_search`, `memory_save`) mid-Turn, `hindsight-mcp` is simply registered as an integration in `guild-gateway` and included in the Profile's `mcp_policy`, completely orthogonal to lifecycle hooks.
- **Shared secret / mTLS authentication**: Hook calls from `guild-server` to internal MCP endpoints support optional static bearer secrets (referenced by secret name, never stored plaintext in JSONB) or cluster mTLS.

---

## 4. Headless and Non-Guild Runtime API

Guild v0.9 serves both interactive Work UI Members and headless/external clients through two clean, Keycloak-authenticated surfaces—without any dependency on kagent or AgentGateway.

### 4.1 Direct `guild-gateway` Access (`/mcp`, `/mcp/{slug}`, `/v1/*`)

External IDEs, CLIs (Cursor, Claude Code, Codex), and automated backend services connect directly to `guild-gateway`:

1. **Human OIDC JWTs** (Keycloak Authorization Code + PKCE):
   - Verified via `JWKSVerifier` (`server/pkg/gateway/jwks.go`).
   - Full access to `MemberAuth` personal connections (Priority #0) and role-matched `SharedConnectionRow` tiers, plus org LLM routes on `/v1/chat/completions`, `/v1/responses`, `/v1/messages`.
2. **Workload `client_credentials` JWTs** (Keycloak service accounts):
   - Identified as `CallerIdentity{IsBot: true, Role: "bot"}` (detected when token carries a service-account client claim / `azp` without human user identity or carries the configured bot/service-account marker).
   - **Personal connections denied**: Bots can never use `MemberAuth` personal credentials.
   - **Shared connections gated strictly by `allow_autonomous && role match`**: A workload JWT can only invoke tools on `SharedConnectionRow` tiers where `allow_autonomous == true` AND the workload's Keycloak roles match `EffectiveSharedRoles` (or `audience_mode == "org"`).
   - **Audited and spend-capped**: Every MCP and LLM call records `via = "mcp"`, `is_bot = true`, and enforces `model_routes.monthly_spend_limit_usd`.

### 4.2 Headless Run API on `guild-server` (`/api/v1/runs`)

Allows automation pipelines, webhooks, internal microservices, and external agents to execute any Guild Profile headlessly:

- **Authentication**: Accepts either a Keycloak human OIDC Bearer JWT or a Keycloak `client_credentials` workload Bearer JWT. Evaluates `profiles.allowed_roles` and propagates `CallerIdentity` (including `IsBot`) into `actor_bindings` so `guild-gateway` applies identical RBAC and `allow_autonomous` enforcement to every tool call the headless Agent makes.
- **Endpoints**:
  - `POST /api/v1/runs`:
    - Request JSON: `{"profile": "engineering-coder", "thread_id": "<optional-uuid>", "input": {"text": "...", "attachments": [...]}, "stream": true, "unattended": true, "metadata": {...}}` (`unattended` is forced `true` for `client_credentials` callers).
    - When `stream: false`: returns `201 Created` with `{"run_id", "thread_id", "turn_id", "status": "running"}` (or blocks until completion when `wait: true` with bounded timeout).
    - When `stream: true` (or `Accept: text/event-stream`): streams Server-Sent Events (`id: <seq>`, `event: text_delta|thinking_delta|tool_call|subagent_update|usage|completed`, `data: {...}`).
  - `GET /api/v1/runs/{id}`: returns current run status, `final_text`, `error`, `usage`, `artifacts`, and child `subagents` summary.
  - `GET /api/v1/runs/{id}/events`: SSE stream supporting standard `Last-Event-ID` (`seq`) reconnection for exact-once replay.
  - `POST /api/v1/runs/{id}/steer`: injects mid-turn `SteerTurn` guidance into an active run.
  - `POST /api/v1/runs/{id}/cancel`: cooperatively cancels the run and cascades cancellation to all active child subagents.
- **Optional A2A Compatibility Shim (`/a2a/v1/profiles/{slug}`)**:
  - A thin HTTP/JSON-RPC adapter mapping external A2A `message/send`, `message/stream`, `tasks/get`, and `tasks/cancel` calls directly onto the internal `RunService` facade behind `/api/v1/runs`, preserving external A2A interoperability with zero kagent infrastructure.

---

## 5. Database Migration (`server/migrations/0164_v09_substrate_runtime.sql`)

Because v0.9 performs a clean cutover from kagent test state (no live kagent session migration is required), migration `0164` drops obsolete kagent-only constraints/indexes and introduces the runtime-neutral Substrate, Profile, Subagent, and Actor Binding tables while preserving all existing organizations, users, chats, transcripts, integrations, model routes, and routines.

```sql
-- Guild v0.9: Direct Substrate runtime, stateless Harnesses & Profiles,
-- Actor identity bindings, Thread-scoped Native Subagents, and runtime-neutral
-- columns across threads, turns, runs, routines, and approvals.

-- ============================================================================
-- 1. Harnesses & Stateless Execution Profiles
-- ============================================================================

CREATE TABLE IF NOT EXISTS harnesses (
  id UUID PRIMARY KEY,
  org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
  slug TEXT NOT NULL,
  label TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  image_ref TEXT NOT NULL
    CHECK (position('@sha256:' in image_ref) > 0),
  worker_pool TEXT NOT NULL DEFAULT 'guild-default',
  cpu_millis INTEGER NOT NULL DEFAULT 1000 CHECK (cpu_millis > 0),
  memory_mb INTEGER NOT NULL DEFAULT 2048 CHECK (memory_mb >= 256),
  ephemeral_storage_mb INTEGER NOT NULL DEFAULT 4096 CHECK (ephemeral_storage_mb >= 256),
  snapshot_fidelity TEXT NOT NULL DEFAULT 'disk'
    CHECK (snapshot_fidelity IN ('none', 'disk', 'memory')),
  idle_timeout_seconds INTEGER NOT NULL DEFAULT 600 CHECK (idle_timeout_seconds >= 30),
  capabilities_cache JSONB NOT NULL DEFAULT '{}'::jsonb,
  default_env JSONB NOT NULL DEFAULT '{}'::jsonb,
  enabled BOOLEAN NOT NULL DEFAULT true,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS harnesses_org_slug_uniq
  ON harnesses (org_id, slug) WHERE org_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS harnesses_global_slug_uniq
  ON harnesses (slug) WHERE org_id IS NULL;

CREATE TABLE IF NOT EXISTS profiles (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  slug TEXT NOT NULL,
  label TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  harness_id UUID NOT NULL REFERENCES harnesses(id) ON DELETE RESTRICT,
  model_route TEXT NOT NULL,
  system_prompt TEXT NOT NULL DEFAULT '',
  mcp_policy JSONB NOT NULL DEFAULT '{"mode":"all_allowed","include_guild_history_tools":true,"include_machine_tools":true,"include_app_tools":true}'::jsonb,
  egress_profile TEXT NOT NULL DEFAULT 'guild-gateway-only',
  hooks_config JSONB,
  subagent_policy JSONB NOT NULL DEFAULT '{"enabled":true,"max_depth":2,"max_concurrent":4,"max_total_per_turn":12,"sync_approval_mode":"bubble_to_parent","async_approval_mode":"judge_or_deny"}'::jsonb,
  allowed_roles JSONB NOT NULL DEFAULT '[]'::jsonb,
  available_in_work BOOLEAN NOT NULL DEFAULT true,
  is_default_thread BOOLEAN NOT NULL DEFAULT false,
  is_default_routine BOOLEAN NOT NULL DEFAULT false,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (org_id, slug)
);

CREATE UNIQUE INDEX IF NOT EXISTS profiles_default_thread_uniq
  ON profiles (org_id) WHERE is_default_thread = true;
CREATE UNIQUE INDEX IF NOT EXISTS profiles_default_routine_uniq
  ON profiles (org_id) WHERE is_default_routine = true;
CREATE INDEX IF NOT EXISTS profiles_org_work_idx
  ON profiles (org_id, available_in_work, label);

-- ============================================================================
-- 2. Thread-Scoped Subagent Runs
-- ============================================================================

CREATE TABLE IF NOT EXISTS subagent_runs (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  parent_chat_id UUID NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
  parent_turn_id UUID NOT NULL REFERENCES turn_commands(id) ON DELETE CASCADE,
  parent_subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
  child_chat_id UUID REFERENCES chats(id) ON DELETE SET NULL,
  profile_id UUID NOT NULL REFERENCES profiles(id) ON DELETE RESTRICT,
  actor_id TEXT NOT NULL,
  request_id TEXT NOT NULL,
  role TEXT NOT NULL,
  prompt TEXT NOT NULL,
  mode TEXT NOT NULL CHECK (mode IN ('sync', 'async')),
  depth INTEGER NOT NULL DEFAULT 1 CHECK (depth >= 1 AND depth <= 3),
  status TEXT NOT NULL DEFAULT 'spawning'
    CHECK (status IN ('spawning', 'running', 'waiting_approval', 'completed', 'failed', 'cancelled', 'timed_out')),
  model_override TEXT,
  tool_allowlist JSONB,
  result_summary TEXT,
  final_output TEXT,
  error_message TEXT,
  usage_json JSONB,
  delivered_to_parent_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  started_at TIMESTAMPTZ,
  finished_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS subagent_runs_parent_turn_req_uniq
  ON subagent_runs (parent_turn_id, request_id);
CREATE INDEX IF NOT EXISTS subagent_runs_parent_chat_idx
  ON subagent_runs (parent_chat_id, created_at DESC);
CREATE INDEX IF NOT EXISTS subagent_runs_active_parent_idx
  ON subagent_runs (parent_chat_id)
  WHERE status IN ('spawning', 'running', 'waiting_approval');
CREATE INDEX IF NOT EXISTS subagent_runs_actor_idx
  ON subagent_runs (actor_id);

-- ============================================================================
-- 3. Substrate Actor Identity Bindings (Verified by guild-gateway & hosted-files)
-- ============================================================================

CREATE TABLE IF NOT EXISTS actor_bindings (
  actor_id TEXT PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  chat_id UUID REFERENCES chats(id) ON DELETE CASCADE,
  subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
  profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  runtime_session_id TEXT NOT NULL,
  principal_sub TEXT NOT NULL,
  principal_email TEXT NOT NULL DEFAULT '',
  principal_role TEXT NOT NULL DEFAULT 'member'
    CHECK (principal_role IN ('admin', 'member', 'bot')),
  principal_teams JSONB NOT NULL DEFAULT '[]'::jsonb,
  principal_roles JSONB NOT NULL DEFAULT '[]'::jsonb,
  is_bot BOOLEAN NOT NULL DEFAULT false,
  tool_allowlist JSONB,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  revoked_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS actor_bindings_active_idx
  ON actor_bindings (actor_id) WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS actor_bindings_chat_idx
  ON actor_bindings (chat_id) WHERE chat_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS actor_bindings_org_idx
  ON actor_bindings (org_id, created_at DESC);

-- ============================================================================
-- 4. Runtime-Neutral Dispatch Approvals (replacing kagent_dispatch_approvals)
-- ============================================================================

DO $$
BEGIN
  IF to_regclass('public.kagent_dispatch_approvals') IS NOT NULL
     AND to_regclass('public.dispatch_approvals') IS NULL THEN
    ALTER TABLE kagent_dispatch_approvals RENAME TO dispatch_approvals;
  END IF;
END
$$;

CREATE TABLE IF NOT EXISTS dispatch_approvals (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  chat_id UUID REFERENCES chats(id) ON DELETE CASCADE,
  call_id TEXT NOT NULL,
  tool_name TEXT NOT NULL,
  arguments_hash TEXT NOT NULL DEFAULT '',
  approved BOOLEAN NOT NULL DEFAULT false,
  decided_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  reason TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  consumed_at TIMESTAMPTZ
);

ALTER TABLE dispatch_approvals
  ADD COLUMN IF NOT EXISTS runtime_turn_id TEXT,
  ADD COLUMN IF NOT EXISTS actor_id TEXT,
  ADD COLUMN IF NOT EXISTS subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE;

-- ============================================================================
-- 5. Runtime-Neutral Columns & Clean Kagent Constraint Teardown
-- ============================================================================

-- chats: add runtime-neutral binding + subagent lineage; drop kagent-only constraints
ALTER TABLE chats
  DROP CONSTRAINT IF EXISTS chats_kagent_session_agent;
DROP INDEX IF EXISTS chats_kagent_session_id;

ALTER TABLE chats
  ADD COLUMN IF NOT EXISTS profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS actor_id TEXT,
  ADD COLUMN IF NOT EXISTS runtime_session_id TEXT,
  ADD COLUMN IF NOT EXISTS parent_chat_id UUID REFERENCES chats(id) ON DELETE CASCADE,
  ADD COLUMN IF NOT EXISTS subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE SET NULL;

CREATE UNIQUE INDEX IF NOT EXISTS chats_runtime_session_id_uniq
  ON chats (runtime_session_id) WHERE runtime_session_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS chats_actor_id_idx
  ON chats (actor_id) WHERE actor_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS chats_parent_chat_id_idx
  ON chats (parent_chat_id) WHERE parent_chat_id IS NOT NULL;

-- Clean unused kagent test state on chats (no v0.8 kagent session migration)
UPDATE chats
   SET kagent_agent = NULL,
       kagent_session_id = NULL
 WHERE kagent_agent IS NOT NULL OR kagent_session_id IS NOT NULL;

-- turn_commands: replace kagent active-thread index with runtime-neutral columns
DROP INDEX IF EXISTS turn_commands_kagent_task_id;
DROP INDEX IF EXISTS turn_commands_kagent_active_thread;

ALTER TABLE turn_commands
  ADD COLUMN IF NOT EXISTS runtime_turn_id TEXT,
  ADD COLUMN IF NOT EXISTS profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'user_message'
    CHECK (kind IN ('user_message', 'subagent_result', 'compaction', 'headless_run')),
  ADD COLUMN IF NOT EXISTS last_harness_seq BIGINT NOT NULL DEFAULT 0;

CREATE UNIQUE INDEX IF NOT EXISTS turn_commands_runtime_turn_id_uniq
  ON turn_commands (runtime_turn_id) WHERE runtime_turn_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS turn_commands_active_thread_uniq
  ON turn_commands (chat_id) WHERE status = 'running';
CREATE UNIQUE INDEX IF NOT EXISTS turn_commands_subagent_wakeup_uniq
  ON turn_commands (chat_id, subagent_run_id)
  WHERE kind = 'subagent_result' AND subagent_run_id IS NOT NULL;

-- agent_runs: runtime-neutral execution metadata
ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS actor_id TEXT,
  ADD COLUMN IF NOT EXISTS subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS caller_kind TEXT NOT NULL DEFAULT 'member'
    CHECK (caller_kind IN ('member', 'routine', 'subagent', 'headless_user', 'headless_bot'));

CREATE INDEX IF NOT EXISTS agent_runs_profile_created_idx
  ON agent_runs (profile_id, created_at DESC) WHERE profile_id IS NOT NULL;

-- agent_routines & routine_occurrences
ALTER TABLE agent_routines
  ADD COLUMN IF NOT EXISTS profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL;

ALTER TABLE routine_occurrences
  ADD COLUMN IF NOT EXISTS runtime_turn_id TEXT;

-- usage_events default source updated for v0.9 Substrate runtime
ALTER TABLE usage_events
  ALTER COLUMN source SET DEFAULT 'substrate';

-- ============================================================================
-- 6. Live NOTIFY Trigger for Multi-Replica Subagent Hub Fan-Out
-- ============================================================================

CREATE OR REPLACE FUNCTION guild_notify_subagent_run() RETURNS trigger AS $$
BEGIN
  PERFORM pg_notify('guild_subagent_runs',
    json_build_object(
      'org_id', NEW.org_id,
      'parent_chat_id', NEW.parent_chat_id,
      'subagent_run_id', NEW.id,
      'child_chat_id', NEW.child_chat_id,
      'status', NEW.status,
      'depth', NEW.depth
    )::text);
  RETURN NULL;
END
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_subagent_runs_notify ON subagent_runs;
CREATE TRIGGER trg_subagent_runs_notify
  AFTER INSERT OR UPDATE OF status ON subagent_runs
  FOR EACH ROW EXECUTE FUNCTION guild_notify_subagent_run();
```
