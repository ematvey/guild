# Guild v0.9 Stateless Profiles, Thread-Scoped Subagents, MCP Lifecycle Hooks, and Headless API

## 1. Stateless Execution Profiles and Harnesses

Guild v0.9 stores execution definitions in two PostgreSQL tables: **`harnesses`** and **`profiles`**. Control Center manages both tables. Changes take effect on the next Turn or new Thread without Kubernetes CRD reconciliation.

### 1.1 Strict Statelessness Principle

A **Profile** is a stateless execution template. It has no persistent home directory and no shared `MEMORY.md`.

- **Ephemeral Thread-scoped sandboxes only**: Each top-level Thread binds to its own Substrate Actor (`thread-<uuid>`) whose `/data` volume belongs only to that Thread. Subagents receive short-lived Substrate Actors (`sub-<uuid>`) that are destroyed on settlement.
- **No cross-Thread filesystem state**: Profiles do not share a mounted workspace, local memory file, or agent home directory across Threads or Members.
- **Cross-Thread knowledge lives in external swappable MCP memory hooks**: Reusable memory (such as an external memory service) is invoked by Guild Runtime through configured MCP Lifecycle Hooks (Section 3), scoped by verified Org, Profile, and Member identity.

### 1.2 `harnesses` Registry Schema

A Harness defines a digest-pinned container image that implements `guild.harness.v1.HarnessService` (see [02-harness-grpc-protocol.md](02-harness-grpc-protocol.md)). It also holds Substrate scheduling and snapshot settings. The schema comes from `server/migrations/0164_v09_substrate_runtime.sql`.

| Field | Type | Description |
| --- | --- | --- |
| `id` | `UUID` | Primary key. |
| `org_id` | `UUID` | Owning organization (or `NULL` for global built-in harnesses). |
| `slug` | `TEXT` | Stable identifier (for example, `general` or `prime-v2`). Unique per org, and unique globally when `org_id IS NULL`. |
| `label` | `TEXT` | Display name in Control Center. |
| `description` | `TEXT` | Operational notes and intended workloads. Defaults to `''`. |
| `image_ref` | `TEXT` | Container image reference. Validation requires a digest pin (`@sha256:...`). |
| `capabilities` | `JSONB` | Last verified `CapabilitiesResponse` from `GetCapabilities` (`harness_id`, `harness_version`, `supports_thinking`, `supports_compaction`, `compaction_command`, `supports_steering`, `supports_approvals`, `supports_ask_user`, `supports_subagents`, `context_window_tokens`, `supported_protocols`). |
| `default_cpu_millicores` | `INTEGER` | Default container CPU allocation in millicores. Default `2000`; must be greater than `0`. |
| `default_memory_bytes` | `BIGINT` | Default container memory allocation in bytes. Default `2147483648`; must be at least `268435456`. |
| `snapshot_fidelity` | `TEXT` | Substrate suspension policy: `none`, `volumes` (default), `disk`, or `memory`. |
| `wakeup_probe_port` | `INTEGER` | Port for the Substrate wakeup probe. Default `8081`. |
| `wakeup_probe_path` | `TEXT` | Path for the Substrate wakeup probe. Default `/readyz`. |
| `worker_pool` | `TEXT` | Target Substrate `WorkerPool` name. Default `guild-default`. |
| `idle_timeout_seconds` | `INTEGER` | Idle duration before Substrate suspends the Actor. Default `600`; must be at least `30`. |
| `default_env` | `JSONB` | Non-secret environment variables injected into the Actor container. Default `{}`. |
| `builtin` | `BOOLEAN` | Marks a built-in Harness seeded by the server. Org-scoped updates cannot modify built-in Harnesses. Default `false`. |
| `enabled` | `BOOLEAN` | Whether Profiles may select this Harness. Default `true`. |
| `created_at` / `updated_at` | `TIMESTAMPTZ` | Row timestamps. |

The table has no `ephemeral_storage_mb`, `cpu_millis`, `memory_mb`, or `capabilities_cache` column. The capability cache is the `capabilities` column. `snapshot_fidelity` defaults to `volumes`.

The server seeds built-in Harnesses at startup from `GUILD_HARNESS_GENERAL_IMAGE` (slug `general`) and `GUILD_HARNESS_PRIME_IMAGE` (slug `prime-v2`).

### 1.3 `profiles` Configuration Schema

A Profile pairs a Harness with a `guild-gateway` model route, system prompt, MCP policy, egress profile, lifecycle hooks, and subagent limits. The schema comes from `server/migrations/0164_v09_substrate_runtime.sql`.

| Field | Type | Description |
| --- | --- | --- |
| `id` | `UUID` | Primary key. |
| `org_id` | `UUID` | Owning organization (`NOT NULL`). |
| `slug` | `TEXT` | Unique per org (for example, `assistant` or `engineering-coder`). |
| `label` | `TEXT` | Display name in Work profile picker and Control Center. |
| `description` | `TEXT` | Summary shown to Members when they choose a Profile. Defaults to `''`. |
| `harness_id` | `UUID` | FK to `harnesses(id)` with `ON DELETE RESTRICT`. |
| `model_route` | `TEXT` | Public model alias configured in `guild-gateway`'s `model_routes` table. Defaults to `''` (inherit the org default route). |
| `system_prompt` | `TEXT` | Base system prompt. It can contain `{{GUILD_INSTRUCTIONS}}`. Defaults to `''`. |
| `mcp_policy` | `JSONB` | Narrows which tools and integrations are exposed to this Profile. Default `{}`. |
| `egress_profile` | `JSONB` | Substrate egress configuration. It accepts an object with `name`, `https_allowlist`, `tls_allowlist`, and `include_mitm_cert`, or a plain profile name string. Default `{}`. |
| `hooks_config` | `JSONB` | Profile-level MCP lifecycle hooks. `NULL` inherits org defaults. `[]` disables all hooks. |
| `subagent_policy` | `JSONB` | Subagent permissions and guardrails. Default `{}`; runtime applies safe defaults. |
| `allowed_roles` | `TEXT[]` | Optional list of IdP roles permitted to invoke this Profile. Empty `{}` allows all org Members and admins. Default `{}`. |
| `available_in_work` | `BOOLEAN` | Whether Members can select this Profile for interactive Threads in Work. Default `true`. |
| `is_default_thread` | `BOOLEAN` | Default Profile for new Member Threads. At most one per org. Default `false`. |
| `is_default_routine` | `BOOLEAN` | Default Profile for new Routines. At most one per org. Default `false`. |
| `revision` | `INTEGER` | Incremented on update. Default `1`. |
| `created_at` / `updated_at` | `TIMESTAMPTZ` | Row timestamps. |

**`mcp_policy` JSONB structure:**
```json
{
  "mode": "all_allowed",
  "integrations": ["github", "linear", "slack"],
  "tool_allowlist": [],
  "tool_denylist": ["github.delete_repository"],
  "approval_required_tools": [],
  "include_guild_history_tools": true,
  "include_machine_tools": true,
  "include_app_tools": true
}
```
`mcp_policy` is an additional narrowing filter on top of `guild-gateway`'s IdP RBAC, per-user OAuth, and shared-connection ceiling checks. A Profile cannot grant access to a tool that the caller lacks in `guild-gateway`.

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
The hard system limit for `max_depth` is `3`.

### 1.4 Control Center & Member HTTP APIs

These routes are registered in `server/pkg/runtime/http.go`:

- **Admin Control Center**:
  - `GET /api/v1/org/harnesses`, `POST /api/v1/org/harnesses`
  - `GET /api/v1/org/harnesses/{id}`, `PUT /api/v1/org/harnesses/{id}`, `DELETE /api/v1/org/harnesses/{id}`
  - `GET /api/v1/org/profiles`, `POST /api/v1/org/profiles`
  - `GET /api/v1/org/profiles/{id}`, `PUT /api/v1/org/profiles/{id}`, `DELETE /api/v1/org/profiles/{id}`
- **Member Work UI**:
  - `GET /api/v1/profiles` returns a redacted `MemberProfileView` list. It includes only `available_in_work = true` Profiles that the caller's IdP roles match against `allowed_roles`.
- **Thread and subagent controls**:
  - `POST /api/v1/threads/{id}/steer`
  - `GET /api/v1/threads/{id}/subagents`
  - `POST /api/v1/subagents/{id}/steer`
  - `POST /api/v1/subagents/{id}/cancel`

The server has no Harness capability probe route such as `/api/v1/admin/harnesses/{id}/probe`. It also has no A2A Profile route such as `/a2a/v1/profiles/{slug}`. Both are not implemented.

Control Center updates are pushed live over the Control Center WebSocket as `harnesses` and `admin_profiles` frames. Member Profile updates are pushed as `profiles` frames.

---

## 2. Thread-Scoped Native Subagents

Guild Runtime orchestrates subagents natively. Each child subagent runs in a dedicated ephemeral Substrate Actor and inherits the parent's verified identity with narrowed permissions.

```mermaid
sequenceDiagram
    participant Member as Member (Work UI)
    participant RT as guild-server (Runtime)
    participant PA as Parent Actor (thread-1)
    participant CA as Child Actor (sub-9)
    participant GW as guild-gateway

    PA->>RT: SpawnSubagentRequest(req="r1", role="Codebase Researcher", mode=ASYNC)
    RT->>RT: Validate subagent_policy (depth, concurrency, budget, allowlist)
    RT->>RT: Insert subagent_runs + child chat + actor_bindings(sub-9, same principal, narrowed tools)
    RT->>CA: Create Substrate Actor(sub-9, snapshot_fidelity=none)
    RT-->>PA: SubagentSpawned(req="r1", accepted=true, subagent_run_id="sr-9")
    RT-->>Member: WS subagent_tree update

    RT->>CA: ConfigureSession + RunTurn(StartTurn)
    CA->>GW: POST /mcp (Authorization: placeholder -> ActorJWT for sub-9)
    GW->>GW: Verify ES256 ActorJWT + lookup actor_bindings(sub-9) + enforce allowlist/denylist
    GW-->>CA: MCP Tool Result
    CA-->>RT: ServerFrame(TextDelta / ToolCall / TurnCompleted)
    RT-->>Member: WS live_frame / subagent_tree update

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
     - `parent_depth + 1 <= max_depth` (hard system ceiling: `3`, default: `2`)
     - Active running subagents on `parent_chat_id` `< max_concurrent`
     - Total subagents created during `parent_turn_id` `< max_total_per_turn`
     - If `profile_override` is set: it must appear in `allowed_profiles` AND the originating principal must satisfy that Profile's `allowed_roles`.
     - If `tool_allowlist` is set: the effective allowlist is the strict intersection of the parent's effective tools and `tool_allowlist`. A child can never widen privileges. The child also inherits the parent's tool denylist.
   - On policy rejection, Guild Runtime responds with `SubagentSpawned{request_id, accepted: false, error_message}` so the parent model can recover without failing the Turn.

2. **Dedicated Ephemeral Substrate Actor & Identity Inheritance**:
   - Guild Runtime inserts:
     1. A `subagent_runs` row (`status = 'spawning'`, `depth = parent_depth + 1`).
     2. A linked child `chats` row (`parent_chat_id`, `subagent_run_id`) so child events use the same projection pipeline as normal Threads.
     3. An `actor_bindings` row for the child Actor, copying the originating principal (`org_id`, `user_id`, `principal_kind`, `email`, `role`, `oidc_roles`) plus the narrowed `tool_allowlist`, inherited `tool_denylist`, `egress_policy_hash`, and `subagent_run_id`.
   - Guild Runtime creates an ephemeral Substrate Actor `sub-<uuid>` with `snapshot_fidelity = "none"`.
   - Guild Runtime sends `SubagentSpawned{request_id, accepted: true, subagent_run_id, child_chat_id}` back to the parent Harness.

3. **Live Execution & Work UI Projection**:
   - Guild Runtime runs `ConfigureSession` + `RunTurn` on `sub-<uuid>`, passing `subagent_policy.current_depth = parent_depth + 1` and `model_route = coalesce(model_override, subagent_policy.default_model_route, child_profile.model_route)`.
   - Child `ServerFrame`s persist to the child chat's `thread_events`. Guild Hub pushes live `subagent_tree` frames to every ancestor Thread's Member WebSocket subscribers. `thread_state` and `live_frame` updates go to sockets that show the child or parent Thread.
   - Members can inspect any node in the Thread's inline subagent tree and view the child's live streaming thinking, tool calls, and transcript.

4. **Result Delivery (`SYNC`, `ASYNC`, and Idle Parent Wakeup)**:
   - **`SYNC` mode**: The parent Harness pauses in `TURN_PHASE_WAITING_SUBAGENTS` until Guild Runtime sends `ClientFrame.SubagentUpdate{terminal: true, ...}` on the parent's `RunTurn` stream.
   - **`ASYNC` mode (parent still running)**: Guild Runtime delivers the terminal `SubagentUpdate` directly on the parent's active `RunTurn` stream. The parent Harness injects the result at its next step boundary.
   - **`ASYNC` mode (parent Turn already settled / Thread idle)**: Guild Runtime inserts a durable `turn_commands` row with `kind = 'subagent_result'`, `subagent_run_id = <child_id>`, and a result payload. A partial unique index on `(chat_id, subagent_run_id)` guards against duplicates. Normal `TurnRuntime` admission picks up the command and wakes the parent Thread exactly once, including after a `guild-server` restart.

5. **Steering and Cascading Cancellation**:
   - **Steer**: The parent Harness (`SteerSubagentRequest`) or a Member (`POST /api/v1/subagents/{id}/steer`) sends `ClientFrame.SteerTurn` to the child Actor's active `RunTurn` stream.
   - **Cancel**: The parent Harness (`CancelSubagentRequest`) or a Member (`POST /api/v1/subagents/{id}/cancel`) sends `ClientFrame.CancelTurn` to the child Actor and recursively cancels every active descendant (`parent_subagent_id` tree).
   - **Parent Turn Stop Cascade**: When a Member stops the parent Thread (or the parent Turn fails or times out), Guild Runtime cancels all active `SYNC` and `ASYNC` descendant `subagent_runs` before it settles the parent Turn.

6. **Terminal Cleanup & Resource Reclamation**:
   - On any terminal state (`completed`, `failed`, `cancelled`, `timed_out`), Guild Runtime:
     1. Updates `subagent_runs` with `status`, `result_text`, `error_text`, `usage_json`, and `completed_at`.
     2. Executes configured `on_subagent_complete` MCP lifecycle hooks.
     3. Marks `actor_bindings.revoked_at = now()` so any in-flight `ActorJWT` for `sub-<uuid>` is rejected by `guild-gateway`.
     4. Destroys the Substrate Actor `sub-<uuid>` asynchronously with bounded retry in the background reaper.

7. **Unattended Approval Policy (Routines & Subagents)**:
   - Guild Runtime reuses its approval evaluation pipeline (`server/pkg/runtime/approvals.go`):
     1. Static `ExecPolicy` forbids take absolute precedence and deny immediately.
     2. Under `approve_for_me`, the configured approval-judge model evaluates the canonical tool name and arguments.
     3. When a call still requires human confirmation:
        - For **Routines**, **headless workload runs**, and **`ASYNC` subagents** (`async_approval_mode = "judge_or_deny"`): Guild Runtime denies the call with reason `"unattended_execution_requires_human_approval"`.
        - For **`SYNC` subagents** inside an interactive Member Thread: when `sync_approval_mode = "bubble_to_parent"`, Guild Runtime surfaces the approval card inside the parent Thread and routes the Member's decision back to the child Actor's `RunTurn` stream.

---

## 3. Swappable MCP Lifecycle Hooks

Guild Runtime owns lifecycle hook execution. Harnesses contain no lifecycle hook code. Any Streamable HTTP MCP server can serve as a hook target.

### 3.1 Hook Points and Execution Semantics

| Hook Event | When Guild Runtime Fires It | Effect on Turn / Durability |
| --- | --- | --- |
| `on_session_start` | Before the first Turn of a new Thread, or after a `"Session was restored from transcript"` replacement Actor. | Sets Thread phase to `recalling_memory` (`TURN_PHASE_RECALLING_MEMORY`). Returned text blocks are framed as recalled context and injected into `StartTurn.turn_instructions`. |
| `before_turn` | Before every subsequent Turn in the Thread (after the first Turn). | Runs within `timeout_ms`; returned text is appended to `StartTurn.turn_instructions`. |
| `after_turn` | After a Turn's terminal `thread_events` row is committed to PostgreSQL. | Runs asynchronously. Retry state persists on `turn_commands` and retries reuse the same deterministic document ID (`turn:<turn_id>`). |
| `on_subagent_complete` | After a child `subagent_runs` row settles terminally. | Asynchronous post-settlement hook (for example, audit logging or summary capture). |
| `on_session_end` | When a Thread is archived or deleted, or its Actor is permanently retired. | Asynchronous cleanup or flush notification. |

Recall hooks (`on_session_start` and `before_turn`) have a combined recall text budget of 32,000 runes and a per-hook text limit of 16,000 runes. Exhausting the recall text budget stops appending text but still executes remaining hooks, so fail-closed admission hooks still run.

### 3.2 Hook Configuration Schema (`hooks_config` JSONB)

Organizations configure default hooks in Control Center under the org KV key `default_hooks_config`. A Profile can inherit (`hooks_config IS NULL`), override, or disable (`hooks_config = '[]'`) them. The JSON value is either an array of hooks or an object with a `hooks` array.

Each hook has these fields (`server/pkg/runtime/hooks.go`):

| Field | Type | Description |
| --- | --- | --- |
| `id` | `string` | Hook label used in logs and recalled-context source labels. |
| `event` | `string` | One of `on_session_start`, `before_turn`, `after_turn`, `on_subagent_complete`, `on_session_end`. |
| `mcp_url` | `string` | Streamable HTTP MCP endpoint URL. Required for execution. |
| `tool_name` | `string` | MCP tool name to call. Required for execution. |
| `timeout_ms` | `int` | Per-hook timeout. Default `4000`; capped at `30000`. |
| `fail_open` | `bool` | When `true` (default), hook errors and timeouts are logged and ignored. Set `false` to fail closed. |
| `inject_as_instructions` | `bool` | When `true` (default), recall text is injected into `turn_instructions`. |
| `headers` | `map[string]string` | Static extra headers with template substitution. |
| `principal_headers` | `map[string]string` | Templated headers. Guild always adds authoritative verified headers last. |
| `arguments` | `object` | Static arguments with template substitution. |
| `arguments_template` | `object` | Templated arguments. Takes precedence over `arguments`. |

Guild Runtime always stamps these verified headers last: `X-Verified-Principal`, `X-Verified-Principal-Kind`, `X-Verified-Email`, `X-Verified-Teams`, `X-Guild-Org-ID`, `X-Guild-Thread-ID`, and `X-Guild-Profile` (when set).

Template variables include `event`, `principal.canonical_id`, `principal.kind`, `principal.org_id`, `principal.user_id`, `principal.email`, `principal.role`, `principal.teams_csv`, `profile.slug`, `thread.id`, `turn.id`, `turn.user_text`, `turn.user_text_bounded`, `turn.final_text`, `turn.final_text_bounded`, `turn.status`, `subagent.id`, and `subagent.role`.

```json
[
  {
    "id": "memory-recall",
    "event": "on_session_start",
    "mcp_url": "http://memory-mcp.memory.svc.cluster.local:8080/mcp",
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
    "id": "memory-retain",
    "event": "after_turn",
    "mcp_url": "http://memory-mcp.memory.svc.cluster.local:8080/mcp",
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
- **Fail-open isolation**: When `fail_open: true`, a timeout, connection error, or malformed MCP response logs a warning and treats the hook output as empty. Member Turns do not fail because an auxiliary memory service is unavailable.
- **Fail-closed option**: A compliance or DLP hook can set `fail_open: false` on `before_turn` to block Turn admission when the hook rejects or times out.
- **Explicit agent memory tools (optional)**: An org can also register a memory MCP server as a normal `guild-gateway` integration and include it in the Profile's `mcp_policy`.
- **Authentication**: Hook requests carry the configured `headers` and `principal_headers` maps. Guild Runtime does not resolve secret references or provide mTLS for hook calls.

---

## 4. Headless and Non-Guild Runtime API

Guild v0.9 serves interactive Work UI Members and headless clients through two authenticated surfaces.

### 4.1 Direct `guild-gateway` Access (`/mcp`, `/mcp/{slug}`, `/v1/*`)

External IDEs, CLIs, and automated backend services connect directly to `guild-gateway`:

1. **Human OIDC JWTs** (Authorization Code + PKCE):
   - Verified via `JWKSVerifier` (`server/pkg/gateway/jwks.go`).
   - Full access to personal Member connections, role-matched shared connections, and org LLM routes on `/v1/chat/completions`, `/v1/responses`, and `/v1/messages`.
2. **Workload `client_credentials` JWTs** (service accounts):
   - Identified as a bot or workload caller (`IsBot: true`).
   - Personal connections are denied.
   - Shared connections require `allow_autonomous == true` and a role match when `audience_mode == "roles"`.
   - Every MCP and LLM call records audit data and enforces `model_routes.monthly_spend_limit_usd`.

### 4.2 Headless Run API on `guild-server` (`/api/v1/runs`)

The Headless Run API lets automation pipelines, webhooks, and external agents execute a Guild Profile headlessly. The routes are registered in `server/pkg/runtime/http.go`.

- **Authentication**: Accepts a browser session, a personal or org API key, an upstream OIDC human Bearer JWT, or a workload `client_credentials` Bearer JWT. The server evaluates `profiles.allowed_roles` and propagates the caller identity into `actor_bindings`.
- **Endpoints**:
  - `POST /api/v1/runs`:
    - Request JSON fields: `profile`, `thread_id` (optional), `text` or `input` (`text`, `attachment_ids`), `stream`, `unattended`, `metadata`. `unattended` is forced `true` for bot and workload callers.
    - Without streaming: returns `201 Created` with `{"run_id", "thread_id", "turn_id", "profile", "status"}`.
    - With `stream: true` or `Accept: text/event-stream`: streams Server-Sent Events with `id`, `event`, and `data` fields. The stream supports `Last-Event-ID` cursor replay and emits `resync` and reconstructed terminal events when in-memory replay is unavailable.
  - `GET /api/v1/runs/{id}`: returns the run summary (`status`, `final_text`, `error`, usage, artifacts, and subagent summary). The server can multiplex this route with Control Center Activity Runs.
  - `GET /api/v1/runs/{id}/events`: SSE stream with `Last-Event-ID` replay.
  - `POST /api/v1/runs/{id}/steer`: injects mid-turn guidance into an active run. Only the run owner may steer.
  - `POST /api/v1/runs/{id}/cancel`: cancels the run and cascades cancellation to active child subagents. Only the run owner may cancel.
- **Not implemented**: There is no A2A HTTP/JSON-RPC compatibility adapter at `/a2a/v1/profiles/{slug}`.

---

## 5. Database Migration (`server/migrations/0164_v09_substrate_runtime.sql`)

Migration `0164_v09_substrate_runtime.sql` creates the runtime tables and adds runtime-neutral columns to existing tables. The file is additive and idempotent. Later migrations extend it: `0165_drop_legacy_kagent.sql` drops `kagent_dispatch_approvals`; `0168_actor_binding_tool_denylist.sql` adds `tool_denylist` to `actor_bindings` and `subagent_runs`; `0169_actor_binding_egress_hash.sql` adds `egress_policy_hash` to `actor_bindings`.

### 5.1 Core Tables

```sql
CREATE TABLE IF NOT EXISTS harnesses (
  id UUID PRIMARY KEY,
  org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
  slug TEXT NOT NULL,
  label TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  image_ref TEXT NOT NULL,
  capabilities JSONB NOT NULL DEFAULT '{}'::jsonb,
  default_cpu_millicores INTEGER NOT NULL DEFAULT 2000 CHECK (default_cpu_millicores > 0),
  default_memory_bytes BIGINT NOT NULL DEFAULT 2147483648 CHECK (default_memory_bytes >= 268435456),
  snapshot_fidelity TEXT NOT NULL DEFAULT 'volumes'
    CHECK (snapshot_fidelity IN ('none', 'volumes', 'disk', 'memory')),
  wakeup_probe_port INTEGER NOT NULL DEFAULT 8081 CHECK (wakeup_probe_port > 0),
  wakeup_probe_path TEXT NOT NULL DEFAULT '/readyz',
  worker_pool TEXT NOT NULL DEFAULT 'guild-default',
  idle_timeout_seconds INTEGER NOT NULL DEFAULT 600 CHECK (idle_timeout_seconds >= 30),
  default_env JSONB NOT NULL DEFAULT '{}'::jsonb,
  builtin BOOLEAN NOT NULL DEFAULT false,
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
  model_route TEXT NOT NULL DEFAULT '',
  system_prompt TEXT NOT NULL DEFAULT '',
  mcp_policy JSONB NOT NULL DEFAULT '{}'::jsonb,
  egress_profile JSONB NOT NULL DEFAULT '{}'::jsonb,
  hooks_config JSONB,
  subagent_policy JSONB NOT NULL DEFAULT '{}'::jsonb,
  allowed_roles TEXT[] NOT NULL DEFAULT '{}',
  available_in_work BOOLEAN NOT NULL DEFAULT true,
  is_default_thread BOOLEAN NOT NULL DEFAULT false,
  is_default_routine BOOLEAN NOT NULL DEFAULT false,
  revision INTEGER NOT NULL DEFAULT 1,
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

CREATE TABLE IF NOT EXISTS subagent_runs (
  id UUID PRIMARY KEY,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  parent_chat_id UUID NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
  parent_turn_id UUID REFERENCES turn_commands(id) ON DELETE CASCADE,
  child_chat_id UUID REFERENCES chats(id) ON DELETE SET NULL,
  parent_subagent_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
  profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  actor_uid TEXT,
  actor_name TEXT,
  request_id TEXT,
  role TEXT NOT NULL,
  prompt TEXT NOT NULL,
  mode TEXT NOT NULL CHECK (mode IN ('sync', 'async')),
  depth INTEGER NOT NULL DEFAULT 1 CHECK (depth >= 1 AND depth <= 3),
  status TEXT NOT NULL DEFAULT 'spawning'
    CHECK (status IN ('spawning', 'running', 'waiting_approval', 'completed', 'failed', 'cancelled', 'timed_out')),
  model_route TEXT NOT NULL DEFAULT '',
  tool_allowlist TEXT[],
  tool_denylist TEXT[] NOT NULL DEFAULT '{}',
  result_text TEXT,
  error_text TEXT,
  usage_json JSONB,
  started_at TIMESTAMPTZ,
  completed_at TIMESTAMPTZ,
  delivered_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS subagent_runs_parent_turn_req_uniq
  ON subagent_runs (parent_turn_id, request_id)
  WHERE parent_turn_id IS NOT NULL AND request_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS subagent_runs_parent_chat_idx
  ON subagent_runs (parent_chat_id, created_at DESC);
CREATE INDEX IF NOT EXISTS subagent_runs_active_parent_idx
  ON subagent_runs (parent_chat_id)
  WHERE status IN ('spawning', 'running', 'waiting_approval');
CREATE INDEX IF NOT EXISTS subagent_runs_child_chat_idx
  ON subagent_runs (child_chat_id)
  WHERE child_chat_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS actor_bindings (
  actor_uid TEXT PRIMARY KEY,
  atespace TEXT NOT NULL,
  actor_name TEXT NOT NULL,
  org_id UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  principal_kind TEXT NOT NULL CHECK (principal_kind IN ('human', 'bot', 'workload')),
  email TEXT NOT NULL DEFAULT '',
  role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member', 'bot')),
  oidc_roles TEXT[] NOT NULL DEFAULT '{}',
  chat_id UUID REFERENCES chats(id) ON DELETE CASCADE,
  subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
  profile_id UUID REFERENCES profiles(id) ON DELETE SET NULL,
  tool_allowlist TEXT[],
  tool_denylist TEXT[] NOT NULL DEFAULT '{}',
  egress_policy_hash TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  revoked_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS dispatch_approvals (
  request_event_id UUID PRIMARY KEY REFERENCES thread_events(id) ON DELETE CASCADE,
  org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
  chat_id UUID REFERENCES chats(id) ON DELETE CASCADE,
  runtime_run_id TEXT,
  actor_uid TEXT,
  subagent_run_id UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
  tool_name TEXT NOT NULL DEFAULT '',
  arguments_hash TEXT NOT NULL DEFAULT '',
  approved BOOLEAN NOT NULL DEFAULT false,
  decided_by_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
  reason TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  consumed_at TIMESTAMPTZ
);
```

### 5.2 Runtime-Neutral Columns on Existing Tables

Migration `0164` also adds:

- `chats`: `profile_id`, `active_actor_uid`, `active_actor_name`, `parent_chat_id`, `subagent_run_id`.
- `turn_commands`: `runtime_run_id`, `stop_requested`, `profile_id`, `subagent_run_id`, `kind` (`user_message`, `subagent_result`, `compaction`, `headless_run`), and `last_harness_seq`.
- `agent_runs`: `profile_id`, `actor_uid`, `subagent_run_id`.
- `agent_routines`: `profile_id`.
- `routine_occurrences`: `runtime_run_id`.
- `dispatch_approvals`: the runtime-neutral approval table.

The migration also installs `guild_notify_actor_binding_revoked()` on `actor_bindings` (`NOTIFY actor_binding_revoked`) and `guild_notify_subagent_run()` on `subagent_runs` (`NOTIFY guild_subagent_runs`).
