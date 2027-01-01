# Guild — Software Requirements Specification (SRS)

The system-level contracts that satisfy `docs/PRD.md`. Every claim is
verified against the code. Present-tense requirements only; identifiers are
stable (`SRS-n`) for citation.

> The cloud server is Go (`server/`); `client/crates/*` paths name the
> local engine and the shared protocol crates; `client/` is the Work web
> and Tauri desktop frontend; `controlcenter/` is the Control Center SPA;
> `packages/{ui,wire}` are the shared TypeScript libraries.

Group index:

| Group | Covers | SRS ids |
|---|---|---|
| 1 | Architecture invariants | SRS-1 … SRS-5 |
| 2 | Executor taxonomy | SRS-6 … SRS-9 |
| 3 | Binding model | SRS-10 … SRS-13 |
| 4 | Thin desktop backend contract | SRS-14 … SRS-18 |
| 5 | Machine registry + WS transport | SRS-19 … SRS-25 |
| 6 | Data model | SRS-26 … SRS-29 |
| 7 | WS protocol | SRS-30 … SRS-32 |
| 8 | HTTP API surface | SRS-33 |
| 9 | Daemon JSON-RPC verbs | SRS-34 |
| 10 | Tool artifacts | SRS-35 … SRS-38 |
| 11 | Skills / context assembly | SRS-39 … SRS-42 |
| 12 | MCP and tool governance | SRS-43 … SRS-47 |
| 13 | Security invariants | SRS-48 … SRS-51 |
| 14 | Error handling + testing | SRS-52 … SRS-55 |
| 15 | Realtime UI | SRS-56 |
| 16 | Spaces and Project workspaces | SRS-57 |

---

## 1. Architecture invariants

**SRS-1 — One agent loop.**
The Go Guild server (`guild-server`, `server/pkg/runtime`) admits Turns, owns
PostgreSQL records for Threads, Runs, and Routines, and projects live updates to
the member socket. Restate executes the hosted agent loop on `guild-worker`
(`server/pkg/restateexec` and `server/pkg/agentloop`), orchestrating
`ChatSession`, `TurnWorkflow`, `CompactWorkflow`, `RoutineScheduler`,
approvals, and native subagents. `guild-worker` provisions isolated Substrate
sandbox Actors (`guild-sandboxd`) on demand over `SandboxService` gRPC for
sandbox file and shell calls, and routes model and MCP traffic through Guild
Gateway.

**SRS-2 — Frontends carry no agent semantics.**
A frontend (desktop webview, browser tab, engine stdio client) sends
messages, renders `thread_state`, answers approvals, and assembles client
context; it never sequences tool calls or builds model turns.

**SRS-3 — Rust never talks to the model.**
Guild Gateway holds provider credentials and routes model requests for hosted
Substrate Actors. The desktop backend, CLI, and engine code contain no provider
client path.

**SRS-4 — Parity by construction.**
A frontend differs from another only in which executors are attached. A
feature lands once in the Work frontend (`client/`) and Go server (`server/`),
and desktop and web both get it.

**SRS-5 — Executors are a dispatch shape, not architectures.**
Tool execution routes through one Guild runtime and MCP dispatch contract
(`server/pkg/runtime/`, `server/pkg/machines/`, `server/pkg/mcptools/`) without
forking the agent loop. Hosted execution runs in a Substrate Actor;
paired-Machine execution dispatches through `/api/v1/internal/machine-tools`
and `/api/v1/internal/machine-tools-write` with static exec-policy and
exact-call approval gates enforced before dispatch.

## 2. Executor taxonomy

**SRS-6 — Two executors.**
Tool execution targets either `server` (hosted Substrate Actor and configured
MCP servers through Guild Gateway) or `machine` (a paired Member Machine via
`server/pkg/machines/`). One Thread may invoke tools on both during a single
Turn.

**SRS-7 — Machine executor.**
The `machine` executor dispatches over the Machine's singleton WebSocket to
the desktop backend (`client/crates/app-server/`), which executes root-scoped
Machine tools (`machine_list`, `machine_read`, `machine_write`,
`machine_edit`, `machine_exec`) confined to the calling Member's approved local
folders (`machine_roots`) and returns the result over the same socket. Any
Thread owned by that Member can dynamically discover online Machines and
approved folders without requiring a Project binding.

- Every write, edit, and shell command claims a single-use exact-call approval
  receipt captured at Turn admission (`server/pkg/machines/approvals.go`).
- Machine liveness is watched while suspended: socket loss resolves the call
  with an explicit error, and a connection change resolves as "outcome unknown"
  rather than silently re-running side-effecting tools.
- Bounded timeouts backstop every suspended call; late and duplicate
  completions are ignored.

**SRS-8 — Server executor.**
The `server` executor runs hosted Agent Turns inside Substrate Actors with gVisor
isolation and scoped egress policies. Every unbound Thread uses hosted execution
exclusively. Organization MCP tools route through Guild Gateway (`/mcp/*`).
Guild Actor tools (`/api/v1/internal/guild-tools`), member-filtered personal MCP
tools (`/api/v1/internal/personal-mcp`), paired-Machine tools
(`/api/v1/internal/machine-tools`, `/api/v1/internal/machine-tools-write`), and
hosted Thread files (`/api/v1/internal/hosted-files`) are internal routes that
verify Substrate ES256 Actor JWTs directly against `actor_bindings`.

**SRS-9 — No third executor.**
There is no separate batch workspace or host Docker runner. Hosted execution
belongs to Substrate Actors, and local project execution belongs to paired
Machines.

## 3. Binding model

**SRS-10 — Projects and Machines are decoupled.**
A Project groups Threads, linked standalone Spaces (`project_spaces`), optional
standing instructions, and optional Access list sharing (`project_access`).
Paired Machines and their approved local folders (`machine_roots`) belong to
their owning Member in Settings → Devices and are dynamically accessible across
any of that Member's Threads via `machine_*` tools, independent of Projects.

**SRS-11 — No direct chat→machine binding paths.**
Threads never bind 1:1 to a Machine (`machine_id`). Local tool execution runs
on demand against any approved `root_id` owned by the calling Member; otherwise
execution stays strictly hosted in a Substrate Actor.

**SRS-12 — `origin_machine_id` is audit metadata.**
The originating desktop's Machine ID may ride the Turn request as provenance
with no binding behavior: it never selects an executor and never persists
onto the Thread.

**SRS-13 — Unlink clears the binding.**
Setting a Thread's Project to null (or deleting the Project) clears the
Thread's Machine binding and label; the Thread becomes fully unbound and
runs strictly in hosted execution.

## 4. Thin desktop backend contract

One Rust engine library and CLI workspace (`client/Cargo.toml`,
`client/crates/app-server/`, linked into `client/src-tauri/`):

**SRS-14 — Machine executor.**
The Go connector (`server/cmd/guild-runner`) owns the Machine WebSocket,
tool execution, cancellation, Skill synchronization and metadata reporting.
Each installation runs under its local OS account and holds a credential
scoped to one registration. The desktop passes enrollment data through a
private stdin pipe to the bundled executable. The same executable supports
standalone enrollment, service installation and signed worker updates.

**SRS-15 — File bridge with an explicit allowlist.**
The `fs.*` verbs (`client/crates/app-server/src/fs_bridge.rs`) are the only
filesystem surface the webview can reach. The allowlist is the security
boundary — never "anything under $HOME":

- Read roots: the Guild config dir, the user's `~/.agents`, the bound Project
  folder, and its ancestor chain up to and including the git root.
- Write roots: the config dir and the Project folder.
- Existence probes additionally walk ancestors for `.git` only (git-root
  discovery); reads never go above the read roots.
- Paths normalize through symlinks component-wise, so link-based escapes land
  on their real target and fail the root check; `..` is popped lexically.
  Relative request paths anchor at the Project.

**SRS-16 — Registry crypto.**
The backend performs bundle hashing (sha256 over bundle bytes) and provenance
sidecar writes for publish/install/uninstall. Desktop updater artifacts carry
minisign signatures verified against the client's baked public key. The Go
server checks GitHub metadata and serves only verified releases matching its
embedded build version and commit (`server/pkg/releases/`). Guild
metadata lives in manifests and sidecars, never inside `SKILL.md`.

**SRS-17 — Auth store.**
`client/crates/app-server/src/auth_state.rs` owns `token.json` + Machine
identity + link publication: one `transition` method per mutation (pair,
identify, sign-out) applies mutate ⇒ persist ⇒ publish; the RPC verbs are
thin over it. The webview holds its own session token for direct HTTP; the
backend supplies the member session for connector enrollment. The connector
exchanges it for a Machine credential before saving its service configuration.

**SRS-18 — Agent turns run server-side.**
Guild admits Turns through `guild-server` (`server/pkg/runtime`) and executes
every hosted Agent Turn in `guild-worker` (`server/pkg/restateexec`) through
Restate; the local Rust engine never runs a model loop. The Rust engine serves the
webview's `fs.*` file bridge and the local CLI socket.

## 5. Machine registry + WS transport

**SRS-19 — Durable machine registry.**
The `machines` table is one row per pairing: `machine_id` (PK, server-issued
at pairing), `org_id`, `user_id`, `label`, `hardware_fingerprint`, `os`,
`os_version`, `app_version`, `last_ip`, `first_connected_at`,
`last_connected_at`, `last_seen_at`, `re_paired_at`
(`server/migrations/0046_machines.sql`). Writes happen on connect and pairing
adoption; `last_seen_at` refreshes on a 30 s throttle off socket pings;
disconnect writes nothing (absence of the socket is the disconnect).

**SRS-20 — Singleton machine socket; a live slot is held.**
Exactly one socket per `machine_id` cluster-wide across `guild-server`
replicas, coordinated over Core NATS (`guild.machine.presence`,
`guild.machine.presence.sync`, `guild.machine.<machine_id>.displace`). A live
slot is held, not displaced: a connect from a different instance is rejected
`displaced` and the holder keeps the slot. A reconnect of the same instance
replaces its own stale slot. A connect from a different user is rejected
`foreign_owner`, and a `resume=true` from a stale instance is rejected.

**SRS-21 — Ticket auth.**
Both browsers and Machines connect to `/api/v1/ws` (or `/api/v1/control/ws`
for Control Center, restricted to `admin` members) with a single-use,
30-second-TTL ticket minted over authenticated HTTP (`POST /api/v1/ws/ticket`
or `POST /api/v1/control/ws/ticket`); non-admin requests to `/api/v1/control/*`
(outside `/auth/*` and `/health`) or Control Center WebSockets receive
`403 Forbidden`. Raw tokens never appear in the upgrade query string. Tickets
are HMAC-SHA256 signed tokens validated on any `guild-server` replica, with
atomic single-use consumption claimed from the issuing replica over Core NATS
Request-Reply (`guild.ws.ticket.claim.<pod_id>`, `server/pkg/hub/tickets.go`). Session expiry
mid-connection sends `auth_required` and closes.

**SRS-22 — Sanity cap.**
At most 128 sockets per user (`server/pkg/hub/live.go`,
`MaxSocketsPerUser`); over-limit upgrades are rejected with an explicit
error.

**SRS-23 — Liveness is the socket.**
The server sends a WebSocket ping every 15 s and closes the socket after 30 s
without a pong or inbound frame (`wsPingPeriod` and `wsPongWait` in
`server/pkg/hub/ws.go`). A client `ping` frame receives a `pong` frame. Every
server write has a deadline and bounded outbound backlog. The paired Machine
link treats a missing inbound frame as an idle link and reconnects. There is
no HTTP heartbeat endpoint.

**SRS-24 — State sync on every connect.**
A (re)connect is a stateless client: the server pushes initial workspace
frames (`thread_list`, `archived_thread_list`, `project_list`, `machine_list`,
`routine_list`, `workspace_identity`, `member_profile`, `member_connections`,
`mcp_server_clients`, `agent_list`, `profiles`, `harnesses`, `skill_catalog`, `app_list`,
`space_list`; admin
sockets also receive `admin_profiles`, `admin_integrations`,
`admin_llm_config`, `admin_identity`), the client declares its open Thread with `sync`,
and the server answers `sync_begin → chat_tree → subagent_tree → context_usage → thread_state → sync_done`,
where `thread_state` is the atomic authoritative view under a `seq` watermark.
Older events come from `GET /api/v1/threads/{id}/events?before=&limit=`.
Clients apply a `thread_state` only when its watermark is strictly newer than
the last applied view.

**SRS-25 — Log-then-broadcast.**
A command (send, approval, project change) is written to the durable
PostgreSQL log first; after commit, the writer publishes a notification on Core
NATS (`guild.notify.<channel>`, such as `guild.notify.guild_thread_committed`
and `guild.notify.guild_spaces`),
and every `guild-server` replica's hub feed (`server/pkg/hub/feed.go`)
re-captures and broadcasts authorized frames to every socket of the Member.
PostgreSQL is the source of truth; Core NATS and the socket are fan-out only.

## 6. Data model

**SRS-26 — PostgreSQL is Guild's sole database.**
Live tables (defined by embedded, checksummed migrations in
`server/migrations/` applied under an advisory lock and tracked in
`schema_history`) are grouped by area:

- Identity and access: `orgs`, `users`, `teams`, `team_members`, `sessions`
  (opaque tokens, sha256-hashed), `oidc_identities` (encrypted refresh tokens
  and cached ID tokens), `auth_providers` (OIDC and SAML providers with
  encrypted secrets), `scim_tokens`, `pairing_tokens`, `api_keys`.
- Threads and execution: `chats`, `thread_events` (append-only history log),
  `chat_reads`, `attachments`, `turn_commands`, `tool_artifacts`, `agent_runs`,
  `agent_notices`, `harnesses`, `profiles`, `actor_bindings`, `subagent_runs`,
  `dispatch_approvals`, `agent_threads`.
- Projects and Machines: `projects` (with `space_id` referencing its owned
  Project Space, plus optional `machine_id` and `folder`), `machines` (SRS-19).
- Spaces: `spaces` (`kind = 'standalone' | 'project'`), `space_access`,
  `space_folders`, `space_documents`, `space_document_versions`,
  `space_document_drafts`, `space_chunks` (`pgvector` + FTS + `pg_trgm`),
  `space_assets`, `space_doc_links`, `org_space_settings`.
- Routines: `agent_routines`, `routine_occurrences`.
- Apps, Skills, and Registry: `apps`, `app_versions`, `app_grants`,
  `registry_items`, `registry_versions`, `skill_installs`, `skill_read_events`.
- Personal MCP: `user_mcp_servers` (AES-256-GCM encrypted credentials).
- Integrations and Gateway: `integrations`, `integration_connections`,
  `integration_secrets`, `member_integration_connections`,
  `integration_audit_events`, `model_routes`, `provider_keys`.
- Usage and ops: `usage_events`, `events` (org audit log), `push_subscriptions`,
  `schema_history`.

**SRS-27 — PostgreSQL holds usage and analytics.**
`usage_events` persists reported input, output, reasoning, and cached token
counts once per execution in PostgreSQL (`server/pkg/analytics/`,
`server/pkg/runtime/`, `server/pkg/gateway/`), preserving unknown readings as
unknown (`token_known = false`) rather than zero. Guild Gateway records
per-request usage with model, provider, and cost; Guild Runtime records a
turn-level fallback row only when Guild Gateway recorded none. Usage dashboards
(`/api/v1/usage*`), Activity conversation totals (`/api/v1/activity/conversations*`),
and Skill `read_stats` (`skill_read_events`) query PostgreSQL directly. Guild
Gateway enforces each model route's monthly spend limit and remains
authoritative for provider spend and quotas.

**SRS-28 — Object storage holds the bytes.**
S3-compatible object storage (such as RustFS via `server/pkg/s3/`) stores
registry Skill bundles (`registry/{org}/{kind}/{slug}/{version}/{sha256}.tar.gz`),
immutable Space document originals, published versions, and inline
`guild-asset://` images, Thread attachments, and tool artifacts. Clients never hold object-store
credentials; downloads go through member-authenticated HTTP endpoints or
Actor-authenticated hosted-file routes.

**SRS-29 — Active execution durability.**
Restate journals `ChatSession`, `TurnWorkflow`, `CompactWorkflow`,
`RoutineScheduler`, and durable Space document ingestion workflows so
invocations resume after worker restarts without
duplicating completed steps. Sandbox `Exec` idempotency records live on the
Actor `/data/.idem/` volume so retries return completed results and fail closed
on indeterminate outcomes. Guild persists durable `turn_commands`,
`routine_occurrences`, `dispatch_approvals`, `actor_bindings`, `thread_events`,
`agent_runs`, and `usage_events` in PostgreSQL so cold sessions hydrate active
model context from `thread_events` and the latest compaction anchor.

## 7. WS protocol

Per `protocol/socket.schema.json`, `client/crates/protocol/src/ws.rs`,
`packages/wire/`, and `server/pkg/hub/`.
JSON text frames, internally tagged by `type` (snake_case).

**SRS-30 — Frames.**

Client → server:

| Message | Fields | Purpose |
|---|---|---|
| `sync` | `chat_id?`, `run_id?`, `activity_chat_id?`, `activity_list?` | Declare the shown Thread or Activity view; the server answers with a state-sync bracket. |
| `read` | `chat_id, seq` | Advance the Member's read watermark for a Thread. |
| `ping` | `ts?` | Application-level keepalive. |
| `tool_result` | `chat_id, call_id, content, is_error, meta?` | Deliver a paired-Machine tool outcome. |
| `machine_response` | `request_id, payload` | Reply to a server-initiated Machine request. |

Server → client:

| Message | Purpose |
|---|---|
| `hello`, `pong`, `displaced`, `auth_required`, `error` | Connection lifecycle, singleton displacement, session expiry, and recoverable errors. |
| `sync_begin` / `sync_done` | State-sync bracket for one Thread or Activity view. |
| `thread_state`, `thread_events`, `live_frame`, `context_usage` | Authoritative Thread view, durable incremental rows, streaming Turn deltas, and active Session context occupancy. |
| `thread_list`, `archived_thread_list`, `chat_row`, `chat_status`, `chat_tree`, `subagent_tree` | Sidebar lists, incremental row updates, generation status, and Thread hierarchy. |
| `project_list`, `machine_list`, `machine_status`, `routine_list`, `agent_list`, `profiles`, `harnesses`, `skill_catalog`, `app_list`, `space_list`, `space_event`, `workspace_identity`, `member_profile`, `member_connections`, `mcp_server_clients`, `org_event` | Workspace, catalog, Space, and operational state pushed live on change. |
| `admin_profiles`, `admin_integrations`, `admin_llm_config`, `admin_identity` | Control Center admin state pushed live on change. |
| `activity_list`, `activity_list_unavailable`, `activity_conversation`, `activity_run`, `activity_run_unavailable` | Authorized Activity views in Control Center and Work. |
| `tool_dispatch`, `tool_cancel`, `machine_request` | Paired-Machine tool dispatch, cancellation, and Skill sync commands. |

**SRS-31 — Lifecycle.**
Connect: mint ticket → upgrade (query: `ticket`, `client_id`, and for
Machines `machine_id` + `machine_name`) → register (singleton or member) →
`hello` → initial workspace frames → per-open-Thread sync bracket → live
frames. Reconnect repeats from ticket minting; reconcile overwrites under
watermark.

**SRS-32 — Dispatch and results.**
A paired-Machine tool call routes across `guild-server` replicas over Core NATS
(`guild.machine.<machine_id>.{dispatch,cancel,req}`) to the bound Machine's
singleton socket with the Project working directory; the desktop executes
locally and replies `tool_result` over the socket. On Machine reconnect,
in-flight dispatches whose connection changed resolve as "connection changed;
outcome unknown" rather than re-executing.

## 8. HTTP API surface

**SRS-33 — Route families.**
Guild HTTP API routes live under `/api/v1` (with `/api/v1/work` and
`/api/v1/control` surface prefixes), registered across `server/pkg/httpapi/`
and the package handlers:

- Health: `GET /api/v1/health`.
- Auth and identity (native `POST /api/v1/auth/login` or upstream OIDC 1.0, SAML 2.0, and SCIM 2.0):
  `/api/v1/auth/providers`, `/api/v1/auth/oidc/{status,login,callback}`,
  `/api/v1/auth/saml/{metadata,login,acs}`,
  `/api/v1/auth/{me,refresh,logout,pair,pairing-tokens*}`,
  `/api/v1/me/{approval,onboarded}`, `/api/v1/api-keys*`; admin
  `/api/v1/admin/auth/providers*`, `/api/v1/admin/scim/tokens*`; SCIM 2.0
  `/scim/v2/*`.
- Organization and Control Center admin: `/api/v1/org*` (workspace name, logo,
  remote-image policy, settings), `/api/v1/org/harnesses*`,
  `/api/v1/org/profiles*`, `/api/v1/admin/api-keys*`,
  `/api/v1/admin/approval-policy-prompt`, native admin session writes and external read-only access to
  `/api/v1/admin/{users,teams,teams/{id}/members}`.
- Profiles: `GET /api/v1/profiles` (Work Profile picker filtered by role).
- Threads and Turns: `POST|GET /api/v1/threads`, `GET /api/v1/threads/search`,
  `GET|PATCH|DELETE /api/v1/threads/{id}`,
  `POST /api/v1/threads/{id}/turns`, `GET /api/v1/threads/{id}/events`,
  `/threads/{id}/{context,project,approval,read,agent,compact,stop,steer,subagents,archive,unarchive}`,
  `/threads/{id}/pending/{messageId}` (`DELETE` remove, `POST .../stop-and-send`),
  `/threads/{id}/approvals/{approvalId}`, `/threads/{id}/questions/{requestId}`,
  `/threads/{id}/compactions/{taskId}`, `/threads/{id}/attachments`,
  `/threads/{id}/tool_artifacts`, `/api/v1/sidebar/pins/{id}/order`,
  `/api/v1/preview_link`.
- Subagents: `POST /api/v1/subagents/{id}/{steer,cancel}`.
- Headless Runs: `POST /api/v1/runs`, `GET /api/v1/runs/{id}`,
  `GET /api/v1/runs/{id}/events`, `POST /api/v1/runs/{id}/{steer,cancel}`, plus
  Activity `GET /api/v1/runs`, `GET /api/v1/runs/{id}/children`.
- Agents: `/api/v1/agents*` (read-only historical Agent records, Agent Thread
  and Turn compatibility routes; coordinator and worker write routes return
  `410 Gone`).
- Routines: `GET|POST /api/v1/routines`, `GET|PATCH|DELETE /api/v1/routines/{id}`,
  `POST /api/v1/routines/{id}/{pause,resume,run}`,
  `GET /api/v1/routines/{id}/{runs,delivery-chat}` (plus read-only
  `/api/v1/agents/{agentId}/routines*` compatibility routes).
- Apps: `/api/v1/apps*` (list, detail, signed `/page_link` + `/page`,
  `POST /api/v1/apps/{id}/functions/{name}`, access list, `DELETE /api/v1/apps/{id}/grants`).
- Skills and Registry: `/api/v1/skills*` (`installs`, `sync-payload`, `teams`,
  `activity`, `pin`, `gate`, `unpublish`, `read_stats`), `/api/v1/registry/{kind}*`.
- Personal MCP: `/api/v1/mcp/{servers*,probe,oauth/start,oauth/callback,oauth/complete}`.
- Spaces and Access: `/api/v1/spaces*` (standalone Spaces, folders, versioned
  documents, per-author drafts, named checkpoints, `guild-asset://` assets,
  `/spaces/<space_id>/doc/<document_id>` links/backlinks, hybrid search, chunk
  inspection, re-index),
  `/api/v1/access/space/{id}` (Space Access list), and Control Center
  `space_creation_policy`, embedding/rerank/OCR settings, and quotas.
- Machines and Projects: `/api/v1/machines*`, `/api/v1/projects*` (including
  `/api/v1/projects/{id}/space` for each Project's owned Space workspace).
- Attachments and artifacts: `/api/v1/attachments*`, `/api/v1/tool_artifacts/{id}`.
- Usage, Activity, and Events: `/api/v1/usage*`, `/api/v1/activity/conversations*`,
  `GET /api/v1/events`.
- Push and Releases: `/api/v1/push/*`, `/api/v1/releases*`, `GET /api/v1/updates/latest.json`.
- Gateway: `/api/v1/gateway/*` (admin integrations, catalog, access test, audit,
  LLM providers and routes), `/api/v1/connections*` (member connections),
  `GET /api/v1/models`; public Guild Gateway paths `/mcp`, `/mcp/{slug}`,
  `/oauth/mcp/callback`,
  `/v1/{models,chat/completions,responses,messages,embeddings,rerank}`
  (with `/openai/v1/*` and `/anthropic/v1/messages` aliases).
- Telemetry proxy: `POST /faro/collect`.
- Internal Actor capability routes (behind Substrate Actor JWT verification):
  `/api/v1/internal/{machine-tools,machine-tools-write,guild-tools,personal-mcp,hosted-files}`.
- WebSocket: `POST /api/v1/ws/ticket`, `GET /api/v1/ws` (also under
  `/api/v1/work` and `/api/v1/control` surface prefixes).

Work and Control Center use the namespaced HTTP and member socket contracts in
[API examples](api.md#application-contracts).

## 9. Daemon JSON-RPC verbs

**SRS-34 — Engine protocol verbs.**
Line-delimited JSON-RPC 2.0 with a `protocol` version field on every envelope
(`client/crates/protocol/src/rpc.rs`, `PROTOCOL_VERSION = 1`; build version
handshake in `daemon.hello`). Dispatch table in
`client/crates/app-server/src/jsonrpc_loop.rs`:

- Auth/session: `pair`, `session.info`, `session.clear`, `workspace.list`,
  `workspace.switch`, `machine.identify`.
- Chat: `chat.send` (the CLI's `chat` verb).
- Registry: `registry.publish`, `registry.install`, `registry.uninstall`.
- File bridge: `fs.scopes`, `fs.read_text`, `fs.list_dir`, `fs.exists`,
  `fs.write_text`.
- Lifecycle (CLI handshake): `daemon.hello`, `daemon.shutdown`.

Unknown methods return a standard RPC error. Server-push events ride the same
connection (`chat.delta`, `chat.done` — mapped in
`client/crates/app-server/src/chat_stream.rs`).

## 10. Tool artifacts

Per `server/pkg/threads/`.

**SRS-35 — Tool results stay inline.**
A tool outcome becomes a `ThreadEvent::ToolResult` with bounded content. Full
outputs stay in the execution environment; the server adds no duplicate text
artifact store.

**SRS-36 — Artifacts carry bytes.**
A `tool_artifacts` row (`id`, `org_id`, `chat_id`, `filename`, `content_type`,
`size_bytes`, `object_key` UNIQUE, `tool_name`, `call_id`) plus object-storage
bytes holds what an event does not carry inline: a staged binary file a
Machine fetches by ID (`fs.fetch_v1`), or a tool-result image past the inline
budget. The ID derives deterministically from `chat_id + call_id`, so replays
reuse the same artifact without duplicating uploads.

**SRS-37 — Model-facing full output.**
A truncated command output names one path (`Full output: <path>`) inside the
call's environment (for example `<workdir>/.guild/full-output/` on a paired
Machine, git-ignored so `git status` stays clean) so ordinary file tools can
read it directly.

**SRS-38 — Artifact delivery.**
Artifact bytes leave object storage by ID, never by a workspace path. Clients
fetch `GET /api/v1/tool_artifacts/{id}` under Thread authorization. A paired
Machine writing a staged binary file fetches the bytes with its own session
(`fs.fetch_v1`, `artifact_id` in the arguments). Hosted Agents list, fetch,
and upload Thread attachments through `/api/v1/internal/hosted-files`.

## 11. Skills / context assembly

The Work client discovers local Skills through the filesystem bridge, and the
Go server injects per-Turn Skill and Project guidance via
`https://guild.dev/extensions/turn-instructions/v1` (`{{GUILD_INSTRUCTIONS}}`).

**SRS-39 — Bundle format and scopes.**
A Skill is a `SKILL.md` directory; optional YAML frontmatter in `SKILL.md`
must parse as a mapping, with string `name` and `description` values when
present; publishing rejects invalid frontmatter. Guild metadata lives in the
`agents/guild.yaml` provenance sidecar (`source`, `slug`, `version`, `org`,
`publisher`, `published_by_me`, `review_status`, `installed_at`,
`bundle_hash`). Discovery scans config-dir, user `~/.agents`, repo
`.agents/skills`, and Org registry installs. Disabled paths from
`{config_dir}/settings.json` (`skillsDisabled`) are excluded.

**SRS-40 — `/name` invocation.**
A `/` token at word start opens the composer autocomplete; a picked mention
attaches the Skill's `SKILL.md` body for that Turn. Unknown tokens pass
through.

**SRS-41 — Skill context.**
On each Turn, Guild injects automatic Skills discovery guidance and the
Member's installed/available Skills catalog into per-Turn system instructions
via `{{GUILD_INSTRUCTIONS}}` without mutating shared Profile state. Org Skill
reads record directly in PostgreSQL `skill_read_events` for `read_stats`.

**SRS-42 — Agent instructions.**
A Profile's `system_prompt` supplies base hosted instructions and carries the
`{{GUILD_INSTRUCTIONS}}` placeholder. Guild supplies per-Turn dynamic
instructions containing Generated UI guidance, static pull-only conversation
history guidance (when the Profile enables Guild history tools `recent_threads`,
`thread_search`, and `thread_history`), Skills discovery and matched `SKILL.md`
content, bound Project standing instructions, linked Project Spaces
(`project_spaces`, filtered by the caller's Space Access lists) alongside all
other permitted Spaces, paired Machines and approved roots
(`machine_roots`),
sandbox workspace guidance, and routine delivery guidance. Profiles are
stateless and hold no workspace, `AGENTS.md`, or `MEMORY.md`.

## 12. MCP and tool governance

Per `server/pkg/mcp/`, `server/pkg/mcptools/`, and
`server/pkg/machines/`.

**SRS-43 — Organization and personal MCP separation.**
Organization MCP integrations run in Guild Gateway (`/mcp/*`) and authenticate
hosted Substrate Actors with Substrate ES256 Actor JWTs verified directly
against `actor_bindings`, live Member roles, and Integration role
authorization. Member personal MCP connections are managed in Guild
(`server/pkg/mcp/`, `user_mcp_servers`) and exposed to hosted Turns through one
member-filtered internal aggregator (`/api/v1/internal/personal-mcp`).

**SRS-44 — App data functions.**
Published Apps (`server/pkg/apps/`) declare typed, bounded data functions
targeting safe (`read`-class, non-`always_ask`) Gateway MCP tools. Functions
execute under the viewer's own reach, enforce per-Member rate limits (120 calls
per minute per Member per App) and response size caps (4 MiB), and refuse
`write`-class, `admin`-class, and confirmation-gated tools at publish and at
runtime. Apps never prompt for confirmations or store standing App grants.

**SRS-45 — Secrets.**
Personal MCP credentials and OIDC refresh tokens live encrypted at rest
(AES-256-GCM with `GUILD_MASTER_KEY_HEX`) in PostgreSQL and appear in no API
listing, log, prompt, or tool result. Personal MCP server URLs pass SSRF
validation (`GUILD_MCP_ALLOWED_HOSTS` / private-IP guard).

**SRS-46 — Actor identity and approval enforcement.**
Every internal Guild capability route verifies the Substrate ES256 Actor JWT
and matches it to an active, non-revoked `actor_bindings` row, then validates
the bound Org, Thread, Profile, and owning Member before executing. Revoking or
disabling a personal MCP connection removes it from discovery and dispatch
immediately.

**SRS-46a — Harness resilience and zero arbitrary limiters.**
Hosted Turns and Task Swarms impose no artificial limiters anywhere: no default
model step limit, no default per-turn USD cost circuit breaker, no default
swarm turn cap, no `machine_exec` command-length cap, no arbitrary wall-clock
run guillotine while a member is actively working, and no hard `stuck_loop` run
abort. Tool validation errors, command failures, output truncation, overflow,
and interactive approval-judge refusals (including the judge's reason) are
always delivered to the model as `is_error: true` tool results so runs complete
whenever possible. Background/unattended agents skip the LLM approval judge and
enforce static exec policy plus explicit `deny`/`never` rules. Unattended
headless runs create internal threads (`internal = true`) and never clutter a
Member's personal Chats sidebar. Evaluations and automated workflows initiate
work end-to-end through Guild channels by tagging the coordinator or target
agent in a channel message rather than creating artificial personal threads.

**SRS-47 — Audit.**
App function calls, Skill publications/installs, and Member events record
audit entries in PostgreSQL (`events`) and fan out over Core NATS
(`guild.notify.*`) where live display applies.

## 13. Security invariants

**SRS-48 — Org scoping on every store call.**
Every store query scopes to the caller's `org_id` (and `user_id` where
Member-owned), and every HTTP handler resolves the caller through the
session/API-key middleware first (`server/pkg/auth/`); a foreign Thread,
Project, Machine, Space, App, Routine, or attachment returns 404/403, never a data
leak.

**SRS-49 — One policy surface.**
Authorization, exec policy, exact-call approval receipts, unattended Routine
auto-deny, and App viewer reach are enforced exclusively on the server
(`server/`). No client path re-implements policy; client-sent system prompts
are forbidden.

**SRS-50 — Filesystem boundaries.**
The webview's only filesystem surface is the `fs.*` bridge allowlist (SRS-15);
paired-Machine tool execution is confined to the addressed approved root
(`machine_roots`) with symlink escape checks; shell execution (`machine_exec`)
passes the static rules parsed at server startup
from `server/assets/exec_policy_base.rules`
(`server/pkg/machines/execpolicy.go`), allowing read-only allowlisted commands
directly and claiming an exact-call approval for everything else.

**SRS-51 — Token and ticket hygiene.**
Session tokens are opaque, sha256-hashed at rest, 30-day sliding expiry, and
stamped with the Member's auth generation for instant revocation on IdP refusal
(`invalid_grant`), SCIM deactivation, or credential revocation; WS tickets are
stateless HMAC-SHA256 signed, single-use (enforced across replicas via Core
NATS), 30 s TTL; long-lived tokens never appear in upgrade
query strings or access logs; CORS enforces an explicit allowlist; internal
error details stay in server logs.

## 14. Error handling + testing requirements

**SRS-52 — Typed errors.**
Each Rust crate defines typed error enums and the Go server returns structured
HTTP errors with stable codes; tool failures surface to the runtime as tool
errors rather than crashing the server.

**SRS-53 — One HTTP error envelope.**
Every `/api/v1` error returns `{"error": {"code", "message"}}` with an
accurate HTTP status (`server/pkg/httpapi/`); JSON-RPC uses standard
error codes with protocol errors distinguishable from tool errors.

**SRS-54 — Idempotent admission and replay safety.**
Turn admission (`user_message_id`), Routine occurrence claiming
(`FOR UPDATE SKIP LOCKED`), exact-call approval receipts (single-use claim),
and artifact IDs (deterministic UUID) ensure retries and restarts never
duplicate side effects.

**SRS-55 — Test infrastructure.**
Go server tests (`(cd server && go test ./...)`) and integration suites run
against shared host PostgreSQL and S3-compatible object storage with per-run
isolated databases and buckets (`GUILD_TEST_PG_URL`, `GUILD_TEST_S3_URL`;
credentials supplied via environment or gitignored `test.env`) — never
testcontainers. Schema/fixture checks (`node protocol/check.mjs`) keep the
TypeScript, Rust, and Go wire types in lockstep; Rust engine tests verify
`client/crates/*`; frontend tests verify client reducers and routing.

## 15. Realtime UI

**SRS-56 — Every live UI update rides the member socket.**
Any state a user sees change in Work or Control Center is pushed as a
`ServerFrame` (`WsServerMsg`) on the member socket: the first view inside the
`sync` bracket, later changes over the Core NATS real-time bus
(`guild.notify.*`, `guild.live.*`, `guild.machine.*`). This covers messages
(`thread_state`, `thread_events`), Turn progress, Run status, context
occupancy, compaction availability, the Thread list, Machine presence,
Routines, Apps, Spaces (`space_list`, `space_event`), Skills, and the Thread subtree (`subagent_tree`). A client
never polls an HTTP endpoint for state the socket carries; a reconnect
re-syncs the open view. A change in a child Thread is pushed to every
ancestor Thread that displays it.

## 16. Spaces and Project linking

**SRS-57 — Unified Spaces linked to Projects.**
Spaces (`/spaces/...`) run on one storage, authoring, ingestion, and hybrid RAG
engine and link into Projects via `project_spaces`:

- Space creation follows Org `space_creation_policy` (`admins` default,
  configurable to `members`); visibility and editing follow Access lists
  (`/api/v1/access/space/{id}`: `org` read, `team`/`user` read or edit);
  all permitted Spaces are searchable by Agents automatically, and
  `agent_writable` defaults to `false`.
- Projects link 1..N standalone Spaces via `project_spaces` (selected or
  created when starting a Project, and managed via
  `/api/v1/projects/{id}/spaces`). Linking preserves strict Space ACLs and
  highlights accessible linked Spaces in Project-bound Turns.
- Collaborative Markdown pages autosave per-author unpublished drafts in
  PostgreSQL until published, support named checkpoints, inline
  `guild-asset://` images, and regular `/spaces/<space_id>/doc/<document_id>`
  wiki-links with automatic backlinks.
- Durable Restate ingestion runs PDFium/Docling + OCR and contextual
  parent-child chunking, indexes PostgreSQL (`pgvector` + FTS + `pg_trgm`) via
  Gateway `/v1/embeddings`, and supports optional second-stage reranking.
- Agents access permitted Spaces through `/api/v1/internal/guild-tools` via
  `spaces_list`, `spaces_search`, `space_list_documents`,
  `space_read_document`, double-gated `space_create_document` and
  `space_update_document` (`agent_writable = true` and Member `edit` access),
  and approval-gated `space_create` and `project_link_space`.
